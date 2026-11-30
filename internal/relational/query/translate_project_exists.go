// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, FieldValue.java, NumericAggregationValue.java,
// and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package query

import (
	"strconv"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/relapi"
)

// translateProjectOverExistsFilter folds a projection that references a
// projected EXISTS into the existential SelectExpression's result value
// (RFC-141 Phase 2). It builds a RecordConstructorValue from the projection's
// values + output aliases and passes it as the SelectExpression result value,
// so the FlatMap's result computes the projected columns — including the
// existential boolean (ExistsValue.eval reads the inner binding the FlatMap
// establishes). Returns nil to fall back to the ordinary projection path when
// any projected Value is unresolved (the walker couldn't build it).
//
// chain holds the intervening unary operators (ORDER BY / LIMIT) that sat
// between the project and the existential filter, ordered top-to-bottom (the
// element closest to the project first). They are re-applied ON TOP of the
// folded SelectExpression so ORDER BY / LIMIT semantics are preserved — the
// sort/limit operates over the projected output rows (including the computed
// existential boolean), matching Java's
// `generateSort(generateSimpleSelect(output...), orderBys)`.
func (t *cascadesTranslator) translateProjectOverExistsFilter(
	p *logical.LogicalProject,
	f *logical.LogicalFilter,
	chain []logical.LogicalOperator,
) expressions.RelationalExpression {
	f, ok := t.prepareProjectedExistsFilter(p, f)
	if !ok {
		return nil
	}
	innerRef, ok := t.translateProjectedExistsInput(f)
	if !ok {
		return nil
	}
	fields, ok := projectedExistsFields(p)
	if !ok {
		return nil
	}
	outputCount := len(fields)

	// Classify the FROM source as single-table or a (binary INNER) JOIN. This
	// drives how qualified ORDER BY keys are handled: for a single-table source
	// the merged outer row carries columns under BARE keys, so a qualified key is
	// stripped to its bare column; for a JOIN source the merged outer row carries
	// columns under QUALIFIED `LEG.COL` keys (the bare key is last-leg-wins and
	// would pick the WRONG leg — mergeRows writes both), so the qualified key must
	// be PRESERVED and resolve against the qualified merged-row key. This is the
	// sort-key analog of rebaseOuterLegValue / the P1a alias-binding fix.
	src := t.classifySortSource(f.Input)

	if t.existsFoldUnfoldable(f, chain, src, fields) {
		return nil
	}

	// ORDER BY a column that is NOT in the SELECT output (e.g.
	// `SELECT id, EXISTS(...) FROM t1 ORDER BY col1`) needs Java's
	// remainingOrderByExpressions branch (LogicalOperator.generateSelect):
	// concat the extra sort columns onto the folded projection, sort, then
	// re-project to drop them. Without this the sort key (a FieldValue over a
	// column the result record doesn't carry) silently fails to resolve and the
	// sort becomes a no-op (wrong order). We therefore append every sort-key
	// column missing from the output as an extra trailing field — those
	// reference the outer scan row, which the existential SelectExpression's
	// outer quantifier flows in full, so they resolve.
	extraSortCols := collectExtraSortColumns(chain, fields, src)
	for _, ec := range extraSortCols {
		// The hidden field is named by its QUALIFIED field reference (`T1.ID`,
		// `T2.SK`) — collision-free with an output alias that shares the bare column
		// name — and carries the source-column VALUE: a bare field over the outer
		// scan row for single-table (`FieldValue{ID}`), a QUALIFIED leg reference for
		// a JOIN (`FieldValue{Field:COL, Child:QOV(LEG)}`, which the NLJ rule's
		// rebaseOuterLegValue rewrites onto the merged row's `LEG.COL` key). The sort
		// above resolves the key to this field; the final cleanup pull-up drops it.
		fields = append(fields, values.RecordConstructorField{Name: ec.name, Value: ec.val})
	}

	resultValue := values.NewRecordConstructorValue(fields...)
	prevChain := t.existsFoldHasChain
	t.existsFoldHasChain = len(chain) > 0
	folded := t.buildExistentialSelect(f, innerRef, resultValue)
	t.existsFoldHasChain = prevChain
	if folded == nil {
		return nil
	}

	expr := t.reapplyExistsFoldChain(folded, chain, fields, src)
	if expr == nil {
		return nil
	}

	if len(extraSortCols) > 0 {
		expr = t.projectedExistsCleanup(p, expr, outputCount)
	}
	return expr
}

