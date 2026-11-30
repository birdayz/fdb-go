// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, FieldValue.java, NumericAggregationValue.java,
// and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package query

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/relapi"
)

func (t *cascadesTranslator) exactSort(
	sortKeys []expressions.SortKey,
	inner expressions.Quantifier,
) expressions.RelationalExpression {
	sortExpr, err := expressions.NewLogicalSortExpression(sortKeys, inner)
	if err != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"sort has no exact flowed result row: %v", err))
		return nil
	}
	return sortExpr
}

// newLimitExprFromLogical builds the Cascades LogicalLimitExpression for a
// logical LIMIT, preserving a runtime (parameterized) row cap when present
// (RFC-156 `... <= ?` vector rank limit). The single source of truth for the
// static-vs-runtime split so every LIMIT translation site is identical.
func newLimitExprFromLogical(o *logical.LogicalLimit, q expressions.Quantifier) (*expressions.LogicalLimitExpression, error) {
	if o.LimitValue != nil {
		return expressions.NewRuntimeLogicalLimitExpression(o.LimitValue, o.Offset, q)
	}
	return expressions.NewLogicalLimitExpression(o.Limit, o.Offset, q)
}

func (t *cascadesTranslator) translateSort(tc translateCtx, s *logical.LogicalSort) expressions.RelationalExpression {
	// The translator's INPUT CONTRACT: a Sort never arrives over a Project.
	// Every logical builder defers the SELECT-list projection PAST the sort
	// (`postSortStripProj`), which is what keeps an aggregate's private
	// [keys..., calls...] row addressable to ORDER BY at all, and the arm that
	// once resolved sort keys against a projection's output SPELLINGS was
	// removed as unreachable. Nothing below reconstructs it, so a
	// Sort-over-Project would silently fall through to the flat-name bake and
	// resolve the key against whatever layout expressionOutputColumns reports
	// for a projection — a leaf-name match against a DIFFERENT domain, which
	// is a wrong sort order, not a slower plan.
	//
	// So the shape is refused here, at the consumer, in addition to being
	// pinned at each builder. The builder pins say "we do not emit this"; this
	// says "and if one ever does, it does not get silently interpreted". A
	// consumer-side guard is legitimate precisely because the logical layer's
	// builders never legally produce the shape — physical operator placement is
	// the memo's business, but what the TRANSLATOR accepts as logical input is
	// the translator's.
	if _, isProj := s.Input.(*logical.LogicalProject); isProj {
		t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
			"ORDER BY over a projection reached the translator: the SELECT-list "+
				"projection must be built ABOVE the sort. Resolving sort keys against "+
				"a projection's output names would order by a leaf-name match in the "+
				"wrong domain; an ordinal-addressed pull-up is required before this "+
				"shape may exist"))
		return nil
	}
	innerRef := t.translateRef(tc, s.Input)
	if innerRef == nil {
		return nil
	}
	// Bake each sort key that names a leg column or the element to its flat seed slot via
	// the shared gatheredSeedBakeContext (whose doc owns the rationale) — the same
	// authority GROUP BY keys bake through. Without it a gathered-seed leg-column key
	// stays an unresolved name reading a dead constant, so InMemorySort sorts on nothing
	// (the silent DESC==ASC bug). A key already carrying a resolved ordinal is left as-is
	// by the bake; a non-seed input has seedQOV nil, so keys and quantifier are untouched.
	bake, bakeErr := t.gatheredSeedBakeContext(innerRef, sourceBinding(s.Input))
	if bakeErr != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"ORDER BY input has no exact gathered-seed row: %v", bakeErr))
		return nil
	}
	sortOwner, ownerErr := bake.quant.RequireFlowedObjectValue()
	if ownerErr != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"ORDER BY input has no exact flowed object: %v", ownerErr))
		return nil
	}
	logicalAggregate := logicalAggregateUnder(s.Input)
	// The input expression's OUTPUT layout, when derivable —
	// a FLAT lazy sort key naming an output column bakes to its slot at plan
	// time (Java resolves the key against the child's result type); the
	// select's leg boundaries serve dotted keys.
	inputCols := expressionOutputColumns(innerRef.Get())
	// An ORDER BY over an AGGREGATE output binds its keys to the aggregate's
	// output ordinals, spelled CANONICALLY (AggregateKeyColumnName — the same
	// authority the aggregate's provided-ordering hint advertises), so a
	// group-key ORDER BY renders identically to the provided ordering and the
	// enforcer sort is elided (Java: the sort requirement is satisfied by the
	// streaming aggregate's own group-key order).
	sortGB := underlyingGroupBy(innerRef.Get())
	var sortGBNames []string
	if sortGB != nil {
		sortGBNames = sortGB.OutputColumnNames()
	}
	env := sortKeyEnv{
		s:                s,
		innerRef:         innerRef,
		bake:             bake,
		sortOwner:        sortOwner,
		logicalAggregate: logicalAggregate,
		inputCols:        inputCols,
		sortGB:           sortGB,
		sortGBNames:      sortGBNames,
	}
	sortKeys := make([]expressions.SortKey, len(s.Keys))
	for i, k := range s.Keys {
		sortKey, ok := t.translateSortKey(env, i, k)
		if !ok {
			return nil
		}
		sortKeys[i] = sortKey
	}
	return t.exactSort(sortKeys, bake.quant)
}

