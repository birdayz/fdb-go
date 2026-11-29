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

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/unicode15"
)

// gatheredSeedBake carries the positional-bake context for a gathered ordinal-seed
// input: the shared-authority per-leg windows + element slots that map a leg-column /
// element reference to its flat seed slot, a fresh seed QOV to read that slot via
// ofOrdinal, and the quantifier bound to it. It is the ONE authority every OUTER
// operator that resolves a leg column over the flat OUTPUT row shares — GROUP BY keys /
// aggregate operands (translateAggregate) and ORDER BY keys (translateSort) bake
// IDENTICALLY through it, never a per-operator copy that could drift. seedQOV is nil
// when the input is NOT a genuine ordinal seed (a name-model FALLBACK RC is ANCHORED
// and excluded); the caller then keeps the plain named quantifier and skips baking.
type gatheredSeedBake struct {
	windows      map[values.CorrelationIdentifier]values.OrdinalSeedLegWindow
	elementSlots map[string]int
	seedQOV      values.Value
	quant        expressions.Quantifier
}

// seedElementSlots derives each ELEMENT field's flat slot (its rc index, keyed by
// UPPER field name) from a gathered-cluster SELECT's result value — the ONE
// authority for the element-half of the seed's positional layout, shared by
// unnestSeedElementSlots (the E-1a existential element bake) and
// gatheredSeedBakeContext (the GROUP-BY / sort bake), so the explode-find +
// fieldValueReferencesInner derivation can't drift between them. ok=false for a
// non-windowable seed (star / AnchoredJoin result value / no Explode quantifier).
// It also returns the RC it derives from (the seed result value), so callers that
// need the seed layout (leg windows, row type) reuse the ONE cast rather than an
// unchecked re-assert.
func seedElementSlots(sel *expressions.SelectExpression) (*values.RecordConstructorValue, map[string]int, bool) {
	rc, ok := sel.GetResultValue().(*values.RecordConstructorValue)
	if !ok {
		return nil, nil, false
	}
	var innerCorr values.CorrelationIdentifier
	foundExplode := false
	for _, q := range sel.GetQuantifiers() {
		if _, isExplode := q.GetRangesOver().Get().(*expressions.ExplodeExpression); isExplode {
			innerCorr = q.GetAlias()
			foundExplode = true
			break
		}
	}
	if !foundExplode {
		return nil, nil, false
	}
	slots := map[string]int{}
	for i, f := range rc.Fields {
		if fieldValueReferencesInner(f.Value, innerCorr) {
			slots[unicode15.ToUpperString(f.Name)] = i // element slot = rc index
		}
	}
	return rc, slots, true
}

// unnestSeedElementSlots maps upper-case element names to result slots for
// existential correlation baking; seeds without an eligible Explode return nil.
func unnestSeedElementSlots(unnestExpr expressions.RelationalExpression) map[string]int {
	sel, ok := unnestExpr.(*expressions.SelectExpression)
	if !ok {
		return nil
	}
	_, slots, _ := seedElementSlots(sel)
	return slots
}

