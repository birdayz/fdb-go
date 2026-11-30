// Portions derived from FoundationDB Record Layer (DdlVisitor.java,
// SemanticAnalyzer.java, RecordLayerTable.java,
// MaterializedViewIndexGenerator.java, and others),
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"fmt"
	"slices"
	"strconv"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/functions"
	"fdb.dev/internal/relational/metadata"
	"fdb.dev/internal/relational/parser"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	queryddl "fdb.dev/internal/relational/query/ddl"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
	"fdb.dev/pkg/recordlayer"
	"fdb.dev/pkg/recordlayer/metadatapb"
	"github.com/antlr4-go/antlr/v4"
)

// parseIndexDefinition handles a single CREATE INDEX clause within a schema template.
func parseIndexDefinition(idxDef antlrgen.IIndexDefinitionContext, b *metadata.Builder) error {
	switch def := idxDef.(type) {
	case *antlrgen.IndexOnSourceDefinitionContext:
		return parseOnSourceIndexDefinition(def, b)
	case *antlrgen.IndexAsSelectDefinitionContext:
		return parseAsSelectIndexDefinition(def, b)
	case *antlrgen.VectorIndexDefinitionContext:
		return parseVectorIndexDefinition(def, b)
	case *antlrgen.TextIndexDefinitionContext:
		return parseTextIndexDefinition(def, b)
	default:
		return api.NewErrorf(api.ErrCodeUnsupportedOperation,
			"unsupported index definition type %T", idxDef)
	}
}

// rejectIndexOrderClause fails closed on a per-column ASC/DESC/NULLS clause in
// a VECTOR index column list (indexed column and PARTITION BY alike).
//
// The ordinary ON-source path honours the clause through the generator front
// end (index_onsource.go — Java wraps an ordered column in an
// OrderFunctionKeyExpression, and dropping the clause would be a WIRE
// divergence: a plain ascending field index where Java writes the
// order-inverted encoding). The vector path keeps its own construction
// (RFC-202 §10) and reads only columnName, so an order clause there would
// still be silently dropped; Java's vector path parses it through the same
// IndexedColumn.parseColSpec and honours it. Fail closed until the vector
// path routes through the generator too — explicit ASC / ASC NULLS FIRST are
// wire-identical to no clause in Java and are knowingly swept into the
// rejection, since narrowing the guard would duplicate Java's
// default-resolution logic inside throwaway code.
func rejectIndexOrderClause(specs []antlrgen.IIndexColumnSpecContext, kind, indexName string) error {
	for _, spec := range specs {
		sc, ok := spec.(*antlrgen.IndexColumnSpecContext)
		if !ok || sc.OrderClause() == nil {
			continue
		}
		return api.NewErrorf(api.ErrCodeUnsupportedOperation,
			"%s %q: per-column ordering (ASC/DESC/NULLS) on column %q is not yet supported",
			kind, indexName, functions.NormalizeIdentifier(sc.GetColumnName().GetText()))
	}
	return nil
}

