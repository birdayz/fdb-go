// Portions derived from FoundationDB Record Layer (PlanContext.java,
// QueryPlan.java, RecordMetaData.java, LogicalOperator.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"fmt"
	"strings"

	"fdb.dev/internal/relational/functions"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/pkg/recordlayer"
)

// runFromResolutionPostPasses is the SINGLE ordered sequence of mandatory
// FROM-resolution post-passes over a freshly built logical plan. It has
// exactly two callers — the production query path (buildCascadesPlan) and the
// AS-SELECT index DDL front end (ddl/compiler's parseAsSelectIndexDefinition), which must
// stay behaviourally identical (RFC-202 D4: the index's SELECT is planned by
// the ordinary front end). Add a sixth pass HERE, never at one call site —
// a pass added to only one side silently forks the two pipelines.
//
// schema is the resolution schema (the session's for queries,
// defaultEmbeddedTemplate for template DDL); md the metadata the plan was built
// against; unnestMD the metadata for unnest-alias validation (the session's
// cached metadata in production; the same md for DDL).
func runFromResolutionPostPasses(logicalOp logical.LogicalOperator, schema string, md, unnestMD *recordlayer.RecordMetaData) error {
	// Java's generateAccess resolves a FROM identifier as a CTE/table/view/
	// function BEFORE treating it as a correlated array field. The parser, which
	// has no metadata, may classify a template-qualified table (`FROM PA AS s,
	// s.PB`, where the alias `s` also equals the schema name) as a lateral
	// unnest; demote it back to a table scan so the table branch wins (or reject
	// AT-on-a-table with WRONG_OBJECT_TYPE). RFC-142.
	if err := demoteQualifiedTableUnnest(logicalOp, schema, md); err != nil {
		return err
	}
	// Backstop for AT-on-a-table sources (`FROM t, U AT O`, present-scalar field,
	// …) that the per-FROM-scope early pass in VisitQuery cannot reach — namely an
	// AT-on-table inside an EXISTS / scalar subquery, whose plan is attached to the
	// tree only after VisitQuery returns. Run before validateTablesAndColumns so the
	// WRONG_OBJECT_TYPE is not masked by a column-validation error. RFC-142.
	if err := rejectAtOrdinalityOnTable(logicalOp, md); err != nil {
		return err
	}
	if err := resolveQualifiedTableNames(logicalOp, schema); err != nil {
		return err
	}
	return validateTablesAndColumns(logicalOp, md)
}

// demoteQualifiedTableUnnest enforces Java's `LogicalOperator.generateAccess`
// resolution ORDER on a lateral-unnest candidate: a FROM identifier is resolved
// as a CTE / TABLE / view / function FIRST, and only falls through to
// `resolveCorrelatedIdentifier` (an in-scope correlated array field) when none
// of those match. The parser classifies a dotted comma source as a
// LogicalUnnest whenever segment 0 names a VISIBLE in-scope FROM-source alias —
// but it has no metadata, so it cannot run the table-first check. When the prior
// alias HAPPENS to equal the schema template's name (`FROM PA AS s, s.PB AS B`
// over template s), `s.PB` is in truth a qualified TABLE (`tableExists` in
// Java: qualifier == the template's name AND table `PB` exists), so the table
// branch must win — it is a
// plain cross join, never a correlated unnest. This pass walks the tree and, for
// any LogicalJoin whose Right is a template-qualified-table LogicalUnnest, demotes
// it back to a LogicalScan of the resolved bare table name (mirroring
// `resolveQualifiedTableNames` stripping `schema.` off a normal scan).
//
// When the template-qualified table carries an AT ordinal alias (`FROM PA AS s,
// s.PB AT ord`), Java's table branch still wins — but it asserts
// `atAlias.isEmpty()` and throws WRONG_OBJECT_TYPE ("'PB' is a table"). We surface
// that code HERE (early, before scope binding tries to resolve a projection
// against the would-be unnest), rather than leaving the source on the unnest path
// where the projection scope binding could fail first with a misleading
// undefined-column error. A genuine correlated array (`FROM T1, T1.arr`, where the
// qualifier `T1` is NOT the schema name) is left untouched — it is not a schema-
// qualified table, so it correctly falls through to the correlated-field path.
// RFC-142 (P2b).
func demoteQualifiedTableUnnest(op logical.LogicalOperator, templateName string, md *recordlayer.RecordMetaData) error {
	if op == nil || md == nil {
		return nil
	}
	if j, ok := op.(*logical.LogicalJoin); ok {
		if u, ok := j.Right.(*logical.LogicalUnnest); ok {
			if table, alias, isTable := qualifiedUnnestTable(u, templateName, md); isTable {
				if u.AtAlias != "" {
					// AT on a template-qualified TABLE → Java's table-branch
					// atAlias.isEmpty() assert → WRONG_OBJECT_TYPE.
					return atOnNonArrayError(strings.Join(u.Segments, "."), "a table")
				}
				demoted := logical.NewScan(table, alias, table)
				demoted.Binding = u.Binding
				j.Right = demoted
			}
		}
	}
	for _, ch := range op.Children() {
		if err := demoteQualifiedTableUnnest(ch, templateName, md); err != nil {
			return err
		}
	}
	// Children() exposes only the operator's primary input tree; the nested
	// logical plans for EXISTS / scalar subqueries are carried as side fields on
	// LogicalFilter / LogicalProject / LogicalAggregate and are NOT children. A
	// template-qualified-table LogicalUnnest can live INSIDE such a subquery
	// (`… WHERE EXISTS (SELECT 1 FROM PA AS s, s.PB AS B)`), so the table-first
	// demotion — Java's generateAccess runs at EVERY FROM-source resolution
	// point, including inside subqueries — must reach those plans too, else
	// `s.PB` is wrongly translated as a correlated unnest of the missing field
	// `PB` on source `s`. RFC-142 (P2).
	for _, sub := range subqueryPlans(op) {
		if err := demoteQualifiedTableUnnest(sub, templateName, md); err != nil {
			return err
		}
	}
	return nil
}

