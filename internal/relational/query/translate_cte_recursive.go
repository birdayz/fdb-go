// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, FieldValue.java, NumericAggregationValue.java,
// and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package query

import (
	"fmt"
	"slices"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/relapi"
)

// recursiveCTECommonResultRow is the row both recursive-union inserts and the
// intervening temp-table scan publish: the seed's, named by the output list.
// Java types the temporary table by the non-recursive leg
// (SemanticAnalyzer.getRecursiveCteType) and the union by its first leg
// (RecordQuerySetPlan.mergeValues); a recursive value is fitted to it per slot
// (recursiveSlotValue).
func (t *cascadesTranslator) recursiveCTECommonResultRow(
	tc translateCtx,
	seed *values.RecordType,
	recursiveBranches []logical.LogicalOperator,
	outCols []string,
) (*values.RecordType, error) {
	if seed == nil || len(seed.Fields) != len(outCols) {
		return nil, fmt.Errorf("seed row width does not match the recursive CTE output")
	}
	fields := make([]values.Field, len(outCols))
	for i := range fields {
		fields[i] = values.Field{
			Name:      outCols[i],
			Ordinal:   i,
			FieldType: seed.Fields[i].FieldType,
		}
	}
	for branchIndex, branch := range recursiveBranches {
		var branchFields []values.Field
		if branchType, err := exactLogicalResultTypeFor(branch, t.md, t.forDDL); err == nil {
			if record, ok := branchType.(*values.RecordType); ok {
				branchFields = record.Fields
			}
		}
		// A projection-less self-reference cannot be derived by the metadata-only
		// logical typer. The provisional cteColumnsScope registration gives the
		// translator's schema walker the exact seed slots without fabricating an
		// executable scan.
		if len(branchFields) == 0 {
			branchFields = t.derivedOutputColumns(tc, branch)
		}
		if len(branchFields) != len(fields) {
			return nil, fmt.Errorf("recursive branch %d has width %d, want %d",
				branchIndex, len(branchFields), len(fields))
		}
	}
	row := &values.RecordType{Nullable: seed.Nullable, Fields: fields}
	if _, err := values.SnapshotExactType(row); err != nil {
		return nil, fmt.Errorf("recursive CTE common row is not exact: %w", err)
	}
	return row, nil
}

// recursiveSlotValue fits a value to a slot of a recursive CTE's seed-typed
// row: promoted where its type promotes, otherwise narrowed, so a NULL into a
// NOT NULL slot or a value of another type fails when it is written.
func recursiveSlotValue(value values.Value, target values.Type) (values.Value, error) {
	if value == nil || target == nil {
		return nil, fmt.Errorf("source Value or target type is nil")
	}
	if value.Type().Equals(target) {
		return value, nil
	}
	if maximum := values.MaximumType(value.Type(), target); maximum != nil && maximum.Equals(target) {
		return values.NewPromoteValueChecked(value, target)
	}
	nullableTarget := values.WithNullability(target, true)
	if maximum := values.MaximumType(value.Type(), nullableTarget); maximum != nil && maximum.Equals(nullableTarget) &&
		!value.Type().Equals(nullableTarget) {
		promoted, err := values.NewPromoteValueChecked(value, nullableTarget)
		if err != nil {
			return nil, err
		}
		value = promoted
	}
	return values.NewNarrowValue(value, target), nil
}

