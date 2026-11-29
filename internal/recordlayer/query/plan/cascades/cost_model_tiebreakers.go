// Portions derived from FoundationDB Record Layer (PlanningCostModel.java,
// CardinalitiesProperty.java, UnmatchedFieldsCountProperty.java,
// ExpressionDepthProperty.java, and others),
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
)

// compareRecursiveCTE ranks both sides by recursiveCTERank, so — like
// compareInPlan/inPlanPenaltyRank and comparePrimaryScanVsIndexScan/
// primaryVsIndexRankOf — it is antisymmetric by construction and a total
// preorder on a small integer rank: comparing two per-plan ranks with intCompare
// can never produce an intransitive tie (CQ-23). The prior form derived its
// verdict from the PAIR (aDFS&&bLevel / aLevel&&bDFS), which let DFS tie
// Unclassified, Level tie Unclassified, and DFS still strictly beat Level — an
// indifference-transitivity violation (a~b, b~c, but not a~c).
func compareRecursiveCTE(a, b expressions.RelationalExpression) int {
	return intCompare(recursiveCTERank(a), recursiveCTERank(b))
}

// recursiveCTERank is compareRecursiveCTE's intrinsic per-plan rank: 0 for a
// DFS recursive join, 1 for anything recursiveCTEKind cannot classify
// (including every ordinary non-recursive-CTE plan — overwhelmingly the common
// case), 2 for a level-union recursive join. DFS is verified strictly cheaper
// than Level (recursiveCTEKind's doc comment / RecursiveLevelUnionPlan.HintCost
// double-charges the level union), so it sits below the unclassified default;
// Level is the one known-worse shape, so it sits above. An unclassified plan
// has no informed preference either way, which the middle rank encodes as
// "loses to a known-good DFS, beats a known-bad Level" rather than tying with
// both simultaneously.
func recursiveCTERank(e expressions.RelationalExpression) int {
	isDFS, isLevel := recursiveCTEKind(e)
	switch {
	case isDFS:
		return 0
	case isLevel:
		return 2
	default:
		return 1
	}
}

// recursiveCTEKind classifies an expression by its CONCRETE recursive-CTE plan
// type (via GetRecordQueryPlan), NOT the Cascades wrapper Go type. The physical
// wrappers are an implementation detail slated for deletion (RFC-184 W2); keying
// off the embedded plan keeps this DFS-over-LevelUnion tie-breaker alive once the
// wrappers are gone (a wrapper type-assert would return 0 → the decision would
// drop to a hash tie-break and RFC-130 would regress to the double-charging level
// union). Belt-and-suspenders: the cost term
// (plans.RecordQueryRecursiveLevelUnionPlan.HintCost) already makes the DFS join
// strictly cheaper, so the scalar-cost fallback also prefers DFS — but a
// structural preference that survives identity changes is cheap insurance.
func recursiveCTEKind(e expressions.RelationalExpression) (isDFS, isLevel bool) {
	ph, ok := e.(physicalPlanExpression)
	if !ok {
		return false, false
	}
	// The two recursive-CTE alternatives materialize as Project(RecursiveDfsJoin)
	// vs Project(RecursiveLevelUnion) — the recursive operator is NESTED under a
	// transparent projection (and possibly a chain of single-child pass-throughs),
	// not the root plan. Descend through single-child nodes to the TOP recursive
	// operator so the DFS-over-LevelUnion structural precedence actually fires;
	// checking only the root plan (a Project) always returned (false,false), which
	// left the decision to the cardinality-proportional cost margin — the margin
	// that collapses once point-lookup recursion legs are costed correctly.
	for p := ph.GetRecordQueryPlan(); p != nil; {
		switch p.(type) {
		case *plans.RecordQueryRecursiveDfsJoinPlan:
			return true, false
		case *plans.RecordQueryRecursiveLevelUnionPlan:
			return false, true
		}
		ch := p.GetChildren()
		if len(ch) != 1 {
			return false, false
		}
		p = ch[0]
	}
	return false, false
}