// prepareProjectedExistsFilter applies the early-return guards, folds
// cardinality-known EXISTS and registers the filter's scalar subqueries; ok is
// false when the fold falls back to the ordinary projection path.
func (t *cascadesTranslator) prepareProjectedExistsFilter(p *logical.LogicalProject, f *logical.LogicalFilter) (*logical.LogicalFilter, bool) {
	// This method is an early-return consumer that bypasses translateFilter.
	// A correlated-scalar carrier on f therefore cannot be left for the normal
	// LEFT-scalar lowering: the EXISTS fold would consume only f's existential
	// and uncorrelated-scalar lists and leave ScalarSubqueryValue unbound.
	// Composition has no proven row-shape contract yet, so make the boundary
	// explicit and typed-loud.
	if len(f.CorrelatedScalarSubqueries) > 0 {
		t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
			"projected EXISTS with a correlated scalar subquery in WHERE is not yet supported"))
		return nil, false
	}

	// A projected ExistsValue is a distinct consumer whose alias must stay bound
	// by the existential quantifier. Do not let the WHERE-marker fold below
	// remove that subquery and then fall back to an ordinary projection with an
	// unbound ExistsValue. Value substitution is not implemented yet, so retain
	// the explicit correct-or-loud guard before rewriting f.
	if projectionReferencesExistsSubquery(p.ProjectedValues) &&
		hasKnownExistsTruth(f.ExistsSubqueries) {
		t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
			"a projected cardinality-known EXISTS is not yet supported"))
		return nil, false
	}

	// This fold is an early-return path that bypasses translateFilter, so perform
	// the same cardinality-known WHERE substitution here before building any
	// existential quantifier. This is load-bearing for the widened arity>=3
	// gathered-cluster path: a plain projection over that shape reaches this
	// method even when the SELECT list does not contain an ExistsValue.
	//
	// Top-level WHERE markers are removed (or absorb the predicate as FALSE).
	// A known truth that remains is a distinct, unsupported consumer/boolean
	// position (projected ExistsValue, nested OR, ...); raw-semi-joining its
	// fallback plan would ignore aggregate/pagination cardinality, so reject
	// typed-loud. If every existential was folded, return nil and let the
	// ordinary project path translate p.Input: translateFilter will perform the
	// identical fold on the original logical tree.
	f = t.foldKnownExists(f)
	if hasKnownExistsTruth(f.ExistsSubqueries) {
		t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
			"a cardinality-known EXISTS in this projection-fold position is not yet supported"))
		return nil, false
	}
	if len(f.ExistsSubqueries) == 0 {
		return nil, false
	}

	// Collect the FILTER's (uncorrelated) scalar subqueries. The fold's early
	// return in translateProject bypasses translateFilter — which is where
	// f.ScalarSubqueries would otherwise be registered — so a scalar subquery in
	// the WHERE of a projected-EXISTS query (`SELECT id, EXISTS(...) FROM t1 WHERE
	// price > (SELECT MAX(x) FROM t2)`) would never be pre-evaluated, leaving its
	// value unbound (NULL) and the comparison silently dropped (RFC-141 R4,
	// the projected variant). Register them here, exactly as
	// translateFilter does, so the executor pre-evaluates and binds them. A
	// CORRELATED scalar subquery in the WHERE is not collected here (Java's
	// grammar cannot place one there either); only the uncorrelated list is
	// pre-evaluated.
	for _, ssq := range f.ScalarSubqueries {
		t.scalarSubqueries = append(t.scalarSubqueries, ScalarSubqueryPlan{
			Alias: ssq.Alias,
			Plan:  ssq.Plan,
		})
	}
	return f, true
}