// translateRecursiveCTE translates a WITH RECURSIVE CTE into a
// RecursiveUnionExpression. Mirrors Java's
// QueryVisitor.handleRecursiveNamedQuery:
//  1. Partition the UNION ALL body into seed (non-recursive) and
//     recursive (self-referencing) branches.
//  2. Translate the seed branch normally.
//  3. Translate the recursive branch with the CTE self-reference
//     resolving to a TempTableScanExpression.
//  4. Wrap both legs in TempTableInsertExpression.
//  5. Create RecursiveUnionExpression with scan/insert aliases.
//  6. Translate the Main query with the CTE name resolving to the
//     RecursiveUnionExpression.
func (t *cascadesTranslator) translateRecursiveCTE(tc translateCtx, c *logical.LogicalCTE) expressions.RelationalExpression {
	logical.BindCTESources(c, t.cteScope)
	if ref := t.producerRefs[c.CTEProducer]; ref != nil {
		return t.translateOp(tc, c.Main)
	}
	previousExpr, hadExpr := t.cteExprScope[c.CTEProducer]
	previousColumns, hadColumns := t.cteColumnsScope[c.CTEProducer]
	if t.cteExprScope == nil {
		t.cteExprScope = make(map[*logical.CTEProducer]expressions.RelationalExpression)
	}
	if t.cteColumnsScope == nil {
		t.cteColumnsScope = make(map[*logical.CTEProducer][]values.Field)
	}
	defer func() {
		if hadExpr {
			t.cteExprScope[c.CTEProducer] = previousExpr
		} else {
			delete(t.cteExprScope, c.CTEProducer)
		}
		if hadColumns {
			t.cteColumnsScope[c.CTEProducer] = previousColumns
		} else {
			delete(t.cteColumnsScope, c.CTEProducer)
		}
	}()

	union, seedBranches, recursiveBranches := partitionRecursiveBranches(c)
	if union == nil {
		return nil
	}

	scanAlias := c.ScanBinding()
	insertAlias := c.InsertBinding()

	seedExpr := t.translateRecursiveSeedLeg(tc, seedBranches)
	if seedExpr == nil {
		return nil
	}

	outCols, mainCols := t.recursiveCTEColumns(c, seedBranches[0])

	seedType, ok := t.recursiveSeedRecordType(seedExpr, outCols)
	if !ok {
		return nil
	}
	commonRow, tempFields, ok := t.registerRecursiveCommonRow(tc, c, seedType, recursiveBranches, outCols)
	if !ok {
		return nil
	}

	// Normalize the seed onto that exact row. This is a no-op for the common
	// same-schema case, preserving its plan shape; a rename becomes an explicit
	// ordinal projection.
	if !seedType.Equals(commonRow) {
		seedExpr = t.normalizeRecursiveLegToOutputRow(seedExpr, commonRow)
		if seedExpr == nil {
			delete(t.cteColumnsScope, c.CTEProducer)
			return nil
		}
	}

	seedInsert, ok := t.recursiveSeedInsert(c, seedExpr, insertAlias)
	if !ok {
		return nil
	}

	if !t.registerRecursiveTempScan(c, scanAlias, commonRow, tempFields) {
		return nil
	}
	recursiveExpr := t.translateRecursiveTerm(tc, c, recursiveBranches)
	if recursiveExpr == nil {
		return nil
	}

	recursiveExpr = t.fitRecursiveLegToCommonRow(recursiveExpr, recursiveBranches[0], outCols, commonRow)
	if recursiveExpr == nil {
		return nil
	}

	recursiveInsert, ok := t.recursiveLegInsert(recursiveExpr, insertAlias)
	if !ok {
		return nil
	}

	recUnion, ok := t.buildRecursiveUnion(c, union.Distinct, seedInsert, recursiveInsert, scanAlias, insertAlias)
	if !ok {
		return nil
	}

	return t.publishRecursiveCTE(tc, c, recUnion, commonRow, mainCols)
}

// partitionRecursiveBranches splits the body's UNION into seed (no
// self-reference) and recursive (references the CTE name) branches; a nil union
// means the body is not a translatable recursive union.
func partitionRecursiveBranches(c *logical.LogicalCTE) (union *logical.LogicalUnion, seedBranches, recursiveBranches []logical.LogicalOperator) {
	// The recursive-CTE body ordinalizes where possible. An earlier blanket
	// `t.inInnerCluster = true` forced every body join name-model; lifting it
	// (surgically — this site only; inInnerCluster is a genuine enclosure flag
	// at the non-recursive unnest/existential/scalar-subquery sites, where a
	// broad lift breaks multi-source unnest) lets the gate's own arms classify
	// each body sub-join independently: a plain inner/outer body GATES and
	// takes the ordinal branch (buildOrdinalJoinResultValue → a positional row
	// aligned by position to the CTE output — Java's seed-typed frontier,
	// RecursiveUnionExpression.mergeValues); an unnest/existential body stays
	// name-model (per the gate's own classification) and keeps the dotted-split
	// normalization arm (which survives to convergence). normalizeLegToOutputColumns
	// detects the ordinalized body (any baked-ordinal projected value) and
	// re-emits POSITIONALLY; the temp table stays a positional QueryResult
	// buffer keyed by outCols in NAME-METADATA only, with a bare-outCols Datum
	// riding alongside for UNION-DISTINCT dedup and Main name resolution.

	// The body must be a UNION ALL or UNION DISTINCT.
	union, ok := c.Body().(*logical.LogicalUnion)
	if !ok || len(union.Inputs) < 2 {
		return nil, nil, nil
	}

	// Partition branches into seed (no self-reference) and recursive
	// (references the CTE name).
	for _, branch := range union.Inputs {
		if logical.ReferencesCTE(branch, c.CTEProducer) {
			recursiveBranches = append(recursiveBranches, branch)
		} else {
			seedBranches = append(seedBranches, branch)
		}
	}
	if len(seedBranches) == 0 || len(recursiveBranches) == 0 {
		return nil, nil, nil
	}
	return union, seedBranches, recursiveBranches
}