// sortKeyEnv is the per-sort context every key of a translateSort shares.
type sortKeyEnv struct {
	s                *logical.LogicalSort
	innerRef         *expressions.Reference
	bake             gatheredSeedBake
	sortOwner        values.QuantifiedObjectValue
	logicalAggregate *logical.LogicalAggregate
	inputCols        []string
	sortGB           *expressions.GroupByExpression
	sortGBNames      []string
}

// A sort NEVER sits over the grouped select's reshaping projection: both
// builders defer that projection PAST the sort (`postSortStripProj`), which
// is what keeps the aggregate's private [keys..., calls...] row addressable
// to ORDER BY at all. The pull-up-onto-projection-output arm that used to
// live here was therefore unreachable from the day it was written, and its
// two name-match loops resolved a sort key against the projection's output
// SPELLINGS — RFC-197's leaf-name-as-identity shape, in code no query could
// run. Removed rather than migrated: there is no ordinal to convert to when
// the domain it would index cannot exist.
//
// The layering that makes this so is pinned at every builder by the
// TestSortNeverSitsOverAProjection family (core/embedded) — all seven
// NewSort sites across the four contexts — and refused at this function's
// entry above, so a builder that starts emitting Sort-over-Project fails
// loudly at both ends rather than being silently reinterpreted here.
//
// translateSortKey resolves one ORDER BY key to its SortKey; ok is false when
// a typed error was recorded.
func (t *cascadesTranslator) translateSortKey(env sortKeyEnv, i int, k logical.SortKey) (expressions.SortKey, bool) {
	nf := k.NullsFirst
	v := k.Value
	// A POSITIONAL key (`ORDER BY <n>`) IS an output ordinal by SQL
	// definition: when the sort input is the SELECT-list projection, bake
	// slot n-1 of its output directly — no text-rendering
	// round-trip, which diverges for computed items whose canonical source
	// text differs from the derived output spelling (`col1 + 10` vs
	// `(COL1 + 10)`). A key whose ordinal was already resolved into
	// the select list's typed item Value (upgradeSortKeyValues) keeps
	// that Value — the input projection here can be a DERIVED source's
	// layout, whose slots are not this select's ordinals.
	exactAggregateValue := k.HasAggregateOutputOrdinal || k.AggregateOutputValueExact
	v, ok := t.bindSortKeyAggregateOutput(env, k, v)
	if !ok {
		return expressions.SortKey{}, false
	}
	v, ok = t.resolveSortKeyPosition(env, k, v)
	if !ok {
		return expressions.SortKey{}, false
	}
	// minted is the lazy carrier THIS iteration created from the key's
	// canonical text — the one value whose parse-tree segments the SortKey
	// still carries. A key that arrived with a resolved Value, or that a
	// rebase pass below rewrites, is not it, and pointer identity says so.
	if v == nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"ORDER BY key %q has no resolved Value or ordinal metadata", k.Expr))
		return expressions.SortKey{}, false
	}
	if env.sortGB != nil && !exactAggregateValue {
		t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
			"ORDER BY over GroupBy is missing exact aggregate-output metadata"))
		return expressions.SortKey{}, false
	}
	if logicalDerivedProjectionInput(env.s.Input) {
		var normalizeErr error
		v, normalizeErr = translateDerivedSortKeyToPhysicalInput(v, env.sortOwner)
		if normalizeErr != nil {
			t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
				"ORDER BY derived input key %d cannot adopt its physical output names: %v", i, normalizeErr))
			return expressions.SortKey{}, false
		}
	}
	if env.bake.seedQOV != nil {
		var bakeErr error
		v, bakeErr = bakeGatheredGroupValue(v, env.bake.windows, env.bake.elementSlots, env.bake.seedQOV)
		if bakeErr != nil {
			t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
				"ORDER BY key could not bind to the gathered seed: %v", bakeErr))
			return expressions.SortKey{}, false
		}
	}
	// An ORDER BY key still holding the carrier minted above resolves from
	// the PARSER's segments — the same conversion the projection channel
	// got, on the channel that carried the segments first.
	sortKey := expressions.SortKey{
		Value:      v,
		Reverse:    k.Dir == logical.SortDesc,
		NullsFirst: &nf,
	}
	return sortKey, true
}