// This projected-EXISTS fold does NOT force enclosure on f.Input.
// An earlier `t.inInnerCluster = true` here was a name-model producer that
// has since been retired. It was never load-bearing: f.Input
// is scan / opaque-box (translateOp clears it) / LogicalCTE, and the only f.Input
// that can carry a name-model construct is a CTE body over a join/unnest — which
// projected-EXISTS-over-CTE declines (0AF00) unconditionally, so the enclosure's
// effect on the body was always discarded. Worse, where it WOULD become
// observable it flipped the WRONG way: for an enclosed multi-source unnest body
// (`FROM A, A.arr AS x, B WHERE <spanning>`), `=true` SUPPRESSES translateFilter's
// enclosed-gather rotation (the `!t.inInnerCluster` read there) → the spanning
// conjunct lands on an unbound element → silent-0; `=false` FIRES the rotation →
// the body gets the gathered path that the direct (non-wrapped) form already
// answers correctly. So the flag suppressed correct treatment rather than
// protecting it — clearing it is correct today (discarded) and correct-direction
// when the reach gap closes. The `!t.inInnerCluster` read in translateFilter is
// CALLER-CONTEXTUAL (a filter's "merge leg vs fresh root" is not subtree-derivable),
// so there is no clean local tree predicate to replace it — the genuine decouple
// is threading enclosure context as a downward parameter (Volcano required-property
// style), booked separately in TODO.md; it is not this lift's blocker.
//
// A JOIN input is NOT translated here: buildExistentialJoinSelect re-translates the
// legs itself and ignores innerRef, and translating the enclosed join anyway both
// wastes work and trips the name-model minted-binding decline for a duplicate-alias
// FROM the fold serves fine (its binding-keyed select owns the whole construction).
func (t *cascadesTranslator) translateProjectedExistsInput(f *logical.LogicalFilter) (*expressions.Reference, bool) {
	var innerRef *expressions.Reference
	if _, isJoin := f.Input.(*logical.LogicalJoin); !isJoin {
		prevEnclosure := t.inInnerCluster
		t.inInnerCluster = false
		innerRef = t.translateRef(f.Input)
		t.inInnerCluster = prevEnclosure
		if innerRef == nil {
			return nil, false
		}
	}
	return innerRef, true
}

// projectedExistsFields builds the folded RecordConstructor's fields from the
// projection; ok is false when a projected Value is unresolved.
func projectedExistsFields(p *logical.LogicalProject) ([]values.RecordConstructorField, bool) {
	fields := make([]values.RecordConstructorField, len(p.Projections))
	for i, col := range p.Projections {
		var v values.Value
		if i < len(p.ProjectedValues) && p.ProjectedValues[i] != nil {
			v = p.ProjectedValues[i]
		} else {
			// A logical projection is required to carry either an exact Value or
			// purpose-specific non-Value metadata consumed by its owning
			// translator. The EXISTS fold has no separate slot metadata.
			return nil, false
		}
		// Verbatim, like every other output-name authority: `SELECT "id" AS
		// "x", EXISTS(…) AS "e"` reported X and E here while the plain
		// projection beside it reported x and e, because this arm mints the
		// FlatMap's result type on its own.
		name := col
		if i < len(p.Aliases) && p.Aliases[i] != "" {
			name = p.Aliases[i]
		} else if _, isField := values.AsFieldValue(v); !isField {
			// An UNALIASED COMPUTED (non-field) expression — `id + 1`, `COUNT(*)`,
			// CASE, etc. The normal projection path names it with the GENERATED
			// positional `_i` (the former column derivation's `_idx` rule;
			// executeMap also stores the value under the `_i` key). Using the
			// expression TEXT (`ID + 1`) here would change Rows.Columns() from `_0`
			// to `ID + 1` purely because an EXISTS was added — and break a downstream
			// positional reference to the generated column. Use the SAME positional
			// name so the folded column's record key + Name + Label are identical to
			// the non-EXISTS control on every axis (RecordConstructorValue.Evaluate
			// keys the row by f.Name; the former column derivation derives Name/Label from it).
			name = "_" + strconv.Itoa(i)
		}
		fields[i] = values.RecordConstructorField{Name: name, Value: v}
	}
	return fields, true
}

