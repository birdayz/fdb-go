// Portions derived from FoundationDB Record Layer (ImplementDistinctRule.java,
// LogicalDistinctExpression.java, ImplementationCascadesRule.java,
// MetaDataPlanContext.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/matching"
	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
)

// Go extension: Java's fdb-relational 4.11.1.0 rejects SELECT DISTINCT for most
// query shapes; Go supports it broadly via this rule and the hash-distinct executor.
//
// ImplementDistinctFinalRule is the PLANNING-phase rule for
// LogicalDistinctExpression. Ports Java's ImplementDistinctRule
// (ImplementationCascadesRule<LogicalDistinctExpression>).
//
// For each physical FinalMember, the rule checks two sources of
// distinctness information:
//
//  1. Physical-level DistinctRecordsProperty — per-member, matching
//     Java's ImplementDistinctRule 1:1. A scan on a unique index, an
//     identity-mapping MapPlan, etc. propagate distinctness through
//     the property system.
//  2. Logical-level PRIMARY KEY column coverage — Go extension,
//     fallback. If the projected columns cover a primary key, ALL physical
//     plans are guaranteed distinct (equivalent to Java's "strictlySorted"
//     path where all partition members get elided). Primary-key uniqueness
//     is a storage invariant, so this license is unconditional.
//  3. Logical-level SECONDARY UNIQUE index coverage — see
//     secondaryUniqueEliminationProof. Unlike 1 and 2 this license rests on
//     MUTABLE STORE STATE, so the yielded plan carries the proving index's
//     name as a stamp and the index becomes a plan dependency revalidated in
//     every execution transaction.
//
// The order matters and is enforced in yieldElidedOrWrapped: 1, then 2, then 3,
// and ONLY 3 stamps. An elision the property path or the primary key already
// justified must not record a dependency its correctness does not rest on.
//
// When any check passes, the Distinct operator is elided and the
// inner plan is yielded directly. Otherwise, the inner is wrapped
// with RecordQueryDistinctPlan.
//
// This rule subsumes the former DistinctOnUniqueElimRule (which ran
// during EXPLORE). Moving the elimination check to PLANNING matches
// Java's architecture: ImplementDistinctRule is an
// ImplementationCascadesRule, not an exploration rule.
type ImplementDistinctFinalRule struct {
	matcher matching.BindingMatcher
}

func NewImplementDistinctFinalRule() *ImplementDistinctFinalRule {
	return &ImplementDistinctFinalRule{
		matcher: NewExpressionMatcher[*expressions.LogicalDistinctExpression]("logical_distinct_final"),
	}
}

func (r *ImplementDistinctFinalRule) Matcher() matching.BindingMatcher { return r.matcher }

func (r *ImplementDistinctFinalRule) OnMatch(call *ImplementationRuleCall) {
	d := call.Bindings.Get(r.matcher).(*expressions.LogicalDistinctExpression)
	qs := d.GetQuantifiers()
	if len(qs) == 0 {
		return
	}
	innerRef := qs[0].GetRangesOver()
	if innerRef == nil {
		return
	}

	// Check if projected columns cover a unique key (PK or unique index).
	// If so, ALL plans are distinct regardless of their physical
	// properties. This must check the Projection expression specifically,
	// not just innerRef.Get() which might return a Filter or other
	// expression merged into the same Reference during REWRITING.
	pkDistinct := false
	var proof secondaryUniqueProof
	if call.Context != nil {
		if m := distinctInputBlock(innerRef); m != nil {
			pkDistinct = distinctEliminatedByUniqueKey(m, call.Context)
			if !pkDistinct {
				proof = secondaryUniqueEliminationProof(m, call.Context)
			}
		}
	}

	// Java-aligned: use PlanPartitions filtered by StoredRecord. Each
	// partition is evaluated independently — if its plans are already
	// distinct (PK-level), the Distinct is absorbed; otherwise wrapped.
	// Mirrors Java's ImplementDistinctRule which uses
	// filterPlanPartitions(StoredRecordProperty.storedRecord()).
	partitions := ToPlanPartitions(innerRef)

	handled := false
	for _, partition := range partitions {
		if !partition.GetPartitionPropertiesMap().GetBool(properties.PropStoredRecord) {
			continue
		}
		handled = true

		for _, expr := range partition.GetExpressions() {
			r.yieldElidedOrWrapped(call, expr,
				partition.IsDistinct() && expressionRecordIdentityMatchesLogicalEquality(expr),
				pkDistinct, proof)
		}
	}

	// Logical-level fallback: if projected columns cover a unique key,
	// ALL physical plans are guaranteed distinct. This fires when no
	// StoredRecord partitions were found (e.g. unit tests without full
	// PLANNING, or when the fallback partitioner doesn't set properties).
	if !handled {
		allDistinct := false
		var fallbackProof secondaryUniqueProof
		if call.Context != nil {
			innerExpr := innerRef.Get()
			allDistinct = distinctEliminatedByUniqueKey(innerExpr, call.Context)
			if !allDistinct {
				fallbackProof = secondaryUniqueEliminationProof(innerExpr, call.Context)
			}
		}

		for _, m := range innerRef.AllMembers() {
			if _, ok := m.(physicalPlanExpression); !ok {
				continue
			}
			// No PropDistinctRecords partition exists on this path, so the
			// property license cannot be consulted; the PK arm is the first
			// license available and the secondary-UNIQUE arm the last.
			r.yieldElidedOrWrapped(call, m, false, allDistinct, fallbackProof)
		}
	}
}