// rejectAtOrdinalityOnTable enforces Java's `generateAccess` AT-on-a-table
// rejection EARLY — at FROM-source analysis time, before the SELECT/WHERE column
// resolution — so the faithful WRONG_OBJECT_TYPE (42809) or UNDEFINED_TABLE
// (42F01) is the surfaced error and is NOT masked by a scope-level
// undefined-column (42703) / ambiguous (42702) raised while resolving a
// projection.
//
// The masking bug: a SINGLE-segment AT comma source (`FROM T1, U AT O`, the
// bare-source `T1, T1 AT O`) stays a LogicalUnnest (the AT shortcut in
// unnestCandidateShape) so the AT survives to a clean rejection, and the SELECT
// scope registers a VIRTUAL unnest binding (correlation = the AT alias). A
// reference to the REAL table's own column (`U.ID`) then fails to resolve at the
// scope level (the real table `U` is shadowed by the virtual binding) with a
// MASKING 42703 BEFORE translation. Running the rejection here — before any
// projection column resolution — surfaces the intended error regardless of what
// the query references.
//
// Only the single-segment item is decided here (atOnJoinSourceError): a dotted
// item is a template-qualified table (demoteQualifiedTableUnnest) or a
// correlated path the semantic collection binding resolves, where an array
// takes the AT and a non-array is refused as it is without one.
// RFC-142.
func rejectAtOrdinalityOnTable(op logical.LogicalOperator, md *recordlayer.RecordMetaData) error {
	return rejectAtOrdinalityOnTableWithCTEs(op, md, logical.CTERegistry{}, nil)
}

// rejectAtOrdinalityOnTableWithCTEs rejects an AT ORDINALITY on a table source
// (42809 / 42F01) with WITH bindings in scope: it binds op's CTE sources once,
// then validates the retained producer graph, where selected CTEs and captured
// physical sources keep their defining ownership. enclosing is the scope of the
// blocks enclosing op, whose operators Java's CTE branch reads by name; nil
// where the caller has none.
func rejectAtOrdinalityOnTableWithCTEs(op logical.LogicalOperator, md *recordlayer.RecordMetaData, registry logical.CTERegistry, enclosing *semantic.Scope) error {
	logical.BindCTESources(op, registry)
	return rejectAtOrdinalityOnTableInGraph(op, md, make(map[*logical.CTEProducer]bool), registry, enclosing)
}

