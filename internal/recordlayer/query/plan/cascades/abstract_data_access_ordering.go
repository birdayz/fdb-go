// Portions derived from FoundationDB Record Layer (AbstractDataAccessRule.java,
// ValueIndexScanMatchCandidate.java, PartialMatch.java, RequestedOrdering.java),
// Copyright 2015-2020 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2021 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"fmt"
	"hash/fnv"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
)

// ---------------------------------------------------------------------------
// scanPlanExpression — wraps a RecordQueryPlan as a RelationalExpression
// ---------------------------------------------------------------------------

// scanPlanExpression is a thin wrapper that adapts a RecordQueryPlan to
// the RelationalExpression interface. Used by DataAccessForMatchPartition
// to yield scan plans as expressions into the memo.
//
// This mirrors the role of Java's physicalPlanExpression wrappers but is
// minimal — the full wrapper hierarchy (physicalIndexScanWrapper etc.)
// exists in physical_wrapper.go and handles the real planner flow. This
// type is used only by the abstract data access utilities when they need
// to return expressions.
type scanPlanExpression struct {
	plan plans.RecordQueryPlan
}

func (s *scanPlanExpression) GetResultValue() values.Value {
	if s == nil || s.plan == nil {
		return nil
	}
	return s.plan.GetResultValue()
}

func (s *scanPlanExpression) GetQuantifiers() []expressions.Quantifier {
	return nil
}

func (s *scanPlanExpression) CanCorrelate() bool  { return false }
func (s *scanPlanExpression) ChildrenAsSet() bool { return false }

// HashCodeWithoutChildren mixes a class discriminator with the wrapped plan's
// hash, matching every sibling adapter ("physcanwrap|", "physfilterwrap|",
// "physmultiintersectionwrap|"). Without the tag this adapter hashed
// identically to the bare plan and to any other adapter over the same node.
//
// That was sound but needlessly noisy: extra collisions are always safe here
// (equality decides, and this adapter's equality is the deep plans.Equals
// above), yet colliding BY CONSTRUCTION with unrelated expressions makes the
// bucket longer for no reason and invites the next reader to conclude the
// coarse hash is load-bearing.
//
// Node-local on purpose. Equality compares children deeply; the hash does not.
// Equal objects still hash equal — the only direction that matters — and a
// finer hash would repartition every memo bucket for no gain.
func (s *scanPlanExpression) HashCodeWithoutChildren() uint64 {
	h := fnv.New64a()
	h.Write([]byte("scanplanexpr|"))
	if s.plan != nil {
		writeHash64(h, s.plan.HashCodeWithoutChildren())
	}
	return h.Sum64()
}

// TieBreakHashCodeWithoutChildren preserves the adapter's historical
// scanplanexpr framing while delegating its wrapped node to the schema-neutral
// tie-break hash. A recursive-DFS leg can wrap a top-level physical Projection;
// forwarding HashCodeWithoutChildren there would leak that projection's
// schema-aware memo identity back into REWRITING/extraction ranking.
func (s *scanPlanExpression) TieBreakHashCodeWithoutChildren() uint64 {
	h := fnv.New64a()
	h.Write([]byte("scanplanexpr|"))
	if s.plan != nil {
		writeHash64(h, tieBreakNodeHash(s.plan))
	}
	return h.Sum64()
}

// The adapter has no quantifiers, so its own correlations include the wrapped tree.
func (s *scanPlanExpression) GetCorrelatedToWithoutChildren() map[values.CorrelationIdentifier]struct{} {
	return expressions.GetCorrelatedToOfExpression(s.plan)
}