// gatheredSeedBakeContext detects a gathered ordinal seed at innerRef and builds its
// bake context. When innerRef is a genuine ordinal seed — a flat SelectExpression whose
// result RC is a NON-ANCHORED positional seed carrying an Explode element — it returns
// the per-leg windows, the element slots (the seed's OWN element fields located by
// fieldValueReferencesInner, keyed by rc index), a fresh seed QOV over the seed's row
// type, and a quantifier REBOUND to that QOV's correlation so a baked ofOrdinal read
// binds. Otherwise seedQOV is nil and quant is the plain named quantifier over
// fallbackAlias (the name-model path). namedQuantifier is a pure constructor, so
// computing the default eagerly and rebinding on a hit is free.
func (t *cascadesTranslator) gatheredSeedBakeContext(
	innerRef *expressions.Reference,
	fallbackAlias string,
) (gatheredSeedBake, error) {
	b := gatheredSeedBake{quant: t.namedQuantifier(fallbackAlias, innerRef)}
	// Find the windowed ordinal seed under the aggregate/sort input. E-1a's former
	// under-aggregate decline masked a nil-seedQOV bug, not an NLJ limit: seedElementSlots
	// looks for the Explode as a DIRECT quantifier, but the seed sits under one or more
	// IDENTITY wrappers that preserve its positional row — the EXISTS semi-join FlatMap (a
	// pure filter whose result is the outer quantifier's identity row), a CTE/derived
	// SELECT-* projection, a DISTINCT. Walk the outer-quantifier chain (bounded) to reach
	// it. Its per-leg windows + element slots are read against innerRef's output row, which
	// those identity wrappers pass through unchanged — so group keys / operands (element by
	// slot, leg columns via OrdinalSeedLegWindows) bake positionally. Without this the bake
	// gets a nil seedQOV and reads by name over the ordinal row → collapse.
	rc, elementSlots, ok := findWindowedSeed(innerRef.Get(), map[*expressions.Reference]bool{})
	if !ok {
		return b, nil
	}
	b.windows, _ = values.OrdinalSeedLegWindows(rc)
	b.elementSlots = elementSlots
	seedCorr := values.UniqueCorrelationIdentifier()
	b.quant = expressions.NamedForEachQuantifier(seedCorr, innerRef)
	seedQOV, err := b.quant.RequireFlowedObjectValue()
	if err != nil {
		return gatheredSeedBake{}, fmt.Errorf("gathered seed flowed row: %w", err)
	}
	if rc.Type() == nil || seedQOV.Type() == nil || !rc.Type().Equals(seedQOV.Type()) {
		return gatheredSeedBake{}, fmt.Errorf("gathered seed layout disagrees with its input quantifier")
	}
	b.seedQOV = seedQOV
	return b, nil
}

// exactGatheredCTEGroupKeyValue resolves the one group-key population whose
// semantic scope intentionally stays closed: a SELECT-* CTE over a gathered
// multi-source unnest, consumed as the sole input of an aggregate. Such a CTE
// is absent from cteScopes because publishing a statically reconstructed
// multi-leg schema globally can rebind columns in sibling joins. By the time
// translateAggregate runs, however, gatheredSeedBakeContext has reached the
// selected CTE body's exact positional seed. That seed is the executable
// group-input authority: its quantifier is also the GroupBy input quantifier,
// and its record declares the final output fields in ordinal order.
//
// Admit only an unresolved, unqualified one-segment key over a direct CTE
// scan, and only when its name occurs exactly once in the exact seed row. A
// duplicate or missing name remains unresolved (and translateAggregate rejects
// it loudly); projected/reshaped CTEs have no seedQOV and stay on their existing
// path. The returned FieldValue is rooted on the seed carrier itself, never on
// a fabricated QOV for the SQL CTE name, which has no runtime binding here.
func (t *cascadesTranslator) exactGatheredCTEGroupKeyValue(
	input logical.LogicalOperator,
	key logical.GroupKey,
	bake gatheredSeedBake,
) (values.Value, bool, error) {
	if key.Value != nil || key.Qualified || key.Bare == "" || len(key.Segs) != 1 ||
		key.Segs[0] != key.Bare || bake.seedQOV == nil {
		return nil, false, nil
	}
	scan, ok := input.(*logical.LogicalScan)
	if !ok || scan == nil || scan.Table == "" {
		return nil, false, nil
	}
	producer := logical.ResolveScan(scan, t.cteScope)
	if producer == nil || producer.Body() == nil {
		return nil, false, nil
	}
	seedQOV, ok := values.AsQuantifiedObjectValue(bake.seedQOV)
	if !ok {
		return nil, false, nil
	}
	// SharedFlowedType, not FlowedType: the row below is only interrogated
	// (FieldIndexUnique) and never retained or modified, so the defensive
	// rebuild is pure waste on a path the planner runs per gathered CTE key.
	seedRow, ok := values.SharedFlowedType(seedQOV).(*values.RecordType)
	if !ok || seedRow == nil {
		return nil, false, nil
	}
	ordinal, unique := seedRow.FieldIndexUnique(key.Bare)
	if !unique {
		return nil, false, nil
	}
	resolved, err := values.ResolveFieldOrdinals(seedQOV, []int{ordinal})
	if err != nil {
		return nil, false, fmt.Errorf("gathered CTE group key slot %d: %w", ordinal, err)
	}
	return resolved, true, nil
}