// rejectAtOrdinalityOnTableInGraph walks op's block with its registry and
// enclosing scope. A CTE body or a subquery plan it descends into is its own
// block, whose enclosing scope this walk does not have (nil): its own build ran
// this pass with that scope before it was attached, and this is the backstop.
func rejectAtOrdinalityOnTableInGraph(op logical.LogicalOperator, md *recordlayer.RecordMetaData, producers map[*logical.CTEProducer]bool, registry logical.CTERegistry, enclosing *semantic.Scope) error {
	if op == nil || md == nil {
		return nil
	}
	if scan, ok := op.(*logical.LogicalScan); ok {
		if producer := scan.Source.Producer(); producer != nil && !producers[producer] {
			producers[producer] = true
			if err := rejectAtOrdinalityOnTableInGraph(producer.Body(), md, producers, registry, nil); err != nil {
				return err
			}
		}
	}
	if j, ok := op.(*logical.LogicalJoin); ok {
		if u, ok := j.Right.(*logical.LogicalUnnest); ok && u.AtAlias != "" {
			if err := atOnJoinSourceError(j.Left, u, md, registry, enclosing); err != nil {
				return err
			}
		}
	}
	for _, ch := range op.Children() {
		if err := rejectAtOrdinalityOnTableInGraph(ch, md, producers, registry, enclosing); err != nil {
			return err
		}
	}
	// AT-on-a-table can appear inside an EXISTS / scalar subquery's own FROM scope
	// (carried on side fields, not Children()) — Java's generateAccess runs at every
	// FROM point. Reach those plans too, like demoteQualifiedTableUnnest. RFC-142.
	for _, sub := range subqueryPlans(op) {
		if err := rejectAtOrdinalityOnTableInGraph(sub, md, producers, registry, nil); err != nil {
			return err
		}
	}
	return nil
}

// atOnJoinSourceError is Java's generateAccess for a comma or INNER join FROM
// item carrying AT (LogicalOperator.java:180-226), decided before binding so a
// reference the AT source's virtual binding shadows cannot mask it with 42703.
//
// Only a SINGLE-segment item is decided here. Java reads it as a CTE — which,
// for a name, is a WITH CTE or an operator of ANY fragment, the block's prior
// FROM sources and every enclosing block's (findCteMaybe: `FROM w, w AT p` and
// `EXISTS (SELECT 1 FROM h, w AT p)` under an outer w are both "'W' is a
// common table expression", measured) — or as a table, and either refuses the
// AT, WRONG_OBJECT_TYPE; anything else is an unqualified correlated
// identifier, which resolveCorrelatedIdentifier refuses as an unknown table,
// UNDEFINED_TABLE (`FROM w, nosuch AT p`, measured). registry supplies the
// WITH CTEs in scope and enclosing the enclosing blocks' sources; either may
// be empty where a caller has none.
//
// A DOTTED item is not decided here: a template-qualified table is refused by
// demoteQualifiedTableUnnest, and every other dotted item is a correlated path
// the binder resolves across every enclosing level — an array takes the AT
// (`FROM t2, n.arr AS x AT p`, `EXISTS (SELECT 1 FROM h, w.arr AS v AT p)`,
// both measured), a non-array is refused INVALID_COLUMN_REFERENCE with or
// without AT (`FROM w, w.f AS x AT p`, measured), as
// generateCorrelatedFieldAccess refuses it.
// RFC-142.
func atOnJoinSourceError(left logical.LogicalOperator, u *logical.LogicalUnnest, md *recordlayer.RecordMetaData, registry logical.CTERegistry, enclosing *semantic.Scope) error {
	if len(u.Segments) != 1 {
		return nil
	}
	name := u.Segments[0]
	probe := logical.NewScan(name, "", name)
	logical.BindCTESources(probe, registry)
	cteNamed := logical.FindVisibleScan(left, name) != nil ||
		logical.OuterSourceIsDerivedTable(left, name) ||
		logical.FindOwnerUnnest(left, name) != nil ||
		logical.FindOwnerInlineValues(left, name) != nil ||
		logical.FindOuterScanTable(left, name) != "" ||
		probe.Source.Producer() != nil ||
		scopeNamesSource(enclosing, name)
	return singleSegmentAtError(name, cteNamed, md)
}

// scopeNamesSource reports that some level of scope has a source aliased name:
// the operators of every enclosing query block, which Java's findCteMaybe
// reads as CTEs of that name. A nil scope names nothing.
func scopeNamesSource(scope *semantic.Scope, name string) bool {
	if scope == nil {
		return false
	}
	for _, src := range scope.AllSourcesRecursive() {
		if src.Alias.Name() == name {
			return true
		}
	}
	return false
}

// singleSegmentAtError is the verdict atOnJoinSourceError describes, for a
// single-name FROM item carrying AT: cteNamed reports that Java's CTE branch
// reads the name (a WITH CTE, or an operator of this or an enclosing block).
//
// The table test folds case (recordTypeExistsFold) where Java's tableExists
// compares exactly: it asks the question Go's own table resolution answers for
// the same name without the AT (a hand-written descriptor's lower-case record
// type is a table to `FROM orders`), so the AT verdict and the scan agree on
// what is a table. A DDL catalog stores the normalized spelling, where the two
// comparisons coincide.
func singleSegmentAtError(name string, cteNamed bool, md *recordlayer.RecordMetaData) error {
	switch {
	case cteNamed:
		return atOnNonArrayError(name, "a common table expression")
	case md != nil && recordTypeExistsFold(md, name):
		return atOnNonArrayError(name, "a table")
	}
	return api.NewErrorf(api.ErrCodeUndefinedTable, "Unknown table %s", name)
}