// EqualsWithoutChildren compares the wrapped plans DEEPLY (plans.Equals), not
// node-locally.
//
// Excluding children is the correct Cascades identity only when the children
// are modelled as quantifiers, because the child GROUPS then carry that part
// of the identity. This adapter reports NO quantifiers (GetQuantifiers above)
// while wrapping a plan that has children, so a node-local compare leaves
// nothing anywhere to tell two of them apart: TypeFilter([EMP], Scan(EMP, X))
// and TypeFilter([EMP], Scan(EMP, Y)) differ only below the modelled surface,
// compare EQUAL, and MemoizeExpression interns them into ONE group. The group
// keeps whichever arrived first while the plan carries the other — so the memo
// prices a key range that is not the one being scanned, and EXPLAIN cannot
// show it because it never prints the comparison operand.
//
// The bare RecordQueryScanPlan expression, with the same no-quantifier shape,
// already uses plans.Equals for precisely this reason; this was the outlier.
//
// Equality-only, deliberately: HashCodeWithoutChildren stays node-local.
// Finer equality against a coarser hash is sound — equal objects still hash
// equal, and the extra collisions simply fall through to this comparison —
// whereas a finer hash would repartition every memo bucket for no gain.
func (s *scanPlanExpression) EqualsWithoutChildren(other expressions.RelationalExpression, _ *expressions.AliasMap) bool {
	o, ok := other.(*scanPlanExpression)
	if !ok {
		return false
	}
	return plans.Equals(s.plan, o.plan)
}

func (s *scanPlanExpression) WithQuantifiers(quantifiers []expressions.Quantifier) (expressions.RelationalExpression, error) {
	if len(quantifiers) != 0 {
		return nil, fmt.Errorf("%w: scanPlanExpression requires 0, got %d", expressions.ErrQuantifierArity, len(quantifiers))
	}
	return s, nil
}

// GetRecordQueryPlan returns the underlying plan.
func (s *scanPlanExpression) GetRecordQueryPlan() plans.RecordQueryPlan {
	return s.plan
}

// pkScanFromDataAccessPlan unwraps the plan shapes scanPlanExpression
// carries down to the ACCESS PLAN, looking through the TypeFilter the primary
// candidate adds when available and queried record types differ (a type filter
// preserves its inner's order).
//
// It used to narrow to a *RecordQueryScanPlan and return nil for anything else,
// which made this adapter report every INDEX access as unordered. That is the
// same gap the primary-scan arm was written to close, one plan type over: a
// data-access-memoized `IndexScan(IDX, [=, =])` read as orderless, so a sort it
// satisfies could not be elided and — worse — the ordered REVERSE alternative
// beside it could not be told apart from the forward one at the sort boundary,
// since both answered "no ordering". `ORDER BY <equality-bound float> DESC` over
// a correlated range set lost its reverse composite probe to an InMemorySort
// that way.
//
// Nothing here re-derives an ordering: the wrapped plan owns that, and the two
// hints below simply ask it. A second hand-coded copy of a derivation is
// precisely the shape that let the plain and rich forms in plans/ordering.go
// disagree once already.
func orderingSourceOfDataAccessPlan(plan plans.RecordQueryPlan) plans.RecordQueryPlan {
	if tf, ok := plan.(*plans.RecordQueryTypeFilterPlan); ok {
		return tf.GetInner()
	}
	return plan
}

// HintOrdering: a data-access scan produces rows in its access path's order,
// exactly like the bare plan expression would. Without this the SARGed scan the
// data-access path memoizes (as this plan-backed leaf) reads as unordered and
// ImplementSortRule cannot elide a sort it satisfies.
func (s *scanPlanExpression) HintOrdering() properties.Ordering {
	if hinter, ok := orderingSourceOfDataAccessPlan(s.plan).(properties.OrderingHinter); ok {
		return hinter.HintOrdering()
	}
	return properties.Ordering{}
}