// compareInPlan ranks both sides by inPlanPenaltyRank, so it is antisymmetric
// by construction and is a total preorder on a rank in {0,1} — a legal rung of
// the lexicographic chain.
//
// DELIBERATE DIVERGENCE from Java (PlanningCostModel.compareInOperator /
// flipFlop), which evaluates the rung for the LEFT argument only and returns a
// PRESENT 0 for a SARGed IN-plan that flipFlop hands back without asking the
// reverse question. A present tie must not short-circuit the reverse question:
// the two orientations then disagree, `less` is false both ways, and the winner
// falls to a plan-hash coin flip — or, in a fold that compares without a
// tie-break, to member insertion order — discarding every later rung including
// the full cost model. Nothing here touches the wire; this is read-side plan
// choice only. Full derivation, Java file:line evidence and the pair table are
// in DIVERGENCES.md ("Criterion 6 — IN-plan SARG penalty").
func compareInPlan(a, b expressions.RelationalExpression, _, _ expressionCounts) int {
	return intCompare(inPlanPenaltyRank(a), inPlanPenaltyRank(b))
}

// inPlanPenaltyRank is criterion #6's rank: 1 for a plan holding an IN-plan
// whose bindings never became search arguments, 0 for everything else — a
// plan without IN-plans and one whose IN-plans all SARGed are equally
// unpenalised, and both fall through to the remaining rungs, which is what
// Java's Javadoc means by a SARGed in-plan causing "the remainder of the
// tie-breaking code to be used".
//
// Java reads the ROOT only (PlanningCostModel.isInPlan on the compared
// expression), and that is enough there because the exploded Select is
// yielded into the SAME reference as the un-exploded one, so an InJoin meets
// its filter-only sibling at that reference's root. Go's per-ordering winner
// partitions let both survive that reference — the InJoin advertises the
// IN-binding order the filter cannot — so the two meet again one level up, as
// `Project(InJoin(...))` against `Project(Filter(...))`, where a root-only
// read sees two Projects and the "more IN-joins wins" rung below then picks
// the InJoin: `v IN (1, 2)` over an unindexed v scanned the table once per
// IN element. The property Java's rung states is tree-wide — "avoid plans
// generated out of an IN-transformation that wasn't able to translate the
// rewritten equality into a SARG" — so the walk is: every IN-plan node in the
// tree, each judged against the search arguments beneath IT.
func inPlanPenaltyRank(e expressions.RelationalExpression) int {
	if ph, ok := e.(physicalPlanExpression); ok {
		if plan := ph.GetRecordQueryPlan(); plan != nil {
			return inPlanPenaltyRankOfPlan(plan)
		}
	}
	penalty, _ := compareInOperator(e)
	return penalty
}

func inPlanPenaltyRankOfPlan(p plans.RecordQueryPlan) int {
	if p == nil {
		return 0
	}
	if penalty, isInPlan := compareInOperator(p); isInPlan && penalty != 0 {
		return penalty
	}
	for _, child := range p.GetChildren() {
		if inPlanPenaltyRankOfPlan(child) != 0 {
			return 1
		}
	}
	// The two wrappers whose GetChildren is nil because they hold their
	// input as a FIELD — RecordQueryCoveringIndexPlan and
	// RecordQueryAggregateIndexPlan — both wrap an index scan leaf, so no
	// IN-plan can exist beneath them for this walk to miss. A fetch is not
	// one of them: it returns its inner as a child and is walked.
	return 0
}

// compareVectorIndexEnginePreference is Java's PlanningCostModel method of the
// same name: it abstains unless an engine is preferred and each plan makes
// exactly one vector index access, on different engines; the one on the
// preferred engine wins.
func compareVectorIndexEnginePreference(a, b expressions.RelationalExpression, preferred string) int {
	if preferred == "" {
		return 0
	}
	ea, eb := singleVectorIndexEngine(a), singleVectorIndexEngine(b)
	if ea == "" || eb == "" || ea == eb {
		return 0
	}
	switch preferred {
	case ea:
		return -1
	case eb:
		return 1
	}
	return 0
}