// atOnNonArrayError is Java's WRONG_OBJECT_TYPE for an AT on a FROM item that is
// not a correlated array (LogicalOperator.java:187-216), in its wording.
func atOnNonArrayError(name, kind string) error {
	return api.NewErrorf(api.ErrCodeWrongObjectType,
		"AT clause requires an array-typed column, but '%s' is %s", name, kind)
}

// subqueryPlans returns the nested logical plans an operator carries on its
// side fields (EXISTS / scalar subqueries) — the plans NOT reachable via
// Children(). These are the FROM scopes that a template-qualified-table unnest
// (or any per-source resolution) can appear in beyond the operator's primary
// input. Mirrors the set of subquery-plan fields the cascades translator walks
// (LogicalFilter / LogicalProject / LogicalAggregate). RFC-142.
func subqueryPlans(op logical.LogicalOperator) []logical.LogicalOperator {
	var plans []logical.LogicalOperator
	switch o := op.(type) {
	case *logical.LogicalFilter:
		for _, esq := range o.ExistsSubqueries {
			plans = append(plans, esq.Plan)
		}
		for _, ssq := range o.ScalarSubqueries {
			plans = append(plans, ssq.Plan)
		}
		for _, csq := range o.CorrelatedScalarSubqueries {
			plans = append(plans, csq.InnerPlan)
		}
	case *logical.LogicalProject:
		for _, ssq := range o.ScalarSubqueries {
			plans = append(plans, ssq.Plan)
		}
		for _, csq := range o.CorrelatedScalarSubqueries {
			plans = append(plans, csq.InnerPlan)
		}
	case *logical.LogicalAggregate:
		for _, esq := range o.HavingExistsSubqueries {
			plans = append(plans, esq.Plan)
		}
		for _, ssq := range o.HavingScalarSubqueries {
			plans = append(plans, ssq.Plan)
		}
	}
	return plans
}

// qualifiedUnnestTable reports whether a lateral-unnest candidate is in
// truth a template-qualified TABLE reference (Java's `tableExists` precedence),
// and if so returns the resolved bare table name and the FROM alias to scan it
// under. It is a template-qualified table IFF its segments are exactly
// `[qualifier, table]`, the qualifier case-insensitively equals the session
// schema name, and `table` resolves to a real record type — precisely Java's
// `tableExists` (one qualifier segment == schema-template name + table in the
// catalog). An AT alias does NOT change whether it is a TABLE (the caller handles
// AT separately: a table cross join when AT is absent, WRONG_OBJECT_TYPE when
// present). RFC-142.
func qualifiedUnnestTable(u *logical.LogicalUnnest, templateName string, md *recordlayer.RecordMetaData) (table, alias string, ok bool) {
	if len(u.Segments) != 2 {
		return "", "", false
	}
	if u.Segments[0] != templateName {
		return "", "", false
	}
	tableName := u.Segments[1]
	if !recordTypeExistsFold(md, tableName) {
		return "", "", false
	}
	a := u.Alias
	if a == "" || a == strings.Join(u.Segments, ".") {
		// No explicit AS: scan under the bare table name (Java defaults the
		// quantifier alias to the table name).
		a = tableName
	}
	return tableName, a, true
}

// recordTypeExistsFold reports whether md has a record type named `name`
// case-insensitively (SQL identifiers are case-folded; proto names may be mixed
// case). Mirrors cascadesTranslator.resolveRecordType's fallback. RFC-142.
func recordTypeExistsFold(md *recordlayer.RecordMetaData, name string) bool {
	// Delegates to recordTypeCI (the value-returning form) so the case-insensitive
	// record-type resolution lives in exactly one place.
	return recordTypeCI(md, name) != nil
}