// HintCost delegates the wrapped data-access plan's REAL cost (via
// concretePlanCost) instead of letting the adapter fall through to the
// pessimistic default arm, which costs a fully-equality-bound (point-lookup)
// scan at the full-table-scan cardinality (LeafScanCardinality = 1e6). That
// latent mis-cost made an `id IN (...)` inner leg plan as a full scan +
// residual filter when the correct plan is a point lookup per IN value. The
// recursive-CTE operator choice this cost also feeds is held STRUCTURALLY
// (compareRecursiveCTE, now consulted at extraction too), so correcting the
// point-lookup cost cannot regress DFS→LevelUnion.
func (s *scanPlanExpression) HintCost(child []properties.Cost, stats properties.StatisticsProvider) properties.Cost {
	return concretePlanCost(s.plan, stats, nil)
}

// HintRichOrdering delegates to the unwrapped access plan's own derivation
// (plans/ordering.go) rather than re-deriving a FIXED-equality prefix here. A
// second hand-coded copy of that derivation is exactly the shape that let
// plans/ordering.go's plain and rich forms disagree on a resumed-equality-after-
// gap comparison array; delegating means there is nothing here to drift out of
// sync with the helper the plan itself uses.
//
// The rich form is where the delegation matters most: it is the only one that
// carries the FIXED bindings, and those are what tell an equality-bound index
// probe apart from an unbounded scan of the same index.
func (s *scanPlanExpression) HintRichOrdering() *properties.RichOrdering {
	if hinter, ok := orderingSourceOfDataAccessPlan(s.plan).(properties.RichOrderingHinter); ok {
		return hinter.HintRichOrdering()
	}
	return properties.EmptyOrdering()
}

// compile-time check
var _ expressions.RelationalExpression = (*scanPlanExpression)(nil)

// ---------------------------------------------------------------------------
// Ordering satisfaction
// ---------------------------------------------------------------------------

// boundPredicateCount returns the number of bound sargable aliases
// for a PartialMatch. For PartialMatchImpl, uses GetBoundSargableAliases;
// for test stubs, falls back to matched ordering parts count.
func boundPredicateCount(pm PartialMatch) int {
	if pmi, ok := pm.(*PartialMatchImpl); ok {
		return len(pmi.GetBoundSargableAliases())
	}
	return len(pm.GetMatchInfo().GetMatchedOrderingParts())
}

// hasRestrictedScan reports whether the PartialMatch produces a scan
// plan with a non-empty bound parameter prefix (i.e., the scan
// actually restricts the key range). Full index scans (empty prefix)
// provide no selectivity advantage and should not be accepted as
// unordered alternatives.
func hasRestrictedScan(pm PartialMatch) bool {
	// Interface-based (not *PartialMatchImpl) so it also works for test
	// doubles. The bound parameter prefix map = the regular match info's
	// parameter binding map, fed through the candidate's prefix computer.
	rmi := pm.GetRegularMatchInfo()
	if rmi == nil {
		return false
	}
	bindings := rmi.GetParameterBindingMap()
	prefix := pm.GetMatchCandidate().ComputeBoundParameterPrefixMap(bindings)
	return len(prefix) > 0
}

// matchBoundPrefixIsCorrelated reports whether the PartialMatch's bound
// parameter prefix is restricted by a value that references an outer
// quantifier — i.e., the scan it produces is a CORRELATED access (a join
// predicate such as customer_id = c.id), not a local constant-bound
// predicate (status <> 'cancelled').
//
// Primary-key index intersections combine multiple independently-evaluable
// index scans by their shared primary key. A correlated leg is NOT
// independently evaluable: it depends on the FlatMap/NLJ outer binding, and
// Java never folds a correlated join predicate into an index intersection —
// it resolves the correlation via the FlatMap/NLJ and applies any remaining
// local predicate as a residual filter. Folding a correlated leg into a PK
// intersection yields a plan whose per-leg correlated binding the
// intersection cursor cannot evaluate, returning 0 rows (RFC-069). Such
// matches must therefore be excluded from intersection candidacy.
func matchBoundPrefixIsCorrelated(pm PartialMatch) bool {
	pmi, ok := pm.(*PartialMatchImpl)
	if !ok {
		return false
	}
	for _, cr := range pmi.GetBoundParameterPrefixMap() {
		if cr == nil || cr.IsEmpty() {
			continue
		}
		if cr.IsEquality() {
			if comparisonRowCorrelated(cr.GetEqualityComparison()) {
				return true
			}
		}
		if cr.IsInequality() {
			for _, ineq := range cr.GetInequalityComparisons() {
				if comparisonRowCorrelated(ineq) {
					return true
				}
			}
		}
	}
	return false
}