// exactProjectedCTEOutputGroupKeyValue resolves a group key against the exact
// row published by a projecting CTE. This is deliberately separate from
// exactGatheredCTEGroupKeyValue: a projection, sort/limit over a projection, or
// UNION reshapes the gathered seed, so a seed ordinal is no longer an ordinal
// in the aggregate input row. The aggregate's own input quantifier is the only
// executable authority for that output row.
//
// The admission is intentionally narrow. The semantic resolver must have left
// a flat one-segment key unresolved; no direct gathered-seed bake may exist;
// the logical input must be a direct scan of a registered CTE; and the exact
// translated input must prove that a positional gathered source survives below
// a reshaping wrapper. The key must occur exactly once in the quantifier's
// frozen exact RecordType. Missing and duplicate names stay unresolved and are
// rejected by translateAggregate. No QOV is fabricated for the CTE name.
func (t *cascadesTranslator) exactProjectedCTEOutputGroupKeyValue(
	input logical.LogicalOperator,
	key logical.GroupKey,
	bake gatheredSeedBake,
) (values.Value, bool, error) {
	if key.Value != nil || key.Qualified || key.Bare == "" || len(key.Segs) != 1 ||
		key.Segs[0] != key.Bare || bake.seedQOV != nil {
		return nil, false, nil
	}
	scan, ok := input.(*logical.LogicalScan)
	if !ok || scan == nil || scan.Table == "" {
		return nil, false, nil
	}
	producer := logical.ResolveScan(scan, t.cteScope)
	if producer == nil || producer.Body() == nil || bake.quant.GetRangesOver() == nil {
		return nil, false, nil
	}
	translatedInput := bake.quant.GetRangesOver().Get()
	if !positionalGatherUnbaked(translatedInput, map[*expressions.Reference]bool{}) {
		return nil, false, nil
	}
	outputQOV, err := bake.quant.RequireFlowedObjectValue()
	if err != nil {
		return nil, false, fmt.Errorf("projected CTE output row: %w", err)
	}
	if !values.SameLeg(outputQOV.Correlation(), values.NamedCorrelationIdentifier(sourceBinding(scan))) {
		return nil, false, nil
	}
	outputRow, ok := outputQOV.FlowedType().(*values.RecordType)
	if !ok || outputRow == nil {
		return nil, false, nil
	}
	ordinal, unique := outputRow.FieldIndexUnique(key.Bare)
	if !unique {
		return nil, false, nil
	}
	resolved, err := values.ResolveFieldOrdinals(outputQOV, []int{ordinal})
	if err != nil {
		return nil, false, fmt.Errorf("projected CTE output group key slot %d: %w", ordinal, err)
	}
	return resolved, true, nil
}