// newUnnestTableResolver builds the table-first resolver (Java's `tableExists`
// precedence) the lateral-unnest classifier consults: a dotted FROM-source name
// resolves to a template-qualified TABLE — and is therefore NOT a correlated
// unnest — when its segments are exactly `[qualifier, name]`, `qualifier`
// equals the schema template's name exactly (both normalized), and `name` is a
// real record type. This mirrors Java's `tableExists`: one qualifier segment
// equal to metadataCatalog.getName() plus a table found in the catalog.
//
// A dotted reference whose qualifier is a CTE/derived alias (`cte.col`,
// `d.col`) is NOT matched here: a CTE reference in Java's `findCteMaybe` matches
// only an UNQUALIFIED name, so a qualified `cte.col` never resolves to a CTE. The
// CTE-output unnest case (`FROM cte, cte.arr`) is handled on the correlated path
// and validated against the CTE OUTPUT type — P2a (translateUnnestJoin's
// outerSourceIsCTE rejection). RFC-142.
func newUnnestTableResolver(md *recordlayer.RecordMetaData, templateName string) tableResolver {
	return func(segments []string) bool {
		if len(segments) != 2 {
			return false
		}
		if segments[0] != templateName {
			return false
		}
		return recordTypeExistsFold(md, segments[1])
	}
}

// resolveQualifiedTableNames walks the logical plan tree and resolves each
// qualified table name (template.table -> table): a scan as Java's
// SemanticAnalyzer.tableExists reads a FROM source, a DML target as its
// getTable reads a statement's table (functions.ResolveSourceTablePath and
// ResolveTargetTablePath). A scan keeps its TablePath, so a qualified name
// whose table does not exist is refused by validateTablesAndColumns as Java
// refuses it.
func resolveQualifiedTableNames(op logical.LogicalOperator, templateName string) error {
	if op == nil {
		return nil
	}
	if scan, ok := op.(*logical.LogicalScan); ok {
		path := scan.TablePath
		if path == nil {
			path = strings.Split(scan.Table, ".")
		}
		// A qualified source that is not the template's table is, in Java, no
		// table: generateAccess goes on to a view, a function and a correlated
		// field, and the last refuses the path. Go's builders have already
		// taken an alias-qualified path as a correlated field (an unnest), so
		// what reaches a scan is refused here.
		resolved, ok, err := functions.ResolveSourceTablePath(path, templateName)
		if err != nil {
			return err
		}
		if !ok {
			return functions.UnknownSourceReferenceError(path)
		}
		// Keep a DEFAULTED alias in lockstep with the strip — the same
		// alias-desync root fix the catalog sub-build path applies by
		// normalizing sq before building (logical_predicate.go, the
		// normalize-first comment): a no-alias `s.LB` parses with
		// alias == tableName == "S.LB", and leaving the dotted alias on the
		// scan while the ON-upgrade scope registers the bare "LB" makes the
		// upgraded predicate's QOV(LB) miss the leg at translation — the
		// INNER form failed leg attribution loud and the LEFT form silently
		// padded every row (review-caught by the Q37 pin family).
		if scan.Alias == scan.Table {
			scan.Alias = resolved
		}
		scan.Table = resolved
	}
	// A DML target resolves from its parse-time segments, as a scan does, so a
	// quoted target holding a dot (`"foo.tableA"`) is one name, not a schema
	// `foo` and a table `tableA`. Every builder of a DML operator sets the
	// segments; a target without them has lost them, and splitting its joined
	// name would read a quoted dot as a qualifier.
	resolveTarget := func(name string, path []string) (string, error) {
		if len(path) == 0 {
			return "", fmt.Errorf("DML target %q carries no identifier segments", name)
		}
		return functions.ResolveTargetTablePath(path, templateName)
	}
	if ins, ok := op.(*logical.LogicalInsert); ok {
		resolved, err := resolveTarget(ins.Table, ins.TablePath)
		if err != nil {
			return err
		}
		ins.Table = resolved
	}
	if del, ok := op.(*logical.LogicalDelete); ok {
		resolved, err := resolveTarget(del.Target, del.TargetPath)
		if err != nil {
			return err
		}
		del.Target = resolved
	}
	if upd, ok := op.(*logical.LogicalUpdate); ok {
		resolved, err := resolveTarget(upd.Target, upd.TargetPath)
		if err != nil {
			return err
		}
		upd.Target = resolved
	}
	for _, ch := range op.Children() {
		if err := resolveQualifiedTableNames(ch, templateName); err != nil {
			return err
		}
	}
	// Subquery plans (EXISTS / scalar) carried on side fields are not Children();
	// a template-qualified table scan can live inside one (`… EXISTS (SELECT 1 FROM
	// PA, s.PB AS B)`), so strip its `schema.` qualifier there too — the same
	// structural gap the subquery-aware demoteQualifiedTableUnnest walk covers
	// for the unnest variant. RFC-142 (P2).
	for _, sub := range subqueryPlans(op) {
		if err := resolveQualifiedTableNames(sub, templateName); err != nil {
			return err
		}
	}
	return nil
}