// parseVectorIndexDefinition handles
// CREATE VECTOR INDEX name USING HNSW ON table(vectorCol) PARTITION BY (cols) OPTIONS(...).
// Mirrors Java's DdlVisitor.visitVectorIndexDefinition: exactly one indexed
// (vector) column, the PARTITION BY columns form the HNSW partition prefix,
// INCLUDE is unsupported, and the dimension count is derived from the
// indexed column's VECTOR type (in metadata.Builder.AddVectorIndex).
func parseVectorIndexDefinition(def *antlrgen.VectorIndexDefinitionContext, b *metadata.Builder) error {
	indexName := functions.NormalizeIdentifier(def.GetIndexName().GetText())
	// Match the sibling IndexOnSourceDefinition path, which registers and
	// looks up the table by the raw (unnormalized) source text.
	tableName := functions.NormalizeIdentifier(def.GetSource().GetText())

	if def.IncludeClause() != nil {
		return api.NewErrorf(api.ErrCodeUnsupportedOperation,
			"vector index %q: INCLUDE clause is not supported", indexName)
	}

	// Exactly one indexed (vector) column.
	var vecCols []string
	if cl := def.IndexColumnList(); cl != nil {
		if err := rejectIndexOrderClause(cl.AllIndexColumnSpec(), "vector index", indexName); err != nil {
			return err
		}
		for _, spec := range cl.AllIndexColumnSpec() {
			vecCols = append(vecCols, functions.NormalizeIdentifier(spec.GetColumnName().GetText()))
		}
	}
	if len(vecCols) != 1 {
		return api.NewErrorf(api.ErrCodeInvalidSchemaTemplate,
			"vector index %q: exactly one indexed column is supported, found %d",
			indexName, len(vecCols))
	}

	// PARTITION BY prefix columns (optional).
	var partitionCols []string
	if pc := def.IndexPartitionClause(); pc != nil {
		if err := rejectIndexOrderClause(pc.AllIndexColumnSpec(), "vector index PARTITION BY", indexName); err != nil {
			return err
		}
		for _, spec := range pc.AllIndexColumnSpec() {
			partitionCols = append(partitionCols, functions.NormalizeIdentifier(spec.GetColumnName().GetText()))
		}
	}

	method := "HNSW"
	if def.GetEngine() != nil {
		method = unicode15.ToUpperString(def.GetEngine().GetText())
	}
	options, order, err := parseVectorIndexOptions(def.VectorIndexOptions(), indexName, method)
	if err != nil {
		return err
	}

	var predicate *metadatapb.Predicate
	if !b.HasTable(tableName) {
		table, mapping, window, err := plainProjectionView(b, tableName)
		if err != nil {
			return err
		}
		predicate = window
		if mapping != nil {
			tableName = table
			vecCols[0] = mapping[vecCols[0]]
			for i, c := range partitionCols {
				partitionCols[i] = mapping[c]
			}
			if vecCols[0] == "" || slices.Contains(partitionCols, "") {
				return api.NewErrorf(api.ErrCodeUndefinedColumn, "vector index %q: column not in view", indexName)
			}
		}
	}
	b.AddVectorIndexOrdered(method, tableName, indexName, vecCols[0], partitionCols, options, order)
	b.SetIndexPredicate(tableName, indexName, predicate)
	return nil
}

// plainProjectionView maps a view that plainly projects columns of one table
// (no filter, no computation) to that table and its view-to-column names; a
// vector index over it indexes the same records. Any other view is refused.
func plainProjectionView(b *metadata.Builder, name string) (string, map[string]string, *metadatapb.Predicate, error) {
	tmpl, err := b.Build()
	if err != nil {
		return "", nil, nil, err
	}
	md := tmpl.Underlying()
	if md == nil {
		return "", nil, nil, nil
	}
	view := findView(md, name)
	if view == nil {
		return "", nil, nil, nil
	}
	q, err := parser.ParseView(view.GetDefinition())
	if err != nil {
		return "", nil, nil, err
	}
	window, rest, isWindow := slidingWindowQualify(q, view.GetDefinition())
	if isWindow {
		if q, err = parser.ParseView(rest); err != nil {
			return "", nil, nil, err
		}
	}
	op, err := NewPlanVisitorWithTemplate(md, b.Name()).VisitQuery(q)
	if err != nil {
		return "", nil, nil, err
	}
	proj, ok := op.(*logical.LogicalProject)
	var scan *logical.LogicalScan
	if ok {
		scan, ok = proj.Input.(*logical.LogicalScan)
	}
	if !ok || scan.Source.Producer() != nil {
		return "", nil, nil, api.NewErrorf(api.ErrCodeUnsupportedOperation,
			"a vector index over view %q is supported only when the view plainly projects one table", name)
	}
	mapping := make(map[string]string, len(proj.Projections))
	for i, col := range proj.Projections {
		if i < len(proj.IsComputed) && proj.IsComputed[i] {
			continue
		}
		out := col
		if i < len(proj.Aliases) && proj.Aliases[i] != "" {
			out = proj.Aliases[i]
		}
		mapping[unicode15.ToUpperString(out)] = parseColRef(unicode15.ToUpperString(col)).bare()
	}
	return scan.Table, mapping, window, nil
}

type vectorOptionKind int