func (t *cascadesTranslator) translateRecursiveSeedLeg(tc translateCtx, seedBranches []logical.LogicalOperator) expressions.RelationalExpression {
	// Translate the seed leg. Multiple seed branches become a union.
	var seedExpr expressions.RelationalExpression
	if len(seedBranches) == 1 {
		seedExpr = t.translateOp(tc, seedBranches[0])
	} else {
		seedExpr = t.translateUnion(tc, &logical.LogicalUnion{Inputs: seedBranches, Distinct: false})
	}
	return seedExpr
}

// recursiveCTEColumns derives the temporary table's output column names from the
// seed, and the Main query's renamed column list (nil when there is no alias list).
func (t *cascadesTranslator) recursiveCTEColumns(c *logical.LogicalCTE, seedBranch logical.LogicalOperator) (outCols, mainCols []string) {
	// outCols: the column names of the temporary table the self-reference
	// reads, defined by the seed's projection. An explicit column-alias list
	// `WITH RECURSIVE d(a, b)` renames only what the Main query sees (mainCols);
	// Java's handleRecursiveNamedQuery types the temporary scan by the seed and
	// renames the finished named operator.
	//
	// The temp table is keyed under these OUTPUT names. Identifier resolution
	// keeps OUTPUT names (the source-name reverse-map has been retired), so a
	// recursive predicate `b.id = a.up` reads field UP — the CTE's OUTPUT column —
	// not the seed's source PARENT. The temp table (which the self-reference scans)
	// must therefore be keyed by UP for the join predicate to match. Both legs are
	// normalized to emit these names; nothing renames the temp table afterwards.
	// VERBATIM. extractOutputProjectionNames returns names already normalized
	// at the parse capture, so a fold here would be a second normalization — and
	// this list is what the TempTableInsert arm of expressionOutputColumns
	// publishes as the CTE's output schema, keying the temp table the
	// self-reference scans.
	//
	// An alias list of the wrong arity is ignored here, so a width disagreement
	// is reported against the seed's own labels rather than against a list
	// that does not describe it.
	seedOut := append([]string(nil), extractOutputProjectionNames(seedBranch)...)
	// A projection-less seed (`SELECT * FROM t`) exposes no projection names,
	// which silently DROPPED an explicit CTE column-alias list
	// (`WITH RECURSIVE cte(a, b) AS (SELECT * FROM t UNION ALL …)`): the alias
	// gate below never length-matched, the temp table stayed keyed by the base
	// columns, and a recursive reference to `a` was a silent NULL under the name
	// model / a loud OrdinalResolutionError under the ordinal model. It also
	// failed the plain no-alias form outright — `WITH RECURSIVE d AS
	// (SELECT * FROM t1 …)`, standard SQL, got `seed width 2 disagrees with 0
	// output columns` while its alias-list twin planned.
	//
	// THE SEED'S OUTPUT LABELS ARE A PROPERTY, and the repo already derives it.
	// Two earlier attempts here asked a downstream question instead and both
	// were wrong in the same direction — they read the join leg's DATUM KEYS
	// (`legColumns`, which qualifies `T1.ID` so `rowSlotForLegColumn` can tell
	// two legs' `K` apart at runtime) as if they were SQL labels, and then
	// tried to tell the two apart after the fact:
	//
	//   - first by testing whether a derived name CONTAINS A DOT, which cannot
	//     work: a column can genuinely be named `a.b`, and one declared that way
	//     round-trips the wire escape (`.`→`__2`, reversed by ToUserIdentifier)
	//     so it comes back dotted from a plain scan;
	//   - then by testing whether the seed RESOLVES THROUGH A JOIN, which is
	//     structural rather than textual but still a guess about where the datum
	//     keys come from — and it vetoed the explicit-alias path too, so
	//     `WITH RECURSIVE d(w, x, y, z) AS (SELECT * FROM a, b UNION ALL …)`
	//     stopped planning although it plans at this branch's base.
	//
	// ExactLogicalOutputLabels is the answer both were approximating: it walks
	// the same structure as the exact result type and simply does not add the
	// qualifier, so no consumer has to recover a label from a rendered key. Its
	// own doc states the rule — "removed STRUCTURALLY, by not adding it, never
	// by slicing at a dot".
	if len(extractOuterProjectionColumns(seedBranch)) == 0 {
		if labels, err := ExactLogicalOutputLabels(seedBranch, t.md, nil); err == nil && len(labels) > 0 {
			seedOut = labels
		}
	}
	outCols = seedOut
	// The union's quantifier names a repeated or unnamed seed column by its
	// position (QuantifierColumnNames over the seed's SQL labels).
	if labels, err := ExactLogicalOutputLabels(seedBranch, t.md, nil); err == nil && len(labels) == len(outCols) {
		if names := QuantifierColumnNames(labels); !slices.Equal(names, labels) {
			outCols = names
		}
	}
	if len(c.ColumnAliases()) > 0 && len(c.ColumnAliases()) == len(outCols) {
		mainCols = c.ColumnAliases() // normalized once, at the parse capture
	}
	return outCols, mainCols
}