// yieldElidedOrWrapped applies the rule's LICENSE ORDER and is the sole site
// that decides whether an elided plan carries a §5.2 proof stamp.
//
// The order is not a tidiness preference, it is a correctness requirement.
// PropDistinctRecords — Java's own mechanism, the only thing
// ImplementDistinctRule reads — licenses the elision on its own for many plans,
// and so does primary-key coverage. Both are unconditional: a PK is a storage
// invariant, and record distinctness is a property of the plan itself. Neither
// depends on an index's mutable state, so neither may stamp. Stamping a plan
// whose elision one of them already justified would record a dependency the
// plan's correctness does not rest on, and transitioning that index would then
// fail a statement that would have been correct regardless — the over-scoping
// this design rejects, arrived at from the other direction.
//
// Of the two, only PropDistinctRecords can COINCIDE with a firing secondary
// proof, and that is what makes the order load-bearing rather than tidy: the
// caller computes the proof only when the PK license is absent, so those two are
// mutually exclusive and their relative order is unobservable. The property
// license is computed per expression inside the partition loop, independently of
// the PK license, so it is the arm that can hold while a proof is also in hand —
// and reordering the two arms then stamps a plan that did not need it.
//
// So a stamp is written only when the secondary-UNIQUE proof is the SOLE
// license. When the yielded plan cannot carry a stamp, the elision is DECLINED
// and the physical distinct is kept: a proof whose dependency cannot be recorded
// is a proof that survives an index transition unguarded, which is worse than
// the redundant operator it would have removed.
//
// The last arm is R3, and it is a FLOOR rather than a fallback that can fail.
// When clauses 1-7 hold but the exempt set could not be proved empty, the
// operator is kept and NARROWED: only rows carrying an exempt key component
// enter the seen-set. That needs no fact about the stream at all, so it always
// applies where a qualifying index exists — and it still records the dependency,
// because its soundness rests on the index's uniqueness exactly as the elision's
// does.
func (r *ImplementDistinctFinalRule) yieldElidedOrWrapped(
	call *ImplementationRuleCall,
	expr expressions.RelationalExpression,
	propertyLicensed bool,
	pkLicensed bool,
	proof secondaryUniqueProof,
) {
	if propertyLicensed || pkLicensed {
		call.YieldFinalExpression(expr)
		return
	}
	if proof.FullElision {
		if stamped := stampDistinctProof(expr, proof.IndexName); stamped != nil {
			call.YieldFinalExpression(stamped)
			return
		}
	}
	w, err := newPhysicalDistinctFor(call, expr)
	if err != nil {
		call.Fail(err)
		return
	}
	if w == nil {
		return
	}
	if proof.IndexName != "" {
		if distinct, ok := w.(*plans.RecordQueryDistinctPlan); ok {
			w = distinct.WithNarrowedDedup(
				proof.IndexName, exemptSlotsFor(distinct.GetInner(), proof))
		}
	}
	call.YieldFinalExpression(w)
}