const (
	vectorOptInt vectorOptionKind = iota
	vectorOptDouble
	vectorOptBool
	vectorOptMetric
)

type vectorSQLOption struct {
	key     string // canonical index option; for SPFRESH the spfresh key, "" if unsupported
	spfresh string
	kind    vectorOptionKind
	engines string // "*" both Java engines, "HNSW", "GUARDIANN"
}

// vectorSQLOptions is Java's DdlVisitor.SUPPORTED_VECTOR_OPTIONS; the spfresh
// column is Go's SPFRESH engine.
var vectorSQLOptions = map[string]vectorSQLOption{
	"metric":                              {recordlayer.IndexOptionVectorMetric, recordlayer.IndexOptionSPFreshMetric, vectorOptMetric, "*"},
	"use_rabitq":                          {recordlayer.IndexOptionHNSWUseRaBitQ, "", vectorOptBool, "*"},
	"rabitq_num_ex_bits":                  {recordlayer.IndexOptionHNSWRaBitQNumExBits, recordlayer.IndexOptionSPFreshRaBitQNumExBits, vectorOptInt, "*"},
	"maintain_stats_probability":          {recordlayer.IndexOptionHNSWMaintainStatsProbability, "", vectorOptDouble, "*"},
	"sample_vector_stats_probability":     {recordlayer.IndexOptionHNSWSampleVectorStatsProbability, "", vectorOptDouble, "*"},
	"stats_threshold":                     {recordlayer.IndexOptionHNSWStatsThreshold, "", vectorOptInt, "*"},
	"connectivity":                        {recordlayer.IndexOptionHNSWM, "", vectorOptInt, "HNSW"},
	"ef_construction":                     {recordlayer.IndexOptionHNSWEfConstruction, "", vectorOptInt, "HNSW"},
	"m_max":                               {recordlayer.IndexOptionHNSWMMax, "", vectorOptInt, "HNSW"},
	"m_max_0":                             {recordlayer.IndexOptionHNSWMMax0, "", vectorOptInt, "HNSW"},
	"primary_cluster_min":                 {recordlayer.IndexOptionGuardiannPrimaryClusterMin, "", vectorOptInt, "GUARDIANN"},
	"primary_cluster_hard_max":            {recordlayer.IndexOptionGuardiannPrimaryClusterHardMax, "", vectorOptInt, "GUARDIANN"},
	"primary_cluster_max":                 {recordlayer.IndexOptionGuardiannPrimaryClusterMax, "", vectorOptInt, "GUARDIANN"},
	"underreplicated_primary_cluster_max": {recordlayer.IndexOptionGuardiannUnderreplicatedPrimaryClusterMax, "", vectorOptInt, "GUARDIANN"},
	"replicated_cluster_max_writes":       {recordlayer.IndexOptionGuardiannReplicatedClusterMaxWrites, "", vectorOptInt, "GUARDIANN"},
	"replicated_cluster_target":           {recordlayer.IndexOptionGuardiannReplicatedClusterTarget, "", vectorOptInt, "GUARDIANN"},
	"replication_priority_min":            {recordlayer.IndexOptionGuardiannReplicationPriorityMin, "", vectorOptDouble, "GUARDIANN"},
	"insert_max_candidate_clusters":       {recordlayer.IndexOptionGuardiannInsertMaxCandidateClusters, "", vectorOptInt, "GUARDIANN"},
	"delete_max_candidate_clusters":       {recordlayer.IndexOptionGuardiannDeleteMaxCandidateClusters, "", vectorOptInt, "GUARDIANN"},
	"split_num_nearest_clusters":          {recordlayer.IndexOptionGuardiannSplitNumNearestClusters, "", vectorOptInt, "GUARDIANN"},
	"merge_num_nearest_clusters":          {recordlayer.IndexOptionGuardiannMergeNumNearestClusters, "", vectorOptInt, "GUARDIANN"},
	"reassign_num_neighboring_clusters":   {recordlayer.IndexOptionGuardiannReassignNumNeighboringClusters, "", vectorOptInt, "GUARDIANN"},
	"collapse_min_duplicates":             {recordlayer.IndexOptionGuardiannCollapseMinDuplicates, "", vectorOptInt, "GUARDIANN"},
}