// Row-dependent bounds disqualify independently evaluated intersection legs.
func comparisonRowCorrelated(c *predicates.Comparison) bool {
	return c != nil && len(c.GetCorrelatedTo()) > 0
}

// SatisfiesRequestedOrdering checks if a PartialMatch's matched
// ordering parts satisfy a RequestedOrdering. Returns the scan
// direction needed, or nil if the ordering is not satisfied.
//
// Ports Java's AbstractDataAccessRule.satisfiesRequestedOrdering.
func SatisfiesRequestedOrdering(pm PartialMatch, ro *properties.RequestedOrdering) *ScanDirection {
	if ro.IsPreserve() {
		both := ScanDirectionBoth
		return &both
	}

	resolved := ScanDirectionBoth
	mi := pm.GetMatchInfo()
	orderingParts := mi.GetMatchedOrderingParts()
	candidate := pm.GetMatchCandidate()

	var equalityBound []values.Value
	for _, op := range orderingParts {
		shape := candidatePhysicalEqualityShape(
			candidate,
			op.GetParameterId(),
			op.GetComparisonRange(),
		)
		if shape.EqualityPrefixLength == 1 && shape.PhysicallyFixed {
			equalityBound = append(equalityBound, op.GetValue())
		}
	}

	opIdx := 0
	for _, reqPart := range ro.GetParts() {
		reqValue := reqPart.Value

		if orderingValueListContains(equalityBound, reqValue) {
			continue
		}

		found := false
		for opIdx < len(orderingParts) {
			op := orderingParts[opIdx]
			opIdx++
			shape := candidatePhysicalEqualityShape(
				candidate,
				op.GetParameterId(),
				op.GetComparisonRange(),
			)
			if shape.EqualityPrefixLength == 1 && shape.PhysicallyFixed {
				continue
			}

			if orderingValuesEqualIn(reqValue, op.GetValue()) {
				reqSort := reqPart.SortOrder
				if reqSort != properties.RequestedSortOrderAny {
					matchedSort := op.GetMatchedSortOrder()
					// Java AbstractDataAccessRule.satisfiesRequestedOrdering
					// (:820): the matched and requested NULL placement must
					// agree before the direction pick — a counterflow request
					// is not satisfied by a natural matched order (and vice
					// versa). Dropping this gate would let a data-access match
					// wrongly report "satisfied" for a counterflow request.
					if matchedSort.IsCounterflowNulls() != reqSort.IsCounterflowNulls() {
						return nil
					}
					reqDesc := reqSort.IsAnyDescending()
					if matchedSort.IsAnyDescending() == reqDesc {
						if resolved == ScanDirectionBoth {
							resolved = ScanDirectionForward
						} else if resolved != ScanDirectionForward {
							return nil
						}
					} else {
						if resolved == ScanDirectionBoth {
							resolved = ScanDirectionReverse
						} else if resolved != ScanDirectionReverse {
							return nil
						}
					}
				}
				found = true
				break
			}
			return nil
		}
		if !found {
			return nil
		}
	}

	return &resolved
}