// exemptSlotsFor maps the proving index's key columns onto positions in the
// DEDUP KEY's slot order — the order distinctKey packs, which distinctKeyColumns
// is the authority for ("distinctKey packs exactly these positional slots").
//
// Resolving against that list rather than re-deriving a position is what keeps
// the executor's test aimed at the right slots: a projection may carry columns
// the index does not key, and testing those would retain rows the index already
// proves unique.
//
// nil is returned whenever ANY key column has no statable position — an
// expression-valued projection, a lazy or foreign-domain reference, a
// non-projection inner whose schema the walk cannot line up. nil means "test
// every slot", which OVER-approximates the exempt set: more rows are
// deduplicated than necessary, which costs performance and cannot drop a row.
// Under-approximating would drop rows, so the unstatable case has exactly one
// safe direction and this is it.
func exemptSlotsFor(inner plans.RecordQueryPlan, proof secondaryUniqueProof) []int {
	if inner == nil || len(proof.KeyOrdinals) == 0 || !proof.Layout.IsKnown() {
		return nil
	}
	slotColumns := distinctKeyColumns(inner)
	if len(slotColumns) == 0 {
		return nil
	}
	positionOfOrdinal := map[int]int{}
	for position, column := range slotColumns {
		fv, isField := values.AsFieldValue(column)
		if !isField {
			continue
		}
		identity, stated := values.CorrelatedFieldIdentityIn(fv, proof.Layout)
		if !stated {
			continue
		}
		positionOfOrdinal[identity.Ordinal] = position
	}
	slots := make([]int, 0, len(proof.KeyOrdinals))
	for _, keyOrdinal := range proof.KeyOrdinals {
		position, found := positionOfOrdinal[keyOrdinal]
		if !found {
			return nil
		}
		slots = append(slots, position)
	}
	return slots
}

// stampDistinctProof returns a copy of a physical expression carrying the name
// of the secondary UNIQUE index that licensed eliding a DISTINCT over it, or nil
// when the expression is not a plan that can carry one. Asking for the
// CAPABILITY (plans.DistinctProofStampable) rather than switching on concrete
// plan types is what keeps a new plan type from silently becoming an unguarded
// elision: a type that cannot carry the proof declines the elision instead.
func stampDistinctProof(
	expr expressions.RelationalExpression, indexName string,
) expressions.RelationalExpression {
	stampable, ok := expr.(plans.DistinctProofStampable)
	if !ok {
		return nil
	}
	stamped, ok := stampable.WithDistinctProofIndexName(indexName).(expressions.RelationalExpression)
	if !ok {
		return nil
	}
	return stamped
}

// distinctEliminatedByUniqueKey checks whether the projected column set
// covers all columns of a PRIMARY KEY, making the DISTINCT operator
// redundant. Secondary unique indexes are not admitted as proofs; the
// reasoning is at the bottom of this function, where they are declined.
func distinctEliminatedByUniqueKey(
	innerExpr expressions.RelationalExpression,
	ctx PlanContext,
) bool {
	// The proof is stated in ONE layout — the scan row both the projected
	// references and the metadata key columns address. An unstatable layout (a
	// multi-record-type scan degrades to unknown, a physical inner has no scan
	// expression here) fails closed: the per-FinalMember PropDistinctRecords
	// check is the primary path and a declined elision costs a DISTINCT that was
	// redundant, never a duplicate row.
	layoutType, layout := scanRowLayout(innerExpr)
	if !layout.IsKnown() {
		return false
	}
	projectedOrds, statable := collectProjectedOrdinals(innerExpr, layout)
	if !statable {
		return false
	}

	recordTypes := findRecordTypes(innerExpr)
	if len(recordTypes) == 0 {
		return false
	}

	// A visible PK is globally unique only inside one record type. In a
	// multi-type stream, A/1 and B/1 are different physical primary keys but
	// collide after projecting the visible ID coordinate.
	if len(recordTypes) == 1 {
		pkCols := ctx.GetPrimaryKeyColumns(recordTypes[0])
		pkTypes := physicalTypesFromFlatRow(layoutType, pkCols, nil)
		if properties.TupleKeyUniquenessMatchesLogicalEquality(pkTypes, len(pkCols)) &&
			uniqueKeysCovered(pkCols, layoutType, projectedOrds) {
			return true
		}
	}

	// A SECONDARY index's `unique` flag is a separate proof with a separate
	// admission predicate and a plan-carried dependency, because it rests on
	// mutable STORE state rather than on a storage invariant. It lives in
	// secondaryUniqueEliminationProof, which the rule consults only after this
	// one declines.
	return false
}