// Derive the exact positional row shared by every iteration BEFORE creating
// the self-reference scan: the seed's row, which every later iteration is
// fitted to slot by slot (`0 AS level` keeps level NOT NULL, and a NULL
// `level + 1` fails when written).
func (t *cascadesTranslator) recursiveSeedRecordType(seedExpr expressions.RelationalExpression, outCols []string) (*values.RecordType, bool) {
	seedResult := seedExpr.GetResultValue()
	if seedResult == nil || seedResult.Type() == nil {
		t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
			"recursive CTE seed has no exact result type"))
		return nil, false
	}
	seedHandle, seedTypeErr := values.ExactTypeForValue(seedResult)
	if seedTypeErr != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"recursive CTE seed has no exact result type: %v", seedTypeErr))
		return nil, false
	}
	seedType, isSeedRecord := seedHandle.Type().(*values.RecordType)
	seedWidth := 0
	if isSeedRecord {
		seedWidth = len(seedType.Fields)
	}
	if !isSeedRecord || seedWidth != len(outCols) {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"recursive CTE seed width %d disagrees with %d output columns",
			seedWidth, len(outCols)))
		return nil, false
	}
	return seedType, true
}

func (t *cascadesTranslator) registerRecursiveCommonRow(
	tc translateCtx,
	c *logical.LogicalCTE,
	seedType *values.RecordType,
	recursiveBranches []logical.LogicalOperator,
	outCols []string,
) (commonRow *values.RecordType, tempFields []values.Field, ok bool) {
	// A provisional column-only registration lets projection-less recursive
	// terms derive self-reference slots without publishing an executable scan.
	// It is immediately replaced by the common row below, before translation.
	seedFields := make([]values.Field, len(outCols))
	for i := range outCols {
		seedFields[i] = values.Field{
			Name:      outCols[i],
			FieldType: seedType.Fields[i].FieldType,
			Ordinal:   i,
		}
	}
	t.cteColumnsScope[c.CTEProducer] = seedFields
	commonRow, commonErr := t.recursiveCTECommonResultRow(tc, seedType, recursiveBranches, outCols)
	if commonErr != nil {
		delete(t.cteColumnsScope, c.CTEProducer)
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"recursive CTE branches have no exact common result row: %v", commonErr))
		return nil, nil, false
	}
	tempFields = append([]values.Field(nil), commonRow.Fields...)
	t.cteColumnsScope[c.CTEProducer] = tempFields
	return commonRow, tempFields, true
}

func (t *cascadesTranslator) recursiveSeedInsert(c *logical.LogicalCTE, seedExpr expressions.RelationalExpression, insertAlias values.CorrelationIdentifier) (*expressions.TempTableInsertExpression, bool) {
	// Owning inserts (Java TempTableInsertExpression.ofCorrelated defaults
	// isOwningTempTable=true for CTE legs): the owning insert cursor snapshots
	// its table in its continuation, which lets the recursive union resume
	// mid-level.
	seedInsert, err := expressions.NewTempTableInsertExpression(
		expressions.ForEachQuantifier(expressions.InitialOf(seedExpr)), insertAlias, true,
	)
	if err != nil {
		delete(t.cteColumnsScope, c.CTEProducer)
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"recursive CTE seed insert has no exact flowed row: %v", err))
		return nil, false
	}
	return seedInsert, true
}