// existsFoldUnfoldable reports whether the fold must decline for the chained
// ORDER BY: a LEFT source with any sort, or a key the fold cannot carry.
func (t *cascadesTranslator) existsFoldUnfoldable(f *logical.LogicalFilter, chain []logical.LogicalOperator, src sortSource, fields []values.RecordConstructorField) bool {
	// F2-LEFT: Java's Cascades cannot plan ANY ORDER BY over the LEFT
	// projected-EXISTS fold (verified 4.12.11.0 — "could not plan query", even a
	// bare key), and classifySortSource classifies only INNER as a join source, so
	// a LEFT source's qualified sort key degrades to the bare last-leg-wins read and
	// mis-orders on a column-name collision (`ORDER BY q.k` when both legs have `k`).
	// Decline the fold when a LEFT source carries any ORDER BY (→ §8 → clean 0AF00),
	// matching Java exactly — never a silent wrong order. Booked follow-on if the
	// LEFT+ORDER-BY reach is ever wanted (a Go extension beyond Java's planner, with
	// LEFT classified as a join source). INNER is unaffected.
	if lj, ok := f.Input.(*logical.LogicalJoin); ok && lj.Kind == logical.JoinLeft {
		for _, op := range chain {
			if _, isSort := op.(*logical.LogicalSort); isSort {
				return true
			}
		}
	}

	// A COMPUTED (non-column) ORDER BY key that is NOT one of the projected SELECT outputs
	// cannot be carried through the fold: collectExtraSortColumns can only append NAMED
	// columns, so the sort re-applied above the folded FlatMap would read a record that lacks
	// the expression's input columns and silently mis-order (e.g. `... ORDER BY col1 + 1`
	// where `col1 + 1` is not selected). Bail the fold (→ the projected-EXISTS guard
	// rejects the query cleanly with ErrCodeUnsupportedQuery) rather than return wrong rows. A
	// SELECTED computed expression pulls up to its own output field and remains foldable.
	for _, op := range chain {
		s, ok := op.(*logical.LogicalSort)
		if !ok {
			continue
		}
		for _, k := range s.Keys {
			// A NESTED key whose source column cannot be built is unfoldable, and it
			// must bail HERE rather than fall through: it is nameable, so the
			// nameability check below would wave it past, and collectExtraSortColumns
			// would then skip it for a nil value — appending no hidden column and
			// leaving the re-applied sort reading a field the folded record lacks.
			// That is a SILENT wrong order, which is strictly worse than the loud
			// failure it replaces. Declining yields a clean unsupported error.
			if _, isNested := nestedResolvedSortKey(k); isNested {
				if src.sortKeySourceValue(k) == nil {
					return true
				}
				// SETTLED, and it must not fall through to the rendered name.
				// A nested key over a join renders THREE segments (`T1.N.SK`) and
				// sortKeyName's split takes the LAST dot, manufacturing the
				// qualifier `T1.N` — which contradicts the identity the key is
				// holding (`T1`) and is the wrong-answer population the qualifier
				// recovery census asserts at zero. The key's own correlation is
				// that identity, sortKeySourceValue used it, and there is nothing
				// left for a rendering to decide.
				continue
			}
			if src.sortKeyName(k) != "" {
				continue // a nameable column — appended as a hidden field or already in output
			}
			if k.Value == nil {
				return true // computed via raw ORDER BY text, not nameable → unfoldable
			}
			if _, ok := outputFieldValueIndex(k.Value, fields); !ok {
				return true // computed key absent from the projection → unfoldable; guard rejects
			}
		}
	}
	return false
}

// Re-apply the intervening sort/limit on top of the folded projection.
// chain is top-to-bottom; we rebuild bottom-up, wrapping the folded result
// with the operator nearest the filter first, so the original nesting is
// preserved (Project(Sort(Limit(Filter))) → Sort(Limit(FoldedSelect))).
func (t *cascadesTranslator) reapplyExistsFoldChain(folded expressions.RelationalExpression, chain []logical.LogicalOperator, fields []values.RecordConstructorField, src sortSource) expressions.RelationalExpression {
	expr := folded
	for i := len(chain) - 1; i >= 0; i-- {
		ref := expressions.InitialOf(expr)
		switch op := chain[i].(type) {
		case *logical.LogicalSort:
			expr = t.applySortOverRef(op, ref, fields, src)
		case *logical.LogicalLimit:
			limitExpr, err := newLimitExprFromLogical(op, expressions.ForEachQuantifier(ref))
			if err != nil {
				t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
					"projected EXISTS LIMIT has no exact flowed row: %v", err))
				return nil
			}
			expr = limitExpr
		default:
			// findExistsFilterUnderUnaryChain only collects Sort/Limit; any
			// other operator here is a bug — bail to the ordinary path.
			return nil
		}
		if expr == nil {
			return nil
		}
	}
	return expr
}