// parseVectorIndexOptions is Java's DdlVisitor.parseVectorOptions: an unknown
// option or one for another engine is 0A000, a duplicate or unparsable value
// 42601, and values are written as Java's String.valueOf writes them.
// The keys come back in insertion order, which fixes Java's stored order.
func parseVectorIndexOptions(ctx antlrgen.IVectorIndexOptionsContext, indexName, engine string) (map[string]string, []string, error) {
	opts := map[string]string{}
	var order []string
	if engine == "GUARDIANN" {
		opts[recordlayer.IndexOptionVectorEngine] = "GUARDIANN"
		order = append(order, recordlayer.IndexOptionVectorEngine)
	}
	octx, ok := ctx.(*antlrgen.VectorIndexOptionsContext)
	if !ok || octx == nil {
		return opts, order, nil
	}
	seen := map[string]bool{}
	for _, o := range octx.AllVectorIndexOption() {
		oc, ok := o.(*antlrgen.VectorIndexOptionContext)
		if !ok {
			continue
		}
		name := unicode15.ToLowerString(oc.GetOptionName().GetText())
		spec, ok := vectorSQLOptions[name]
		key := spec.key
		if engine == "SPFRESH" {
			key = spec.spfresh
		}
		if !ok || key == "" {
			return nil, nil, api.NewErrorf(api.ErrCodeUnsupportedOperation, "unsupported vector index option '%s'", name)
		}
		if engine != "SPFRESH" && spec.engines != "*" && spec.engines != engine {
			return nil, nil, api.NewErrorf(api.ErrCodeUnsupportedOperation,
				"vector index option '%s' is not valid for the %s vector engine", name, engine)
		}
		if seen[name] {
			return nil, nil, api.NewErrorf(api.ErrCodeSyntaxError, "duplicate vector index option '%s'", name)
		}
		seen[name] = true
		order = append(order, key)
		vc, _ := oc.GetOptionValue().(*antlrgen.VectorIndexOptionValueContext)
		text := oc.GetOptionValue().GetText()
		bad := api.NewErrorf(api.ErrCodeSyntaxError, "invalid value '%s' for vector index option '%s'", text, name)
		switch spec.kind {
		case vectorOptInt:
			n, err := strconv.ParseInt(text, 10, 32)
			if err != nil {
				return nil, nil, bad
			}
			opts[key] = strconv.FormatInt(n, 10)
		case vectorOptDouble:
			f, err := strconv.ParseFloat(text, 64)
			if err != nil {
				return nil, nil, bad
			}
			opts[key] = values.JavaDoubleToString(f)
		case vectorOptBool:
			opts[key] = strconv.FormatBool(unicode15.EqualFold(text, "true"))
		case vectorOptMetric:
			if vc == nil || vc.HnswMetric() == nil {
				return nil, nil, bad
			}
			metric, err := vectorMetricName(vc.HnswMetric())
			if err != nil {
				return nil, nil, api.WrapErrorf(err, api.ErrCodeInvalidSchemaTemplate, "vector index %q", indexName)
			}
			opts[key] = metric
		}
	}
	return opts, order, nil
}

// vectorMetricName maps an hnswMetric parse node to the Java metric enum
// name the maintainer's config reader expects (e.g. "EUCLIDEAN_METRIC").
func vectorMetricName(m antlrgen.IHnswMetricContext) (string, error) {
	mc, ok := m.(*antlrgen.HnswMetricContext)
	if !ok || m == nil {
		return "", api.NewError(api.ErrCodeInvalidSchemaTemplate, "missing metric")
	}
	switch {
	case mc.EUCLIDEAN_METRIC() != nil:
		return "EUCLIDEAN_METRIC", nil
	case mc.EUCLIDEAN_SQUARE_METRIC() != nil:
		return "EUCLIDEAN_SQUARE_METRIC", nil
	case mc.COSINE_METRIC() != nil:
		return "COSINE_METRIC", nil
	case mc.DOT_PRODUCT_METRIC() != nil:
		return "DOT_PRODUCT_METRIC", nil
	default:
		return "", api.NewErrorf(api.ErrCodeUnsupportedOperation,
			"unsupported vector metric %q", m.GetText())
	}
}