func (t *cascadesTranslator) registerRecursiveTempScan(c *logical.LogicalCTE, scanAlias values.CorrelationIdentifier, commonRow *values.RecordType, tempFields []values.Field) bool {
	// The self-reference temp table carries the COMMON CTE row. Thus a
	// recursive join leg anchors on the same exact contract that both inserts
	// publish (RFC-077 7.6).
	tempScan, err := expressions.NewTempTableScanExpression(scanAlias, commonRow)
	if err != nil {
		delete(t.cteColumnsScope, c.CTEProducer)
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"recursive CTE temp scan has no exact row type: %v", err))
		return false
	}
	t.cteExprScope[c.CTEProducer] = tempScan
	t.cteColumnsScope[c.CTEProducer] = tempFields
	return true
}

func (t *cascadesTranslator) translateRecursiveTerm(tc translateCtx, c *logical.LogicalCTE, recursiveBranches []logical.LogicalOperator) expressions.RelationalExpression {
	var recursiveExpr expressions.RelationalExpression
	if len(recursiveBranches) == 1 {
		recursiveExpr = t.translateOp(tc, recursiveBranches[0])
	} else {
		recursiveExpr = t.translateUnion(tc, &logical.LogicalUnion{Inputs: recursiveBranches, Distinct: false})
	}
	delete(t.cteExprScope, c.CTEProducer)
	delete(t.cteColumnsScope, c.CTEProducer)
	return recursiveExpr
}

// Normalize the recursive leg's output columns to the temporary table's
// schema (outCols), which the seed's names define. The recursive branch often uses
// qualified column references (e.g. SELECT b.id, b.parent) which produce
// datum keys like "B.ID"; without this normalization the outer query (and
// DFS recursion) can't find the expected columns, yielding NULL for every row.
//
// The temp table is keyed under outCols so it agrees with the recursive
// predicates, which read the seed's columns (the source-name reverse-map
// has been retired). recursiveRemapValues never persists a qualified key:
// each read is FieldValue{Field: <bare>, Child: QOV(<qualifier>)} — it reads
// the qualified datum key ("B.ID") while projectionColumnName returns the BARE
// field, so the qualified key (which would collide with the next recursion
// level's same-qualified join side and stall the recursion one level early) is
// never copied in.
func (t *cascadesTranslator) fitRecursiveLegToCommonRow(recursiveExpr expressions.RelationalExpression, recursiveBranch logical.LogicalOperator, outCols []string, commonRow *values.RecordType) expressions.RelationalExpression {
	recCols := extractOuterProjectionColumns(recursiveBranch)
	if len(outCols) > 0 && len(recCols) > 0 && len(outCols) == len(recCols) {
		recursiveExpr = t.normalizeRecursiveLegToOutputRow(recursiveExpr, commonRow)
		if recursiveExpr == nil {
			return nil
		}
	} else if recursiveExpr.GetResultValue() == nil ||
		!recursiveExpr.GetResultValue().Type().Equals(commonRow) {
		// A projection-less recursive term can already expose the exact common
		// row. If it does not, it still needs the same typed positional bridge;
		// do not let the strict RecursiveUnion constructor be the first place the
		// mismatch becomes visible.
		recursiveExpr = t.normalizeRecursiveLegToOutputRow(recursiveExpr, commonRow)
		if recursiveExpr == nil {
			return nil
		}
	}
	return recursiveExpr
}

func (t *cascadesTranslator) recursiveLegInsert(recursiveExpr expressions.RelationalExpression, insertAlias values.CorrelationIdentifier) (*expressions.TempTableInsertExpression, bool) {
	// Wrap recursive leg in TempTableInsert.
	recursiveRef := expressions.InitialOf(recursiveExpr)
	recursiveInsert, err := expressions.NewTempTableInsertExpression(
		expressions.ForEachQuantifier(recursiveRef), insertAlias, true,
	)
	if err != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"recursive CTE recursive insert has no exact flowed row: %v", err))
		return nil, false
	}
	return recursiveInsert, true
}