// singleVectorIndexEngine is the engine of the one vector index scan in e's
// plan tree, or "" when there is none or more than one.
func singleVectorIndexEngine(e expressions.RelationalExpression) string {
	ph, ok := e.(physicalPlanExpression)
	if !ok {
		return ""
	}
	engine, n := "", 0
	var walk func(p plans.RecordQueryPlan)
	walk = func(p plans.RecordQueryPlan) {
		if p == nil || n > 1 {
			return
		}
		if v, ok := p.(*plans.RecordQueryVectorIndexPlan); ok && v.GetIndexEngine() != "" {
			engine, n = v.GetIndexEngine(), n+1
		}
		for _, c := range p.GetChildren() {
			walk(c)
		}
	}
	walk(ph.GetRecordQueryPlan())
	if n != 1 {
		return ""
	}
	return engine
}

// compareInOperator returns (penalty, applicable). applicable=false means the
// expression is not an IN-plan. Matches Java's OptionalInt return:
// empty → (0, false), present(0) → (0, true), present(1) → (1, true).
func compareInOperator(expr expressions.RelationalExpression) (int, bool) {
	var bindingAliases []values.CorrelationIdentifier
	switch w := expr.(type) {
	// The InJoin is its own physical expression now (RFC-184 W2).
	case *plans.RecordQueryInJoinPlan:
		bindingAliases = []values.CorrelationIdentifier{w.GetBindingAlias()}
	// The InUnion is its own physical expression now (RFC-184 W2).
	case *plans.RecordQueryInUnionPlan:
		bindingAliases = w.GetBindingAliases()
	default:
		return 0, false
	}
	if len(bindingAliases) == 0 {
		return 0, false
	}

	sargedAliases := collectSargedAliases(expr)

	for _, alias := range bindingAliases {
		if _, found := sargedAliases[alias]; found {
			return 0, true
		}
	}
	return 1, true
}

// collectSargedAliases returns the CorrelationIdentifiers that criterion #6
// counts as search arguments under e: the correlations of the SARGing
// comparisons the plan tree contributes, in Java's two-stage order — collect
// the Comparisons first (collectSargedComparisons, mirroring
// ComparisonsProperty), then derive aliases from the equality ones
// (PlanningCostModel.compareInOperator's ValueComparison/EQUALS filter).
func collectSargedAliases(e expressions.RelationalExpression) map[values.CorrelationIdentifier]struct{} {
	return equalityComparisonAliases(collectSargedComparisons(e))
}