// parseAsSelectIndexDefinition handles CREATE INDEX name AS SELECT … — the
// materialized-view index form (RFC-202).
//
// Mirrors Java's DdlVisitor.visitIndexAsSelectDefinition
// (DdlVisitor.java:205-219): build the metadata registered so far, plan the
// index's SELECT with the ordinary query front end against it, and hand the
// logical plan to the MaterializedViewIndexGenerator port
// (internal/relational/query/ddl) — value and aggregate forms alike; the
// value/aggregate split is the generator's (RFC-202 D1, the internal branch
// at MaterializedViewIndexGenerator.java:187).
func parseAsSelectIndexDefinition(def *antlrgen.IndexAsSelectDefinitionContext, b *metadata.Builder) error {
	indexName := functions.NormalizeIdentifier(def.GetIndexName().GetText())
	qt := def.QueryTerm()
	if qt == nil {
		return api.NewErrorf(api.ErrCodeInvalidSchemaTemplate,
			"index %q: missing query term", indexName)
	}
	// WITH ATTRIBUTES: the grammar's only attribute is LEGACY_EXTREMUM_EVER
	// (RelationalParser.g4:233-235); Java reads it as a presence flag
	// selecting the LONG-based extremum-ever maintainer (DdlVisitor.java:214).
	useLegacyExtremum := false
	if ia, ok := def.IndexAttributes().(*antlrgen.IndexAttributesContext); ok {
		for _, attr := range ia.AllIndexAttribute() {
			if ac, ok := attr.(*antlrgen.IndexAttributeContext); ok && ac.LEGACY_EXTREMUM_EVER() != nil {
				useLegacyExtremum = true
			}
		}
	}
	unique := def.UNIQUE() != nil
	// A WHERE clause makes the index SPARSE: the plan visitor installs the
	// resolved predicate on the plan's LogicalFilter, and the generator's
	// predicate arm (RFC-202 S5) serializes it into the index metadata
	// exactly as Java does (MaterializedViewIndexGenerator.java:169-172).

	// Plan the index's SELECT against the metadata built so far — Java's
	// metadataBuilder.build() + replaceSchemaTemplate (DdlVisitor.java:208-210).
	tmpl, err := b.Build()
	if err != nil {
		return err
	}
	md := tmpl.Underlying()
	if md == nil {
		// The generator over a metadata-less plan would build from unresolved
		// names (the catalog-less visitor fallback) — fail loudly (RFC-202 D4).
		return api.NewErrorf(api.ErrCodeInternalError,
			"index %q: schema template built without metadata", indexName)
	}
	// The same front-end pre-pass the production query path runs before it
	// lowers anything (planQuery, planDML). An index definition is a query, so
	// it is subject to the identical correct-or-loud boundary; without this the
	// generator would build a bare aggregate index from a windowed declaration
	// and persist it.
	if err := rejectWindowedAggregate(qt); err != nil {
		return fmt.Errorf("index %q: %w", indexName, err)
	}
	// The query resolves against the template being created, so a table it
	// names is qualified by that template's name, as Java's DdlVisitor plans
	// it against the catalog it is building (measured in
	// conformance/ws_f_table_qualifier_conformance_test.go: `FROM <tmpl>.w`
	// is accepted, `FROM S.w` refused).
	visitor := NewPlanVisitorWithTemplate(md, b.Name())
	op, err := visitor.VisitQueryTerm(qt)
	if err == nil {
		err = rejectArrayAggOrderBy(qt)
	}
	if err != nil {
		return fmt.Errorf("index %q: %w", indexName, err)
	}
	if op == nil {
		return api.NewErrorf(api.ErrCodeUnsupportedOperation,
			"index %q: unsupported index definition query", indexName)
	}
	// The mandatory FROM-resolution post-passes, the ONE sequence the
	// production query path also runs (runFromResolutionPostPasses,
	// cascades_generator.go) — column validation there is the source of
	// UNDEFINED_COLUMN for `AS SELECT nonexistent_col` (Java pin:
	// IndexTest.java:702-708). RFC-202 D4.
	if err := runFromResolutionPostPasses(op, visitor.templateName, md, md); err != nil {
		return fmt.Errorf("index %q: %w", indexName, err)
	}

	gi, err := queryddl.Generate(op, md, queryddl.Options{UseLegacyExtremumEver: useLegacyExtremum})
	if err != nil {
		return fmt.Errorf("index %q: %w", indexName, err)
	}
	b.AddGeneratedIndex(gi.TableName, indexName, gi.Root, gi.IndexType, unique, gi.Options, gi.Predicate)
	return nil
}