func (t *cascadesTranslator) buildRecursiveUnion(
	c *logical.LogicalCTE,
	distinct bool,
	seedInsert, recursiveInsert *expressions.TempTableInsertExpression,
	scanAlias, insertAlias values.CorrelationIdentifier,
) (*expressions.RecursiveUnionExpression, bool) {
	// Build RecursiveUnionExpression.
	seedInsertRef := expressions.InitialOf(seedInsert)
	recursiveInsertRef := expressions.InitialOf(recursiveInsert)
	strategy := expressions.TraversalAny
	switch c.TraversalOrder() {
	case logical.TraversalLevelOrder:
		// An EXPLICIT level_order pins the level union (Java LEVEL gates
		// the DFS rule off); only the clause-less ANY leaves the choice
		// to the cost model.
		strategy = expressions.TraversalLevel
	case logical.TraversalPreOrder:
		strategy = expressions.TraversalPreorder
	case logical.TraversalPostOrder:
		strategy = expressions.TraversalPostorder
	}
	var recUnion *expressions.RecursiveUnionExpression
	var err error
	if distinct {
		recUnion, err = expressions.NewRecursiveUnionExpressionDistinct(
			expressions.ForEachQuantifier(seedInsertRef),
			expressions.ForEachQuantifier(recursiveInsertRef),
			scanAlias, insertAlias,
			strategy,
		)
	} else {
		recUnion, err = expressions.NewRecursiveUnionExpression(
			expressions.ForEachQuantifier(seedInsertRef),
			expressions.ForEachQuantifier(recursiveInsertRef),
			scanAlias, insertAlias,
			strategy,
		)
	}
	if err != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"recursive CTE branches have no exact common result row: %v", err))
		return nil, false
	}
	return recUnion, true
}

// publishRecursiveCTE registers the finished union for the CTE name and
// translates the Main query over it.
func (t *cascadesTranslator) publishRecursiveCTE(tc translateCtx, c *logical.LogicalCTE, recUnion *expressions.RecursiveUnionExpression, commonRow *values.RecordType, mainCols []string) expressions.RelationalExpression {
	// The column-alias list renames the finished union for the Main query, as
	// translateCTE's renaming Project does for a non-recursive body.
	var cteResult expressions.RelationalExpression = recUnion
	mainCommon := commonRow
	if mainCols != nil {
		mainCommon = recordWithFieldNames(commonRow, mainCols)
		cteResult = t.normalizeRecursiveLegToOutputRow(recUnion, mainCommon)
		if cteResult == nil {
			return nil
		}
	}
	if t.producerRefs == nil {
		t.producerRefs = make(map[*logical.CTEProducer]*expressions.Reference)
	}
	if t.recursiveProducerRows == nil {
		t.recursiveProducerRows = make(map[*logical.CTEProducer]*values.RecordType)
	}
	t.producerRefs[c.CTEProducer] = expressions.InitialOf(cteResult)
	t.recursiveProducerRows[c.CTEProducer] = mainCommon

	// Register the result so the Main query's scan of the CTE name resolves to
	// it. The OUTWARD column schema is mainCommon — so a CTE reference used as a
	// JOIN LEG in the Main query anchors instead of falling back to the opaque
	// merge (RFC-077 7.6).
	t.cteExprScope[c.CTEProducer] = cteResult
	t.cteColumnsScope[c.CTEProducer] = append([]values.Field(nil), mainCommon.Fields...)
	result := t.translateOp(tc, c.Main)
	delete(t.cteExprScope, c.CTEProducer)
	delete(t.cteColumnsScope, c.CTEProducer)
	return result
}

// recordWithFieldNames is row with its fields renamed positionally.
func recordWithFieldNames(row *values.RecordType, names []string) *values.RecordType {
	fields := append([]values.Field(nil), row.Fields...)
	for i := range fields {
		fields[i].Name = names[i]
	}
	return &values.RecordType{Nullable: row.Nullable, Fields: fields}
}

// extractOuterProjectionColumns returns the SOURCE column names from the
// outermost LogicalProject in a logical operator tree. Returns nil if
// no LogicalProject is found. Used by translateRecursiveCTE to detect
// schema mismatches between seed and recursive branches. These are the
// READ side (what the branch's projection pulls from its input); the
// OUTPUT names a reference resolves against are extractOutputProjectionNames.
func extractOuterProjectionColumns(op logical.LogicalOperator) []string {
	if p, ok := op.(*logical.LogicalProject); ok {
		return p.Projections
	}
	return nil
}