// Java's final pull-up: when extra ORDER BY columns were appended, re-project
// only the original output so the sort columns don't leak into the result.
//
// RFC-141 ROOT FIX (P2): the cleanup MUST reuse the ORIGINAL per-column
// alias provenance — leaving an unaliased column UNALIASED — so adding a hidden
// sort column does not change any visible column's public label. The earlier
// code force-aliased EVERY field to its datum Name (projAliases[i] = name),
// which turned `SELECT t1.id` into an explicit alias `T1.ID` (label leaked the
// qualifier) and re-aliased the EXISTS column to its raw expression. The fold's
// first `outputCount` fields are the original SELECT outputs (extras are
// appended after), so p.Aliases[i] (""==unaliased) is the original provenance.
// We also preserve each projected value's TYPE (FieldValue.Typ = the folded
// field's value type), so the EXISTS column stays BOOLEAN through the cleanup.
func (t *cascadesTranslator) projectedExistsCleanup(p *logical.LogicalProject, expr expressions.RelationalExpression, outputCount int) expressions.RelationalExpression {
	cleanupQ := expressions.ForEachQuantifier(expressions.InitialOf(expr))
	cleanupRow, err := cleanupQ.RequireFlowedObjectValue()
	if err != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"projected-EXISTS cleanup has no exact flowed row: %v", err))
		return nil
	}
	projVals := make([]values.Value, outputCount)
	projAliases := make([]string, outputCount)
	for i := 0; i < outputCount; i++ {
		// FieldValue.Field MUST equal the fold's f.Name exactly: the folded
		// output record is keyed by f.Name and FieldValue.Evaluate does an
		// exact-key lookup (no qualified→bare fallback). The cleanup column's
		// datum Name then equals that key, so a Scan never reads NULL.
		// The cleanup column reads the fold's output slot i
		// (the fold RC's first outputCount fields ARE the output columns in
		// order) — baked, so it resolves positionally on the folded row.
		resolved, resolveErr := values.ResolveFieldOrdinals(cleanupRow, []int{i})
		if resolveErr != nil {
			t.setTranslateErr(resolveErr)
			return nil
		}
		projVals[i] = resolved
		// Reuse the original SELECT-list alias (""==unaliased) so the cleanup's
		// label derivation matches the non-hidden-sort path exactly.
		if i < len(p.Aliases) {
			projAliases[i] = p.Aliases[i]
		}
	}
	outputNames, outputErr := exactLogicalProjectionOutputNames(p, projVals)
	if outputErr != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"projected-EXISTS cleanup has no exact logical output schema: %v", outputErr))
		return nil
	}
	expr = t.blockOf(projVals, projAliases, outputNames, cleanupQ)
	if expr == nil {
		return nil
	}
	return expr
}