// findWindowedSeed walks the outer-quantifier chain of expr to find a WINDOWED ordinal
// seed SelectExpression — a non-anchored RecordConstructorValue carrying per-leg windows
// (OrdinalSeedLegWindows). The seed can sit under IDENTITY wrappers that preserve its
// positional row: the EXISTS semi-join FlatMap (a pure filter), a SELECT-* CTE/derived
// projection, a DISTINCT. It recurses ONLY through SelectExpression and
// LogicalDistinctExpression — never a GroupByExpression or any row-reshaping node, which
// changes the layout so the seed's slots no longer address the caller's input row (an
// ORDER-BY-over-GROUP-BY must NOT bake its key against the pre-group seed). The `seen`
// set of visited references makes the walk UNBOUNDED but terminating over the finite plan
// DAG — no depth cap, so a deep (e.g. N-chained DISTINCT) identity wrapper stack still
// reaches the seed rather than silently exhausting a bound and skipping the bake (which
// would read the group key by name over the ordinal row → silent NULL). Returns the seed
// rc + its element slots; ok=false when no windowed seed is reachable through those
// identity wrappers (a name-model / reshaped input → the caller skips the bake).
func findWindowedSeed(expr expressions.RelationalExpression, seen map[*expressions.Reference]bool) (*values.RecordConstructorValue, map[string]int, bool) {
	if expr == nil {
		return nil, nil, false
	}
	var quants []expressions.Quantifier
	switch e := expr.(type) {
	case *expressions.SelectExpression:
		if rc, slots, found := seedElementSlots(e); found {
			if w, _ := values.OrdinalSeedLegWindows(rc); w != nil {
				return rc, slots, true
			}
		}
		// A derived lateral source wraps its Explode in a projection/filter,
		// but the enclosing Select still publishes the same ordinal leg seed.
		// Pull its source fields onto the combined row just as for a bare
		// Explode; otherwise the group's right-leg alias binds the entire row.
		if rc, ok := e.GetResultValue().(*values.RecordConstructorValue); ok {
			if windows, _ := values.OrdinalSeedLegWindows(rc); windows != nil {
				return rc, nil, true
			}
		}
		// Only an identity result preserves a child's row coordinates. In
		// particular, existential quantifiers publish witnesses, not this row.
		owner, identity := values.AsQuantifiedObjectValue(e.GetResultValue())
		if !identity {
			return nil, nil, false
		}
		for _, q := range e.GetQuantifiers() {
			if q.GetAlias() == owner.Correlation() {
				quants = append(quants, q)
			}
		}
	case *expressions.LogicalDistinctExpression:
		quants = e.GetQuantifiers()
	case *expressions.LogicalSortExpression:
		// ORDER BY reorders ROWS, not COLUMNS — column-layout-preserving, so the seed's
		// slots still address the sort's output row. Walk it, so `SELECT * … ORDER BY`
		// aggregated ordinalizes correctly rather than skipping the bake.
		quants = e.GetQuantifiers()
	case *expressions.LogicalLimitExpression:
		// LIMIT truncates ROWS, not COLUMNS — layout-preserving, same as the sort.
		quants = e.GetQuantifiers()
	default:
		// A GroupBy / UNION / physical plan / any row-reshaping node is NOT a
		// column-identity wrapper: stop, so the seed under it is never baked against the
		// reshaped output row.
		return nil, nil, false
	}
	for _, q := range quants {
		ref := q.GetRangesOver()
		if seen[ref] {
			continue
		}
		seen[ref] = true
		if rc, slots, found := findWindowedSeed(ref.Get(), seen); found {
			return rc, slots, found
		}
	}
	return nil, nil, false
}

// positionalGatherUnbaked reports whether a WINDOWED gather seed is reachable from expr
// through POSITIONAL wrappers — the identity ones findWindowedSeed walks (Select, Distinct)
// PLUS the reshaping-but-still-positional ones it stops at (a projecting/subset
// LogicalProjection, a LogicalLimit) — while STOPPING at a GroupByExpression, which
// RE-NAMES its output so a name read there resolves correctly. It is the correct-or-loud
// detector: when findWindowedSeed (identity wrappers only) fails to reach the seed but this
// broader positional walk finds it, the input row is a positional gather whose slot the
// bake cannot address — a skipped bake would then silently mis-read by name. The caller
// refuses LOUD rather than emit that silent NULL.
func positionalGatherUnbaked(expr expressions.RelationalExpression, seen map[*expressions.Reference]bool) bool {
	if expr == nil {
		return false
	}
	var quants []expressions.Quantifier
	switch e := expr.(type) {
	case *expressions.SelectExpression:
		if rc, _, found := seedElementSlots(e); found {
			if w, _ := values.OrdinalSeedLegWindows(rc); w != nil {
				return true
			}
		}
		quants = e.GetQuantifiers()
	case *expressions.LogicalDistinctExpression:
		quants = e.GetQuantifiers()
	case *expressions.LogicalLimitExpression:
		quants = e.GetQuantifiers()
	case *expressions.LogicalSortExpression:
		quants = e.GetQuantifiers()
	case *expressions.LogicalUnionExpression:
		// UNION ALL is positional but multi-branch: findWindowedSeed can't bake one branch's
		// seed over the interleaved output, so a projecting/qualified branch under it is a
		// silent-NULL hazard the floor must catch.
		quants = e.GetQuantifiers()
	default:
		// GroupBy RE-NAMES (a name read over its output resolves — no silent NULL), and a
		// physical / non-positional node is not this hazard: stop.
		return false
	}
	for _, q := range quants {
		ref := q.GetRangesOver()
		if seen[ref] {
			continue
		}
		seen[ref] = true
		if positionalGatherUnbaked(ref.Get(), seen) {
			return true
		}
	}
	return false
}