// extractOutputProjectionNames returns the OUTPUT column names of the outermost
// LogicalProject — the alias when present, else the source column name. These
// are the names a reference to the branch resolves against (Java resolves to the
// output attribute verbatim). Returns nil if no LogicalProject is found.
func extractOutputProjectionNames(op logical.LogicalOperator) []string {
	p, ok := op.(*logical.LogicalProject)
	if !ok {
		return nil
	}
	out := make([]string, len(p.Projections))
	for i := range p.Projections {
		if i < len(p.Aliases) && p.Aliases[i] != "" {
			out[i] = p.Aliases[i]
			continue
		}
		// A COLUMN REFERENCE takes the DISPLAY name — the same one the result
		// set reports. Its projection TEXT is not that name: a nested read
		// writes `n.sk`, and keying the temp table by N.SK left every
		// reference to the CTE — which resolves the SQL column SK — reading a
		// column the row does not have (`edge lookup R: read as
		// RECORD(SK:LONG?), declared RECORD(N.SK:LONG?)`). The qualifier is an
		// internal slot key; it does not cross into a name a user writes.
		//
		// Only a reference. A COMPUTED slot's text is its own name here (a
		// caller may have put the output name in it), and rendering the value
		// instead would name `0 AS level` the column "0".
		if i < len(p.ProjectedValues) && p.ProjectedValues[i] != nil {
			if _, isReference := values.AsFieldValue(p.ProjectedValues[i]); isReference {
				out[i] = values.DisplayColumnName(p.ProjectedValues[i], "")
				continue
			}
		}
		out[i] = p.Projections[i]
	}
	return out
}

// normalizeLegToOutputColumns wraps a recursive-CTE leg in an exact ordinal
// projection and re-emits its slots under the CTE's output names. The leg's
// flowed record is the sole layout authority: every source read resolves by
// position, so dotted aliases and computed display strings are never parsed
// back into correlations. The wrapper also gives both recursive-union arms the
// same names without changing their positional result contract.
func (t *cascadesTranslator) normalizeLegToOutputColumns(
	leg expressions.RelationalExpression,
	outCols []string,
) expressions.RelationalExpression {
	q := expressions.ForEachQuantifier(expressions.InitialOf(leg))
	row, err := q.RequireFlowedObjectValue()
	if err != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"recursive CTE leg has no exact flowed row: %v", err))
		return nil
	}
	projected := make([]values.Value, len(outCols))
	for i := range outCols {
		projected[i], err = values.ResolveFieldOrdinals(row, []int{i})
		if err != nil {
			t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
				"recursive CTE output slot %d does not resolve: %v", i, err))
			return nil
		}
	}
	return t.blockOf(projected, append([]string(nil), outCols...), nil, q)
}

// normalizeRecursiveLegToOutputRow re-emits one recursive-CTE leg under the
// exact common positional row derived for the recursion. Resolving by ordinal
// preserves source identity, and recursiveSlotValue fits each slot to it.
func (t *cascadesTranslator) normalizeRecursiveLegToOutputRow(
	leg expressions.RelationalExpression,
	outputRow *values.RecordType,
) expressions.RelationalExpression {
	if leg == nil || outputRow == nil {
		t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
			"recursive CTE normalization has no exact source or output row"))
		return nil
	}
	q := expressions.ForEachQuantifier(expressions.InitialOf(leg))
	row, err := q.RequireFlowedObjectValue()
	if err != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"recursive CTE leg has no exact flowed row: %v", err))
		return nil
	}
	projected := make([]values.Value, len(outputRow.Fields))
	outputNames := make([]string, len(outputRow.Fields))
	for i, field := range outputRow.Fields {
		resolved, resolveErr := values.ResolveFieldOrdinals(row, []int{i})
		if resolveErr != nil {
			t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
				"recursive CTE output slot %d does not resolve: %v", i, resolveErr))
			return nil
		}
		projected[i], err = recursiveSlotValue(resolved, field.FieldType)
		if err != nil {
			t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
				"recursive CTE output slot %d cannot adopt the common type: %v", i, err))
			return nil
		}
		outputNames[i] = field.Name
	}
	result := t.blockResult(projected, nil, outputNames)
	if result == nil {
		return nil
	}
	if !result.Type().Equals(outputRow) {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"recursive CTE normalization produced %v, want %v", result.Type(), outputRow))
		return nil
	}
	return t.blockSelectOf(result, q)
}