// applySortOverRef builds a LogicalSortExpression with the given inner
// reference, deriving its sort keys from the LogicalSort's keys. The keys
// reference the projected output record's columns (the folded SelectExpression
// flows a record whose fields are the projected columns by name), so a
// FieldValue over the column name resolves against that output — mirroring
// Java's OrderByExpression.pullUp onto the projection's result value.
//
// fields are the folded projection's output fields. A sort key that references a
// SELECT-list alias whose value is a COMPUTED expression — most importantly the
// projected ExistsValue for `ORDER BY has_t2 DESC` — arrives with k.Value set to
// the raw expression (upgradeSortKeyValues copies proj.ProjectedValues[idx]). If
// that raw value were re-applied here, it would be evaluated ABOVE the FlatMap,
// where the existential binding is dead — the EXISTS sort key would be false for
// every row and the order would be wrong. pullUpSortKeyValue rewrites such a key
// to a FieldValue over the already-computed output column (Java's pull-up onto
// the lower select's getResultValue()), so the sort orders by the materialized
// boolean column.
func (t *cascadesTranslator) applySortOverRef(s *logical.LogicalSort, ref *expressions.Reference, fields []values.RecordConstructorField, src sortSource) expressions.RelationalExpression {
	sortQ := expressions.ForEachQuantifier(ref)
	outputQOV, err := sortQ.RequireFlowedObjectValue()
	if err != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"folded sort input has no exact flowed row: %v", err))
		return nil
	}
	sortKeys := make([]expressions.SortKey, len(s.Keys))
	for i, k := range s.Keys {
		nf := k.NullsFirst
		v := k.Value
		// A POSITIONAL key (`ORDER BY <n>`) IS an output ordinal by SQL
		// definition — bake slot n-1 of the folded projection's output
		// directly (see translateSort's twin; a resolved typed Value wins
		// for the same reason as there), stating the layout it indexes.
		//
		// UNREACHABLE over the 2481-query corpus: upgradeSortKeyValues resolves
		// a positional key into k.Value upstream, so k.Value is non-nil by the
		// time a positional key arrives here. That resolution is what makes this
		// arm dead; relaxing it re-arms the arm.
		if k.Value == nil && k.Pos > 0 && k.Pos <= len(fields) {
			v, err = values.ResolveFieldOrdinals(outputQOV, []int{k.Pos - 1})
			if err != nil {
				t.setTranslateErr(err)
				return nil
			}
		}
		if v == nil {
			t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
				"ORDER BY key %q has no resolved Value", k.Expr))
			return nil
		}
		v = pullUpSortKeyValue(k, v, fields, src, outputQOV)
		sortKeys[i] = expressions.SortKey{
			Value:      v,
			Reverse:    k.Dir == logical.SortDesc,
			NullsFirst: &nf,
		}
	}
	return t.exactSort(sortKeys, sortQ)
}

// pullUpSortKeyValue rewrites a sort-key Value onto the folded projection's
// output record (Java's OrderByExpression.pullUp against the select's result
// value). The fold re-applies the ORDER BY ON TOP of the folded projection, so a
// sort key must resolve to the OUTPUT field that produced it — exactly the
// correspondence the normal ORDER BY path (upgradeSortKeyValues) establishes
// when it resolves a SELECT-list alias to its projected Value.
//
// The resolution is, in priority order:
//
//  1. OUTPUT-FIELD-VALUE MATCH (pullUpToOutputField): the key's Value
//     semantically equals one of the projected output fields' Values → it is the
//     pull-up of a SELECT-list alias (or the computed EXISTS boolean), so it is
//     replaced by a FieldValue over THAT output column's name. This is the same
//     match the normal ORDER BY alias path performs: `upgradeSortKeyValues` set
//     the key's Value to the exact projected Value (pointer identity), so an
//     alias key — even one rewritten to a flat FieldValue over the underlying
//     column (`col1 AS id, id AS x ORDER BY x` rewrites `x`→FieldValue{ID} =
//     ProjectedValues[X]) — pulls up to the output field whose value it IS (`X`),
//     NOT to the output column that merely shares the underlying name (`ID`,
//     which here holds col1). Running this match FIRST for every key shape is the
//     fix for the P2a divergence: previously the FieldValue case returned
//     before trying it, so an alias whose value was a simple column read the
//     wrong output field.
//
//  2. SOURCE-COLUMN-VALUE MATCH (column keys only): a key that is a (possibly
//     qualified) column reference — `t1.id`, `col1`, `t2.sk` — resolves to the
//     output field whose VALUE is that SOURCE column. The source-column value is
//     built source-aware (src.sortKeySourceValue): a BARE FieldValue over the
//     outer scan row for single-table, a QUALIFIED leg reference for a JOIN leg
//     (resolving the AUTHORITATIVE merged-row `LEG.COL` key, never the last-leg-
//     wins bare key). The match runs against the EXTENDED output fields, which
//     include the hidden remainingOrderBy columns appended for keys not otherwise
//     projected — so a non-selected key (`ORDER BY t1.id` over `SELECT col1 AS
//     id`) pulls up to its hidden field (named by the QUALIFIED ref, collision-
//     free), and a SELECTED source column (`SELECT t1.id … ORDER BY t1.id`) pulls
//     up to that output field. Matching by VALUE — not by stripping the qualifier
//     to a bare name and searching output NAMES — is the P2b fix: the
//     bare-name search resolved a qualified source key to an unrelated output
//     alias that merely shared the bare name (sorting by the wrong column).
//
// A key matching neither is left unchanged — it resolves against the flowed
// record as-is.
func pullUpSortKeyValue(k logical.SortKey, v values.Value, fields []values.RecordConstructorField, src sortSource, outputQOV values.Value) values.Value {
	// (1) Output-field-value match on the key's RAW value — runs for EVERY key
	// shape, mirroring the normal ORDER BY alias resolution. Handles SELECT-list
	// aliases (incl. the computed EXISTS boolean) whose Value upgradeSortKeyValues
	// set to the projected Value.
	if pulled, ok := pullUpToOutputField(v, fields, outputQOV); ok {
		return pulled
	}
	// (2) Source-column-value match — a column key resolves to the output field
	// (incl. the hidden remainingOrderBy columns) whose VALUE is its source column.
	if srcVal := src.sortKeySourceValue(k); srcVal != nil {
		if pulled, ok := pullUpToOutputField(srcVal, fields, outputQOV); ok {
			return pulled
		}
	}
	// (3) Bare OUTPUT-COLUMN name over the folded output (`ORDER BY id` where
	// `id` is an output column carried through): bake the OUTPUT ordinal at
	// plan time — first-match case-insensitive, the same rule
	// the retired runtime name read (RecordType.FieldIndex) applied, so the
	// baked slot is the very one GetByName found.
	// Already-resolved key (or an outer-row reference): resolves against the
	// flowed record unchanged.
	return v
}