// rejectWindowedAggregate is the front-end pre-pass every surface that lowers a
// parse tree into a logical plan must run. It exists as one function rather
// than as an `if` repeated per call site because the OVER clause is destroyed
// by lowering: a surface that forgets the check cannot recover the distinction
// later, it can only produce a silently wrong plan. Index DDL is exactly that
// case — `CREATE INDEX i AS SELECT SUM(v) OVER (PARTITION BY g) FROM t` used to
// drop the OVER and PERSIST a global SUM index whose semantics are unrelated to
// the declaration.
func rejectWindowedAggregate(node antlr.Tree) error {
	if err := validateArrayAggCalls(node); err != nil {
		return err
	}
	if windowedAggregateInTree(node) {
		return api.NewError(api.ErrCodeUnsupportedQuery,
			"windowed aggregate (aggregate function with an OVER clause) is not supported")
	}
	return nil
}

// validateArrayAggCalls applies Java's visitAggregateWindowedFunction checks
// that precede argument resolution: aggregator, OVER, LIMIT.
func validateArrayAggCalls(node antlr.Tree) error {
	if node == nil {
		return nil
	}
	if awf, ok := node.(*antlrgen.AggregateWindowedFunctionContext); ok && awf.ARRAY_AGG() != nil {
		if awf.DISTINCT() != nil {
			return api.NewError(api.ErrCodeUnsupportedQuery, "aggregator DISTINCT is not supported")
		}
		if awf.OverClause() != nil {
			return api.NewError(api.ErrCodeUnsupportedQuery, "an OVER clause is not supported for ARRAY_AGG()")
		}
		if _, _, err := expr.ArrayAggOptions(awf); err != nil {
			return err
		}
	}
	for i := 0; i < node.GetChildCount(); i++ {
		if err := validateArrayAggCalls(node.GetChild(i)); err != nil {
			return err
		}
	}
	return nil
}

// rejectArrayAggOrderBy runs after the logical build, because Java resolves
// the arguments before refusing an in-call ORDER BY.
func rejectArrayAggOrderBy(node antlr.Tree) error {
	if node == nil {
		return nil
	}
	if awf, ok := node.(*antlrgen.AggregateWindowedFunctionContext); ok && awf.ARRAY_AGG() != nil && awf.OrderByClause() != nil {
		return api.NewError(api.ErrCodeUnsupportedQuery, "an ORDER BY clause is not supported for ARRAY_AGG()")
	}
	for i := 0; i < node.GetChildCount(); i++ {
		if err := rejectArrayAggOrderBy(node.GetChild(i)); err != nil {
			return err
		}
	}
	return nil
}

// windowedAggregateInTree reports whether the parse tree contains an aggregate
// function with an OVER clause (a windowed aggregate, e.g. `SUM(v) OVER (PARTITION
// BY g)`). General window functions are unsupported (Java has no general window
// operator either — only the vector ROW_NUMBER QUALIFY case works). Without this
// check the aggregate planner silently DROPS the OVER clause and computes a bare
// aggregate, returning WRONG results (a single SUM instead of per-partition
// window values), so the query is rejected up front.
func windowedAggregateInTree(node antlr.Tree) bool {
	if node == nil {
		return false
	}
	if awf, ok := node.(*antlrgen.AggregateWindowedFunctionContext); ok && awf.OverClause() != nil {
		return true
	}
	for i := 0; i < node.GetChildCount(); i++ {
		if windowedAggregateInTree(node.GetChild(i)) {
			return true
		}
	}
	return false
}