// collectSargedComparisons walks the physical plan tree and collects the
// Comparisons bounding its scans. It is Go's only port of
// ComparisonsProperty.ComparisonsVisitor, and it reproduces three of that
// visitor's behaviours:
//
//   - evaluateAtExpression unions the child results with the node's OWN
//     comparisons, which it reads off any RecordQueryPlanWithComparisons — every
//     plan carrying scan comparisons, an index scan and a PRIMARY scan alike.
//     ScanComparisonProvider is that interface here, so a binding that became a
//     search argument on a primary-key range scan counts exactly as one on an
//     index scan does.
//   - visitRecordQueryIntersectionPlan replaces that union with a retainAll
//     fold over the legs, so only comparisons carried by ALL legs survive, and
//     the intersection node contributes none of its own. Dispatched off the
//     IntersectionExpression marker, as Java dispatches off the visit override.
//   - visitRecordQueryTextIndexPlan contributes its grouping and text
//     comparisons through textScanComparisons.
//
// The visitor's remaining behaviours are deliberately NOT reproduced, and the
// list is open rather than closed — it is what the Java class holds today:
//
//   - Unwrapping RecordQueryCoveringIndexPlan has no Go analogue at all:
//     covering is a flag on the index plan, not a wrapper around it.
//   - visitRecordQueryScoreForRankPlan REPLACES the child result with the
//     ranks' comparisons. Go's score-for-rank plan is a pass-through union
//     here; it is unreachable rather than agreed, as no query constructs it.
//   - evaluateAtRef unions ALL members of a Reference; this descends
//     firstPhysicalChild only. That narrowing is the cost model's convention
//     for walking a concrete candidate (see concretePlanCounts) and predates
//     this property.
//
// The fold is over COMPARISON OBJECTS, not over the correlation aliases derived
// from them, and that granularity is load-bearing rather than incidental. The
// two differ exactly when an intersection's legs bind the same alias through
// DIFFERENT comparands — a record-typed IN splits `(a, b) IN ((1, 2), ...)`
// into `a = $x.0` and `b = $x.1`, so a leg on `a` and a leg on `b` share the
// alias $x while sharing no comparison. Comparison granularity is the one
// criterion #6 means: it asks whether "the rewritten equality" — one
// comparison, not one alias — became an index search argument, and under an
// intersection that equality only bounds the scan if every leg carries it.
// Alias granularity would answer yes for the record-typed IN above even though
// neither leg is bounded by the equality the other leg matched.
func collectSargedComparisons(e expressions.RelationalExpression) []*predicates.Comparison {
	if e == nil {
		return nil
	}
	if _, isIntersection := e.(properties.IntersectionExpression); isIntersection {
		return intersectChildComparisons(e)
	}
	var out []*predicates.Comparison
	for _, q := range e.GetQuantifiers() {
		ref := q.GetRangesOver()
		if ref == nil {
			continue
		}
		if child := firstPhysicalChild(ref); child != nil {
			for _, c := range collectSargedComparisons(child) {
				out = addComparisonToSet(out, c)
			}
		}
	}
	if p, ok := e.(properties.ScanComparisonProvider); ok {
		for _, c := range comparisonsFromRanges(p.GetScanComparisons()) {
			out = addComparisonToSet(out, c)
		}
	}
	if p, ok := e.(*plans.RecordQueryTextIndexPlan); ok {
		for _, c := range textScanComparisons(p.GetTextScan()) {
			out = addComparisonToSet(out, c)
		}
	}
	return out
}

// textScanComparisons is ComparisonsVisitor.visitRecordQueryTextIndexPlan
// (ComparisonsProperty.java:154-164): the grouping comparisons and the text
// comparison, not the suffix.
func textScanComparisons(scan plans.TextScan) []*predicates.Comparison {
	var out []*predicates.Comparison
	for _, g := range scan.Grouping {
		out = append(out, &predicates.Comparison{Type: predicates.ComparisonEquals, Operand: g})
	}
	if scan.Predicate != nil {
		out = append(out, scan.Predicate)
	}
	return out
}

func intersectChildComparisons(e expressions.RelationalExpression) []*predicates.Comparison {
	var childSets [][]*predicates.Comparison
	for _, q := range e.GetQuantifiers() {
		ref := q.GetRangesOver()
		if ref == nil {
			continue
		}
		if child := firstPhysicalChild(ref); child != nil {
			childSets = append(childSets, collectSargedComparisons(child))
		}
	}
	if len(childSets) == 0 {
		return nil
	}
	result := childSets[0]
	for _, other := range childSets[1:] {
		var kept []*predicates.Comparison
		for _, c := range result {
			if containsComparison(other, c) {
				kept = append(kept, c)
			}
		}
		result = kept
	}
	return result
}

// comparisonsFromRanges is Java's RecordQueryPlanWithComparisons.getComparisons:
// every Comparison the ranges carry, equalities and inequalities alike. The
// EQUALS filter belongs at extraction, not here — filtering elementwise before
// or after the intersection gives the same set, and collecting everything keeps
// this the plan's comparison property rather than a criterion-#6 special case.
func comparisonsFromRanges(ranges []*predicates.ComparisonRange) []*predicates.Comparison {
	var out []*predicates.Comparison
	for _, cr := range ranges {
		for _, c := range cr.GetComparisons() {
			if c == nil {
				continue
			}
			out = addComparisonToSet(out, c)
		}
	}
	return out
}

// equalityComparisonAliases is compareInOperator's extraction step: keep the
// equality comparisons, flat-map their correlations.
func equalityComparisonAliases(comps []*predicates.Comparison) map[values.CorrelationIdentifier]struct{} {
	out := map[values.CorrelationIdentifier]struct{}{}
	for _, c := range comps {
		if c == nil || c.Type != predicates.ComparisonEquals {
			continue
		}
		for alias := range c.GetCorrelatedTo() {
			out[alias] = struct{}{}
		}
	}
	return out
}