// newPhysicalDistinctFor builds the physical distinct for a physical inner
// member, selecting the resume-clean STREAMING executor (distinctStreamCursor)
// when the member's ordering already makes the whole-row dedup key adjacent —
// equal rows contiguous — and the fresh-per-page hash-set otherwise. Streaming
// is sound ONLY when the ordering covers ALL output columns (the full DISTINCT
// dedup key), so a non-adjacent duplicate is never dropped and an adjacent one
// never wrongly kept; anything less conservatively keeps the hash-set (correct
// within a page). This is the ordering-aware fix for the cross-page re-admission
// of TODO.md C5 — the same adjacency predicate streaming aggregation uses for
// its grouping keys. Returns nil for a non-physical member.
//
// The distinct is its own cascades expression carrying ONE child edge (RFC-184
// W2, no physicalDistinctWrapper) — but WHICH edge is CONDITIONAL on the
// streaming mode, a constraint-preserving disentangle:
//
//   - STREAMING → FREEZE the concrete inner plan in a DETACHED single-member
//     final reference (MemoizeFinalExpression). The streaming executor is sound
//     only over the exact ordering this flag was computed for; a live edge that
//     floated to a cost-tied but differently-ordered sibling would run the
//     streaming dedup over unordered input and LEAK a duplicate. The frozen edge
//     makes planFromQuantifier resolve that exact member, never a group winner.
//   - PLAIN (hash) → memoize the member as a plan (MemoizeFinalExpression,
//     Java's memoizePlan: a final reference at the planned stage). A hash
//     distinct dedups over ANY inner, so the reference stays an ordinary
//     explorable group (not pinned): a push rule (push_distinct_below_filter /
//     _through_fetch) and the physical rewrites still explore the leg.
//
// A follow-up will REQUEST the dedup-key ordering (inserting an InMemorySort
// when no index provides it) so the unordered `SELECT DISTINCT col` — the
// common shape — also streams; that step must not disturb the DISTINCT +
// ORDER-BY-on-a-non-projected-column dedup-by-projected-only semantics, so it
// is deliberately separated from this ordering-detection step.
func newPhysicalDistinctFor(call *ImplementationRuleCall, member expressions.RelationalExpression) (expressions.RelationalExpression, error) {
	ph, ok := member.(physicalPlanExpression)
	if !ok {
		return nil, nil
	}
	concreteInner := ph.GetRecordQueryPlan()
	streaming := distinctStreamingEligible(member, concreteInner)
	if streaming {
		// Freeze the ordering-critical inner: a detached single-member final
		// reference over the concrete plan whose ordering this flag was measured
		// against, so it can never float to a differently-ordered sibling.
		innerQ := expressions.NewPhysicalQuantifier(call.MemoizeFinalExpression(concreteInner))
		return plans.NewRecordQueryDistinctPlanFromQuantifier(innerQ, true)
	}
	// Plain hash distinct: the member memoized as a plan (Java's memoizePlan, a
	// final reference at the planned stage), which push rules still explore.
	innerQ := expressions.NewPhysicalQuantifier(call.MemoizeFinalExpression(member))
	return plans.NewRecordQueryDistinctPlanFromQuantifier(innerQ, false)
}

// distinctStreamingEligible reports whether a distinct over innerPlan — whose
// physical realization is `member` — may use the resume-clean streaming
// executor: the member's ordering must make the whole-row dedup key adjacent
// (equal rows contiguous), the same adjacency predicate streaming aggregation
// uses for its grouping keys. This is the SOLE gate for
// RecordQueryDistinctPlan.streaming and MUST be re-evaluated at every site that
// (re)builds a distinct over a different inner — the push-through-filter/fetch
// rules included — so a rebuild never silently downgrades a streaming distinct
// to the memory-heavy hash-set, nor promotes an unordered inner to
// streaming. (A push preserves the inner ordering but changes WHICH inner the
// distinct sits over, so the decision genuinely has to be recomputed, not
// copied.)
//
// orderingSatisfiesGroupingKeys matches dedup columns to ordering keys by BARE
// field name (case-insensitive) — sound for a single-record-source inner where
// every column name is distinct. Across a JOIN two legs can share a leaf name,
// so a coincidental name+position alignment could false-positive. That is NOT a
// row-dropping hazard: the executor still dedups by the full packed row
// (distinctKey), so a wrongly-streamed non-adjacent input at worst LEAKS a
// duplicate — the same failure class as the hash-set it replaces, never a lost
// unique row. (Streaming a join-distinct also requires the join to emit rows
// ordered by the whole dedup key, itself rare.)
func distinctStreamingEligible(member expressions.RelationalExpression, innerPlan plans.RecordQueryPlan) bool {
	dedupCols := distinctKeyColumns(innerPlan)
	return len(dedupCols) > 0 && orderingSatisfiesGroupingKeys(properties.EstimateOrdering(member), dedupCols)
}