// orderingValuesEqualIn decides whether a requested ordering key and a match
// candidate's ordering key are the SAME COLUMN. The two are built by different
// producers — an SQL sort request against a row layout, a candidate against its
// index metadata — and never arrive as one node.
//
// Dispatch is by VALUE TYPE: a pair of plain FieldValues is decided by column
// IDENTITY and nothing else — identity-or-decline, no fallthrough. The
// alternative, dispatching on whether both sides HAPPEN TO STATE an identity
// and letting the rest fall through to the structural arm, is INTRANSITIVE
// inside the FieldValue class: a baked path [0] whose layout is UNKNOWN
// compares EQUAL to [0]-in-D1 and to [0]-in-D2 through the structural arm,
// while identity keeps D1 and D2 apart
// (TestOrderingComparatorsAreTransitiveAcrossTheUnknownDomain pins the
// closure on that triple). A comparator that is not an equivalence relation
// makes orderingValueListContains answer differently depending on the order
// the list was built in — insertion-order-dependent ordering sets, a
// nondeterministic plan.
//
// Declining costs nothing in production: over the corpus neither comparator
// ever sees a FieldValue pair with a non-stating operand, kept honest by the
// census in querycensus/ordering_comparison_census.go. A key that states no identity is
// UNADDRESSABLE, and the fix for one belongs at the producer that minted it
// without the layout its ordinal indexes — never in a fallthrough here.
//
// The structural arm remains for values that are not column reads at all — the
// *RecordTypeValue discriminators, arithmetic and function keys, the
// CardinalityValue wrapper — followed by the quantifier-root bridge. That
// bridge is kept rather than deleted because it stays REACHABLE: its
// FieldValue-pair half cannot fire any more (the arm above returns first), but
// a CardinalityValue-wrapped pair still crosses it. The census counts how often
// it is the only arm that decides such a pair, and on today's corpus that count
// is zero — unexercised, not unreachable, which is why it stays.
func orderingValuesEqualIn(left, right values.Value) bool {
	if h := values.OrderingCensus(); h != nil {
		h.OrderingComparison(
			values.OrderingSiteRequestedVsCandidate, left, right,
			values.CanBridgeOrderingValueRoots,
		)
	}
	if values.OrderingFieldPair(left, right) {
		return values.SameOrderingColumn(left, right)
	}
	if values.ValuesStructurallyEqual(left, right) {
		return true
	}
	return values.CanBridgeOrderingValueRoots(left, right)
}

func orderingValueListContains(haystack []values.Value, needle values.Value) bool {
	for _, value := range haystack {
		if orderingValuesEqualIn(value, needle) {
			return true
		}
	}
	return false
}

// SatisfiesAnyRequestedOrderings filters requestedOrderings to those
// satisfied by the partial match. Returns the satisfied orderings and
// the scan direction, or nil if none are satisfied.
//
// Ports Java's AbstractDataAccessRule.satisfiesAnyRequestedOrderings.
func SatisfiesAnyRequestedOrderings(
	pm PartialMatch,
	requestedOrderings []*properties.RequestedOrdering,
) ([]*properties.RequestedOrdering, *ScanDirection) {
	seenForward := false
	seenReverse := false
	seenBoth := false
	var satisfying []*properties.RequestedOrdering

	for _, ro := range requestedOrderings {
		dir := SatisfiesRequestedOrdering(pm, ro)
		if dir != nil {
			satisfying = append(satisfying, ro)
			switch *dir {
			case ScanDirectionForward:
				seenForward = true
			case ScanDirectionReverse:
				seenReverse = true
			case ScanDirectionBoth:
				// PreserveOrdering is direction-neutral. It says either scan
				// direction is acceptable; it must not erase a directional request
				// satisfied by the same access. Treating BOTH as both votes turns
				// {preserve, DESC} into BOTH, and PrepareMatches consequently emits
				// a forward scan — losing the reverse intersection / ordered access
				// path that satisfied DESC in the first place.
				seenBoth = true
			}
		}
	}

	if !seenForward && !seenReverse && !seenBoth {
		return nil, nil
	}

	var resolved ScanDirection
	if seenForward && seenReverse {
		resolved = ScanDirectionBoth
	} else if seenForward {
		resolved = ScanDirectionForward
	} else if seenReverse {
		resolved = ScanDirectionReverse
	} else {
		resolved = ScanDirectionBoth
	}
	return satisfying, &resolved
}