// addComparisonToSet appends c unless the slice already holds a comparison
// equal to it, giving the slice the membership semantics of Java's
// ImmutableSet<Comparison> — Comparison equality there is semantic
// (Comparisons.ValueComparison.equals is semanticEquals under the empty alias
// map), which is what comparisonsEqual implements.
func addComparisonToSet(set []*predicates.Comparison, c *predicates.Comparison) []*predicates.Comparison {
	if containsComparison(set, c) {
		return set
	}
	return append(set, c)
}

func containsComparison(set []*predicates.Comparison, c *predicates.Comparison) bool {
	for _, e := range set {
		if comparisonsEqual(e, c) {
			return true
		}
	}
	return false
}

// comparePrimaryScanVsIndexScan ranks both sides on primaryVsIndexRank, so it
// is antisymmetric AND transitive by construction — a legal rung of the
// lexicographic chain.
//
// DELIBERATE DIVERGENCE from Java (PlanningCostModel.comparePrimaryScanToIndexScan
// via flipFlop), whose applicability guard fires only for (lone primary scan)
// versus (singular index-scan-with-fetch). A pair-restricted criterion is not a
// total preorder, and the chain composes transitively only if every rung is one.
// Java's verdicts cannot merely be extended to the abstained pairs, either:
// restricted to the pairs it DOES adjudicate they already contain a cycle,
// because the type-filter sub-case decides on the SUBSET relation between the
// two sides' search-argument sets, and a subset relation is a partial order
// that no total preorder can reproduce. Go therefore ranks the sets by SIZE,
// which agrees with the subset test on every comparable pair and differs only
// on incomparable ones — exactly the configuration that made Java cyclic.
// Nothing here touches the wire; this is read-side plan choice only. Full
// derivation, Java file:line evidence and the four-plan cycle are in
// DIVERGENCES.md ("Criterion 7 — primary scan versus index scan with fetch").
func comparePrimaryScanVsIndexScan(a, b expressions.RelationalExpression, opsA, opsB expressionCounts, pref IndexScanPreference) int {
	return comparePrimaryVsIndexRank(
		primaryVsIndexRankOf(a, opsA, pref),
		primaryVsIndexRankOf(b, opsB, pref),
	)
}

// primaryVsIndexRank is criterion #7's per-plan rank. Lower is better.
//
// tier is the only component that is meaningful across the whole rank domain;
// sargs and shape are zero outside the CONTESTED tier so every other tier is a
// flat equivalence class that falls through to the rungs below, exactly as the
// pair-restricted form's abstention did.
type primaryVsIndexRank struct {
	tier int
	// sargs is the number of DISTINCT search-argument comparisons the plan's
	// data access carries. Compared DESCENDING: more search arguments wins.
	sargs int
	// shape is 0 for the primary scan and 1 for the index scan. It breaks a
	// contested-tier search-argument TIE in the primary scan's favour, which is
	// what Java does when the index buys no comparison the primary lacks.
	shape int
}

const (
	// The plan has no stake in the primary-versus-index trade-off, or it is the
	// configured preference's favoured shape unencumbered.
	primaryVsIndexTierUnencumbered = iota
	// The trade-off itself: a primary scan paying a type-filter discard against
	// an index scan paying a fetch. Resolved by search-argument count.
	primaryVsIndexTierContested
	// An index scan that pays a fetch AND a type filter — it bought neither of
	// the two things this criterion trades off.
	primaryVsIndexTierEncumberedIndex
	// A plan carrying an in-memory sort. Go's ImplementInMemorySortRule is a
	// read-side extension whose plans Java's ordinal rungs never see, and an
	// InMemorySort(Scan) is not a bare primary scan — it pays O(n log n) on top.
	// Ranking every sort-bearing plan last hands the decision to the sort-count
	// rung immediately below, which is the same verdict that rung would reach on
	// its own; the pair-restricted form applied this guard to the primary side
	// only, so an InMemorySort(IndexScan) could still win here and pre-empt it.
	primaryVsIndexTierSorted
)