// distinctKeyColumns returns the inner plan's output columns as Values — the
// whole-row DISTINCT dedup key (distinctKey packs exactly these positional
// slots). A block's Map states them as its row's field Values: a BARE column
// yields a FieldValue in the same representation the inner ordering's keys
// use, so orderingSatisfiesGroupingKeys can prove adjacency, while a COMPUTED
// column (g/2, f(g)) won't match and the distinct stays on the hash-set. Any
// other inner (e.g. SELECT DISTINCT *) exposes its columns via a RecordType
// schema.
func distinctKeyColumns(inner plans.RecordQueryPlan) []values.Value {
	if m, ok := inner.(*plans.RecordQueryMapPlan); ok {
		if rc, isRC := m.GetResultValue().(*values.RecordConstructorValue); isRC && len(rc.Fields) > 0 {
			cols := make([]values.Value, len(rc.Fields))
			for i, f := range rc.Fields {
				cols[i] = f.Value
			}
			return cols
		}
	}
	if h := values.Census(); h != nil {
		h.ResultTypeRead("distinctKeyColumns", inner.GetResultType())
	}
	if rt, ok := inner.GetResultType().(*values.RecordType); ok && len(rt.Fields) > 0 {
		root, err := values.NewQuantifiedObjectValue(values.UniqueCorrelationIdentifier(), rt)
		if err != nil {
			return nil
		}
		cols := make([]values.Value, len(rt.Fields))
		for i := range rt.Fields {
			cols[i], err = values.ResolveFieldOrdinals(root, []int{i})
			if err != nil {
				return nil
			}
		}
		return cols
	}
	return nil
}

var _ ImplementationRule = (*ImplementDistinctFinalRule)(nil)

// findScanExpression is findRecordTypes' sibling: the same walk down through the
// transparent logical operators, returning the scan ITSELF so its flowed row
// type is available. Kept beside findRecordTypes rather than folded into it
// because the two answer different questions of the same node, and a caller
// wanting the layout must not have to re-derive it from a record-type name.
func findScanExpression(expr expressions.RelationalExpression) *expressions.FullUnorderedScanExpression {
	switch e := expr.(type) {
	case *expressions.FullUnorderedScanExpression:
		return e
	case *expressions.SelectExpression:
		if isProjectionBlock(e) {
			return findScanViaQuantifier(e.GetQuantifiers()[0])
		}
	case *expressions.LogicalFilterExpression:
		return findScanViaQuantifier(e.GetInner())
	case *expressions.LogicalSortExpression:
		return findScanViaQuantifier(e.GetInner())
	case *expressions.LogicalDistinctExpression:
		return findScanViaQuantifier(e.GetInner())
	case *expressions.LogicalUniqueExpression:
		return findScanViaQuantifier(e.GetInner())
	case *expressions.LogicalTypeFilterExpression:
		return findScanViaQuantifier(e.GetInner())
	}
	return nil
}

func findScanViaQuantifier(q expressions.Quantifier) *expressions.FullUnorderedScanExpression {
	ref := q.GetRangesOver()
	if ref == nil {
		return nil
	}
	return findScanExpression(ref.Get())
}

// distinctInputBlock is the query block producing a distinct's input rows: a
// projection block of ref, or of the input of a sort in ref, since an ORDER BY
// below the DISTINCT reorders the block's rows without changing them.
func distinctInputBlock(ref *expressions.Reference) expressions.RelationalExpression {
	for depth := 0; ref != nil && depth < 2; depth++ {
		var below *expressions.Reference
		for _, m := range ref.Members() {
			if isProjectionBlock(m) {
				return m
			}
			if sort, ok := m.(*expressions.LogicalSortExpression); ok && below == nil {
				below = sort.GetInner().GetRangesOver()
			}
		}
		ref = below
	}
	return nil
}

// isProjectionBlock reports whether e is a query block over one source: a
// select whose only quantifier is a plain ForEach. Its predicates are the
// block's WHERE and its result value is the block's projection.
func isProjectionBlock(e expressions.RelationalExpression) bool {
	sel, ok := e.(*expressions.SelectExpression)
	if !ok || len(sel.GetQuantifiers()) != 1 {
		return false
	}
	q := sel.GetQuantifiers()[0]
	return q.Kind() == expressions.QuantifierForEach && !q.IsNullOnEmpty() && !q.IsStrictSingle()
}