// pullUpToOutputField rewrites a sort-key Value to a FieldValue over the folded
// projection's OUTPUT column whose Value the key semantically equals — Java's
// OrderByExpression.pullUp onto the lower select's getResultValue(). This is the
// shared key↔output-field correspondence: a SELECT-list alias key (whose Value
// upgradeSortKeyValues set to the exact projected Value) pulls up to the output
// field it IS, not to a same-named column. Returns (rewritten, true) on a match,
// (nil, false) otherwise.
//
// A flat-name FieldValue key that is already an output column BY NAME (a bare
// column carried straight through, e.g. `ORDER BY id` where `id` is also the
// output name) is intentionally NOT matched here unless its VALUE matches an
// output field — it falls to the name-based resolution so it keeps resolving by
// name. The value match only fires when the key's Value is structurally the
// projected expression (the alias / computed case), which is precisely when
// pulling up to the output field is required for correctness.
//
// POINTER IDENTITY is preferred over structural semantic equality: when two
// output fields share a semantically-equal value (`id AS a, id AS b ORDER BY
// b`), `upgradeSortKeyValues` copied the EXACT projected Value pointer into the
// sort key, so the pointer-identical field is the one the key actually names
// (`b`). A single semantic-equality pass alone would return the first equal
// field (`a`) — harmless for the sort result (the values are equal so the order
// is identical), but it would pull up to the wrong output column name. The two
// passes keep the pulled-up name faithful to the named alias.
func pullUpToOutputField(v values.Value, fields []values.RecordConstructorField, outputQOV values.Value) (values.Value, bool) {
	index, ok := outputFieldValueIndex(v, fields)
	if !ok {
		return nil, false
	}
	resolved, err := values.ResolveFieldOrdinals(outputQOV, []int{index})
	if err != nil {
		return nil, false
	}
	// Structural correspondence identifies the slot, but the materialized
	// output owner remains the type authority. A stale/mismatched output row
	// must not turn (say) a LONG sort expression into a STRING field merely
	// because both occupy ordinal zero.
	if v == nil || v.Type() == nil || resolved.Type() == nil || !resolved.Type().Equals(v.Type()) {
		return nil, false
	}
	return resolved, true
}

func outputFieldValueIndex(v values.Value, fields []values.RecordConstructorField) (int, bool) {
	// Pass 1: exact pointer identity — the field whose Value the sort key IS.
	// The pulled-up reference carries the OUTPUT ordinal, baked at plan time —
	// the folded row is positional.
	for i, f := range fields {
		if f.Value != nil && f.Value == v {
			// The slot's type IS the projected value's type (Phase D:
			// type at birth — the flowed type, never Unknown when known).
			return i, true
		}
	}
	// Pass 2: structural semantic equality — for keys whose Value was rebuilt
	// (not pointer-copied) but is structurally the projected expression.
	for i, f := range fields {
		if f.Value != nil && values.SemanticEqualsUnderAliasMap(v, f.Value, values.EmptyAliasMap()) {
			return i, true
		}
	}
	return -1, false
}