func comparePrimaryVsIndexRank(a, b primaryVsIndexRank) int {
	if a.tier != b.tier {
		return intCompare(a.tier, b.tier)
	}
	if a.sargs != b.sargs {
		return intCompare(b.sargs, a.sargs) // more search arguments wins
	}
	return intCompare(a.shape, b.shape)
}

// primaryVsIndexRankOf places one plan on criterion #7's ladder.
//
// Under PREFER_SCAN (the Cascades default) the penalised shape is the index
// scan that must pay for a fetch; under the index-preferring configurations it
// is the lone primary scan, and Java's type-filter sub-case is moot there
// because both of its branches already return "prefer the index".
func primaryVsIndexRankOf(e expressions.RelationalExpression, ops expressionCounts, pref IndexScanPreference) primaryVsIndexRank {
	if ops.inMemorySortCount > 0 {
		return primaryVsIndexRank{tier: primaryVsIndexTierSorted}
	}
	isPrimaryScan := ops.scanCount == 1 && ops.indexScanCount == 0 && ops.coveringIndexCount == 0
	isIndexScanWithFetch := isSingularIndexScanWithFetch(ops)

	if pref != PreferScan {
		// Only the lone primary scan is penalised, unconditionally: there is no
		// trade-off left to weigh once the configuration has said "prefer the
		// index" for every branch.
		if isPrimaryScan {
			return primaryVsIndexRank{tier: primaryVsIndexTierContested}
		}
		return primaryVsIndexRank{tier: primaryVsIndexTierUnencumbered}
	}

	switch {
	case isPrimaryScan && ops.typeFilterCount > 0:
		return primaryVsIndexRank{
			tier:  primaryVsIndexTierContested,
			sargs: distinctSargCount(e),
			shape: 0,
		}
	case isIndexScanWithFetch && ops.typeFilterCount == 0:
		return primaryVsIndexRank{
			tier:  primaryVsIndexTierContested,
			sargs: distinctSargCount(e),
			shape: 1,
		}
	case isIndexScanWithFetch:
		return primaryVsIndexRank{tier: primaryVsIndexTierEncumberedIndex}
	default:
		// A lone primary scan that pays no type-filter discard, and every plan
		// with no stake in the trade-off (a covering index that needs no fetch,
		// a multi-access plan, …).
		return primaryVsIndexRank{tier: primaryVsIndexTierUnencumbered}
	}
}

// distinctSargCount is |ComparisonsProperty| for e's concrete plan tree — the
// cardinality of the SET Java's comparePrimaryScanToIndexScan takes differences
// of, so repeated comparisons on different columns count once, as they do in
// Java's Set<Comparisons.Comparison>.
func distinctSargCount(e expressions.RelationalExpression) int {
	all := scanSargComparisons(e)
	distinct := 0
	for i, c := range all {
		seen := false
		for _, earlier := range all[:i] {
			if sargComparisonEqual(c, earlier) {
				seen = true
				break
			}
		}
		if !seen {
			distinct++
		}
	}
	return distinct
}

// indexScanPreferenceOf reads the IndexScanPreference from the planner config,
// defaulting to PreferScan (the Cascades default) when the context or config is
// absent.
func indexScanPreferenceOf(ctx PlanContext) IndexScanPreference {
	if ctx == nil {
		return PreferScan
	}
	return ctx.GetPlannerConfiguration().IndexScanPreference
}