// bindSortKeyAggregateOutput binds a key carrying exact aggregate-output
// metadata to the native aggregate row.
func (t *cascadesTranslator) bindSortKeyAggregateOutput(env sortKeyEnv, k logical.SortKey, v values.Value) (values.Value, bool) {
	exactAggregateOrdinal := k.HasAggregateOutputOrdinal
	if exactAggregateOrdinal {
		if env.sortGB == nil || env.logicalAggregate == nil || k.AggregateOutputOrdinal < 0 || k.AggregateOutputOrdinal >= len(env.sortGBNames) {
			t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
				"ORDER BY aggregate output ordinal is outside the native aggregate row"))
			return nil, false
		}
		var resolveErr error
		v, resolveErr = values.ResolveFieldOrdinals(env.sortOwner, []int{k.AggregateOutputOrdinal})
		if resolveErr != nil {
			t.setTranslateErr(resolveErr)
			return nil, false
		}
	} else if k.AggregateOutputValueExact {
		if env.sortGB == nil || env.logicalAggregate == nil || v == nil {
			t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
				"exact ORDER BY aggregate Value has no native aggregate row"))
			return nil, false
		}
		bound, bindErr := bindPostAggregateValue(v, env.logicalAggregate, env.sortOwner)
		if bindErr != nil {
			t.setTranslateErr(bindErr)
			return nil, false
		}
		v = bound
	}
	return v, true
}

// resolveSortKeyPosition resolves a positional key (ORDER BY <n>) against the
// input's output layout.
func (t *cascadesTranslator) resolveSortKeyPosition(env sortKeyEnv, k logical.SortKey, v values.Value) (values.Value, bool) {
	if v == nil && k.Pos > 0 && k.Pos <= len(env.inputCols) {
		var resolveErr error
		v, resolveErr = values.ResolveFieldOrdinals(env.sortOwner, []int{k.Pos - 1})
		if resolveErr != nil {
			t.setTranslateErr(resolveErr)
			return nil, false
		}
	} else if k.Pos > 0 {
		// A positional key whose slot the input's output layout cannot
		// serve (no derivable columns) must not silently fall back to the
		// TEXT rendering — that text is the RIGHT union leg's spelling
		// and misresolves. Loud, never a misread. RFC-180.
		if _, isUnion := env.innerRef.Get().(*expressions.LogicalUnionExpression); isUnion {
			t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
				"positional ORDER BY %d is not derivable from the UNION output", k.Pos))
			return nil, false
		}
	}
	return v, true
}

func logicalAggregateUnder(op logical.LogicalOperator) *logical.LogicalAggregate {
	cur := op
	for {
		switch e := cur.(type) {
		case *logical.LogicalAggregate:
			return e
		case *logical.LogicalFilter:
			cur = e.Input
		case *logical.LogicalSort:
			cur = e.Input
		case *logical.LogicalLimit:
			cur = e.Input
		default:
			return nil
		}
	}
}

// logicalDerivedProjectionInput identifies the row-preserving wrapper chain
// whose outward column names belong to a derived-table / authored CTE
// boundary. PreserveMainSource CTEs are scope envelopes; their Main source,
// not the wrapper, owns the outward schema and must not take this bridge.
func logicalDerivedProjectionInput(op logical.LogicalOperator) bool {
	switch typed := op.(type) {
	case *logical.LogicalCTE:
		return !typed.PreserveMainSource
	case *logical.LogicalFilter:
		return logicalDerivedProjectionInput(typed.Input)
	case *logical.LogicalSort:
		return logicalDerivedProjectionInput(typed.Input)
	case *logical.LogicalLimit:
		return logicalDerivedProjectionInput(typed.Input)
	case *logical.LogicalDistinct:
		return logicalDerivedProjectionInput(typed.Input)
	default:
		return false
	}
}

// translateDerivedSortKeyToPhysicalInput moves a simple derived-column ORDER
// BY key from the authored derived-row declaration onto the translated
// producer's exact output row. SQL preserves a delimited output spelling such
// as "a.b" in the semantic key, while the physical projection contract folds
// that slot to A.B. The two rows still describe the same positional object: the
// field ordinal, exact leaf type, and nullability are unchanged.
//
// TranslateProjectionInputNameNormalization is the authority for that narrow
// bridge. It admits only same-correlation concrete record rows that differ in
// top-level field names and rebuilds the complete ordinal path; no rendered
// name or runtime lookup participates. A foreign owner, nested access, or
// computed program is retained for its own binding authority. Same-owner type,
// width, record-nullability, or nested-shape drift is an error, never an
// ordinal guess.
func translateDerivedSortKeyToPhysicalInput(
	value values.Value,
	target values.QuantifiedObjectValue,
) (values.Value, error) {
	field, ok := values.AsFieldValue(value)
	if !ok {
		return value, nil
	}
	path := field.Path().Ordinals()
	if len(path) != 1 {
		return value, nil
	}
	declaration, ok := values.AsQuantifiedObjectValue(field.ChildValue())
	if !ok || declaration.Correlation() != target.Correlation() {
		return value, nil
	}
	if values.FlowedTypesEqual(declaration, target) {
		return value, nil
	}
	return values.TranslateProjectionInputNameNormalization(value, declaration, target)
}