// scanSargComparisons collects the BARE SARG comparisons (compared by Comparison
// identity — type/comparand/escape/parameter — NOT by column, which is implicit
// in ScanComparisons position) from every scan/index plan in e's CONCRETE plan
// tree. Mirrors Java's ComparisonsProperty (a Set<Comparisons.Comparison>).
//
// It unwraps to the concrete RecordQueryPlan (GetRecordQueryPlan) and walks it
// via GetChildren — the production scanPlanExpression / TypeFilter(Scan) wrapper
// exposes NO quantifiers (GetQuantifiers()==nil, like the counts walk's
// findExpressionsByType unwrap), so an expression-level walk would miss the
// nested scan's SARGs and make the primary set spuriously empty, firing the
// sub-case whenever the index has any SARG (e.g. demoting a PK point lookup).
//
// Comparisons are compared by structural equality (sargComparisonEqual), NOT a
// rendered/hashed key: display text collides distinct constants (int64(1) vs
// float64(1)) and an alias-blind hash collides correlated composite-key SARGs
// (k1=outerA.id vs k2=outerB.id).
func scanSargComparisons(e expressions.RelationalExpression) []*predicates.Comparison {
	var out []*predicates.Comparison
	if ph, ok := e.(physicalPlanExpression); ok {
		if plan := ph.GetRecordQueryPlan(); plan != nil {
			collectPlanSargComparisons(plan, &out)
		}
	}
	return out
}

func collectPlanSargComparisons(p plans.RecordQueryPlan, out *[]*predicates.Comparison) {
	if p == nil {
		return
	}
	var ranges []*predicates.ComparisonRange
	switch w := p.(type) {
	case *plans.RecordQueryScanPlan:
		ranges = w.GetScanComparisons()
	case *plans.RecordQueryIndexPlan:
		ranges = w.GetScanComparisons()
	case *plans.RecordQueryCoveringIndexPlan:
		// The covering scan performs its inner's range read, so its SARGs are the
		// inner's. An explicit arm is REQUIRED, not a convenience: the inner is a
		// field, so the GetChildren() descent below never reaches it, and without
		// this the search-argument set of every covering access would read as
		// EMPTY — demoting a fully SARGed covering scan against an unbound one.
		ranges = w.GetScanComparisons()
	}
	for _, r := range ranges {
		switch {
		case r.IsEquality():
			if eq := r.GetEqualityComparison(); eq != nil {
				*out = append(*out, eq)
			}
		case r.IsInequality():
			*out = append(*out, r.GetInequalityComparisons()...)
		}
	}
	for _, c := range p.GetChildren() {
		collectPlanSargComparisons(c, out)
	}
}

// sargComparisonEqual is the FULL structural identity of a scan comparison, the
// analog of the polymorphic Java Comparisons.Comparison.equals — every identity
// field of the flat Go Comparison struct: type, comparand (alias-SENSITIVE
// ValuesStructurallyEqual, so k1=outerA.id and k2=outerB.id are distinct),
// escape, parameter name, the text-search variants (tokenizer/analyzer/max
// distance/strict prefix) and the vector distance-rank variants (query vector /
// EfSearch / IsReturningVectors). The comparand is IGNORED for unary comparisons
// (IS NULL / IS NOT NULL), where it is semantically absent. NO column/position
// component (implicit in ScanComparisons position, deliberately excluded).
func sargComparisonEqual(a, b *predicates.Comparison) bool {
	if a == nil || b == nil {
		return a == b
	}
	if a.Type != b.Type ||
		a.ParameterName != b.ParameterName ||
		a.TextTokenizerName != b.TextTokenizerName ||
		a.TextAnalyzerName != b.TextAnalyzerName ||
		a.TextMaxDistance != b.TextMaxDistance ||
		a.TextStrictPrefix != b.TextStrictPrefix {
		return false
	}
	if !intPtrEqual(a.EfSearch, b.EfSearch) || !boolPtrEqual(a.IsReturningVectors, b.IsReturningVectors) {
		return false
	}
	if !values.ValuesStructurallyEqual(a.QueryVector, b.QueryVector) {
		return false
	}
	if a.Type.IsUnary() {
		return true // comparand semantically absent for IS NULL / IS NOT NULL
	}
	return values.ValuesStructurallyEqual(a.Operand, b.Operand)
}

func intPtrEqual(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func boolPtrEqual(a, b *bool) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// isSingularIndexScanWithFetch matches Java's check: a single index scan
// (non-covering or covering) that is accompanied by a fetch.
func isSingularIndexScanWithFetch(ops expressionCounts) bool {
	if ops.scanCount != 0 {
		return false
	}
	if ops.indexScanCount == 1 {
		return true
	}
	return ops.coveringIndexCount == 1 && ops.fetchCount >= 1
}
