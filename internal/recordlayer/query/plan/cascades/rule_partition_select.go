// Portions derived from FoundationDB Record Layer (PartitionSelectRule.java,
// Quantifier.java, SelectExpression.java, ExplorationCascadesRule.java,
// and others),
// Copyright 2015-2020 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2021 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/matching"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// PartitionSelectRule splits a SelectExpression with N >= 3 quantifiers
// into two levels: a lower SelectExpression containing a subset of the
// quantifiers (the "lower" partition) and an upper SelectExpression
// containing the remaining quantifiers plus a new ForEach quantifier
// over the lower Select. Predicates are classified by their correlations
// and distributed to the level where they can be evaluated earliest.
//
// This is the core of join enumeration in the Cascades optimizer:
// if a query has FROM a, b, c WHERE a.x = b.x AND b.y = c.y, this
// rule partitions the quantifiers into connected components (a,b and
// b,c share predicates so they form one component — or the rule
// explores every possible bipartition and lets cost decide).
//
// The rule fires once per distinct bipartition of the quantifier set.
// Each firing produces at most one yield — the upper SelectExpression.
// Convergence is guaranteed because each yielded expression has strictly
// fewer quantifiers at the top level than the input.
//
// Ports Java's PartitionSelectRule (ExplorationCascadesRule).
type PartitionSelectRule struct {
	matcher matching.BindingMatcher
}

func NewPartitionSelectRule() *PartitionSelectRule {
	return &PartitionSelectRule{
		matcher: NewExpressionMatcher[*expressions.SelectExpression]("partition_select").WithRootPredicate(
			func(sel *expressions.SelectExpression) bool { return len(sel.GetQuantifiers()) >= 3 }),
	}
}

func (r *PartitionSelectRule) ConstraintDependencies() []any { return nil }

func (r *PartitionSelectRule) Matcher() matching.BindingMatcher { return r.matcher }

func (r *PartitionSelectRule) OnMatch(call *ExpressionRuleCall) {
	if call.CancellationErr() != nil {
		return
	}
	sel := matching.Get[*expressions.SelectExpression](call.Bindings, r.matcher)
	quantifiers := sel.GetQuantifiers()
	if !canPartitionSelect(sel, quantifiers) {
		return
	}

	// Existential quantifiers partition like any other. Java's
	// PartitionSelectRule enumerates EVERY subset of the quantifiers
	// (`combinations(combinationQuantifierMatcher, c -> 0, Collection::size)`,
	// PartitionSelectRule.java:65-66) and has no notion of an existential being
	// ineligible; the shape that reaches ImplementNestedLoopJoinRule is always
	// binary, because that rule matches `exactlyInAnyOrder(outer, inner)`
	// (ImplementNestedLoopJoinRule.java:98).
	//
	// A bail here for `1 existential + <=2 ForEach` used to hand that exact shape
	// to the NLJ rule's three-quantifier arm instead. It was not a preference
	// between two working decompositions: the peel it suppressed produced a plan
	// that returned zero rows, because the peeled lower's EXISTS predicate reached
	// a PredicatesFilter in its structural form. That is fixed at its cause —
	// predicates are residualised before they become filters, as Java does, and a
	// filter carrying a structural predicate is now rejected at construction —
	// so the bail has nothing left to protect against (RFC-235).
	// Projected existentials partition too, as in Java: each one's nullable
	// witness flows through its own FlatMap (several projected EXISTS beside
	// WHERE-EXISTS filters included; Java corpus exists-in-select.yamsql).

	plannerCfg := call.Context.GetPlannerConfiguration()
	ctx := newPartitionSelectContext(sel, quantifiers)

	// We iterate over all 2^N - 2 non-trivial subsets via bitmask.
	total := 1 << len(ctx.allAliases)
	for mask := 1; mask < total-1; mask++ {
		// This is the rule's exponential seam (2^N bipartitions). A task-loop
		// check alone cannot interrupt one large invocation.
		if call.CancellationErr() != nil {
			return
		}
		if abort := r.processPartitionMask(
			call, &ctx, mask, plannerCfg.ShouldJoinRightDeep, plannerCfg.ShouldDeferCrossProducts,
		); abort {
			return
		}
	}
}

func canPartitionSelect(sel *expressions.SelectExpression, quantifiers []expressions.Quantifier) bool {
	if len(quantifiers) < 3 {
		return false
	}

	// Both halves are rebuilt via NewSelectExpressionWithAliases, which has no
	// joinType parameter and so always defaults to JoinInner — this rule NEVER
	// carries the original select's JoinType forward. A LEFT/RIGHT/FULL OUTER
	// select's null-extension is directional and belongs to exactly the binary
	// {preserved, null-supplying} shape RewriteOuterJoinRule builds, so
	// bipartitioning it into two always-JoinInner halves would erase that
	// null-extension outright (not merely mis-time a predicate), silently
	// dropping unmatched rows. ChildrenAsSet() (JoinInner || JoinCross) is the
	// gate: a CROSS select carries no predicates and no directional semantics, so
	// splitting it into two default-JoinInner halves reproduces identical rows.
	//
	// THIS BLUNTNESS WAS TESTED AND IS KEPT. The obvious refinement — refuse only
	// the bipartitions that SPLIT the join's two sides, rebuild the lower with
	// the original JoinType, and let the semi-join filters peel off — was built
	// (SealedGraphExpansion.BuildSelectWithJoinType) and measured. It fixed the
	// uncorrelated arm of projected-EXISTS-over-LEFT-JOIN and produced WRONG ROWS
	// on the other two: the winning plan came out as
	// `FlatMap(outer=FlatMap(outer=Scan(EMP), inner=Scan(DEPT,[=])), …)` — driving
	// from the NULL-SUPPLYING side with no DefaultOnEmpty anywhere — and returned
	// 0 rows where 2 are correct.
	//
	// WHERE THE ROWS WENT IS STILL UNKNOWN, and one plausible answer is already
	// ruled out. RewriteOuterJoinRule yields a TWO-quantifier select carrying
	// JoinInner plus a NullOnEmpty quantifier (rule_rewrite_outer_join.go:172-205),
	// so this rule never sees that shape at all — it needs >= 3 quantifiers. The
	// select the refinement partitioned was the ORIGINAL JoinLeftOuter one, and
	// its lower rebuilt as JoinLeftOuter with the ON-predicate intact, which is
	// precisely what RewriteOuterJoinRule accepts. So the wrong plan came from a
	// member the refinement admitted, and WHICH member has not been identified.
	//
	// Until it is, a blunt refusal that declines a plannable query is strictly
	// better than a precise one that answers it wrongly.
	//
	// THE WRONG ROWS WERE NOT SILENT, and the distinction is worth keeping
	// straight because it changes what the safety net is owed.
	// TestFDB_ProjectedExistsOverLeftJoin and TestFDB_LeftJoinExistsResidual both
	// assert ROWS and both caught it. What they could not do is CHANGE STATE: they
	// were already red on the 0AF00 decline, so the refinement moved them from one
	// red to another and the failure COUNT never moved. A red test cannot go
	// redder — so in an area with known-failing tests, a count is not a regression
	// detector and the per-test messages have to be read.
	//
	// What this costs is real and measured, not theoretical: projected EXISTS
	// over a LEFT JOIN is unplannable in Go and Java answers it — see
	// conformance/projected_exists_left_join_java_probe_test.go, where Java
	// returns [[10 false] [20 false]] and Go returns 0AF00. That was covered by
	// the NLJ rule's three-quantifier arm until RFC-235 retired it, and it is the
	// one capability that retirement removed.
	if !sel.ChildrenAsSet() {
		return false
	}

	// NOTE — A NULL-ON-EMPTY QUANTIFIER MAY BE SEPARATED FROM ITS PARTNER, and
	// that is not the same question the join-type gate above answers.
	//
	// A guard was added here requiring both sides of an outer join to land in the
	// same half whenever any quantifier was marked NullOnEmpty, on the reasoning
	// that splitting the pair erases the extension. It does not, and the reason is
	// WHERE each spelling keeps the property:
	//
	//   - a non-set JoinType puts it on the PAIR. Rebuilding either half as
	//     JoinInner loses it, which is what the gate above refuses.
	//   - NullOnEmpty puts it on the QUANTIFIER, and the quantifier travels. A
	//     null-on-empty leg still null-extends in whichever half it lands.
	//
	// Measured: the guard took `SELECT * FROM la a LEFT JOIN lb b ON a.gid = b.gid
	// WHERE EXISTS (…)` from a correct plan to 0AF00
	// (TestFDB_LeftBoxWhereExistsOrdinal), because that query is planned through a
	// bipartition that separates them.

	// StrictSingle is a semantic edge contract owned by the binary
	// correlated-scalar lowering. This N-way partitioner rebuilds the lower edge
	// as a plain ForEach, so accepting a flagged input would erase its
	// at-most-one-row guarantee before ImplementNestedLoopJoinRule can install
	// the strict FirstOrDefault. SQL lowering does not emit supported N-way
	// strict shapes; fail closed until partitioning can preserve and orient one.
	return !hasStrictSingleQuantifier(quantifiers)
}

type partitionSelectContext struct {
	sel                      *expressions.SelectExpression
	quantifiers              []expressions.Quantifier
	resultValue              values.Value
	quantAliasToSource       map[values.CorrelationIdentifier]string
	aliasToQ                 map[values.CorrelationIdentifier]expressions.Quantifier
	buriedToExistential      map[values.CorrelationIdentifier]values.CorrelationIdentifier
	fullCorrelationOrder     map[values.CorrelationIdentifier]map[values.CorrelationIdentifier]struct{}
	independentPartitioning  []map[values.CorrelationIdentifier]struct{}
	projectedContinuation    values.CorrelationIdentifier
	hasProjectedContinuation bool
	filteringContinuation    values.CorrelationIdentifier
	hasFilteringContinuation bool
	allPredicates            []predicates.QueryPredicate
	allAliases               []values.CorrelationIdentifier
}

func newPartitionSelectContext(
	sel *expressions.SelectExpression,
	quantifiers []expressions.Quantifier,
) partitionSelectContext {
	// Preserve explicit source bindings across partitioning; programmatic selects
	// can name runtime sources independently of their quantifier aliases.
	srcAliases := sel.GetSourceAliases()
	quantAliasToSource := make(map[values.CorrelationIdentifier]string, len(quantifiers))
	// Build alias → quantifier map.
	// Enumerate all non-trivial bipartitions of the quantifier set.
	// "lower" is each non-empty proper subset; "upper" is the complement.
	aliasToQ := make(map[values.CorrelationIdentifier]expressions.Quantifier, len(quantifiers))
	allAliases := make([]values.CorrelationIdentifier, len(quantifiers))
	for i, q := range quantifiers {
		if i < len(srcAliases) {
			quantAliasToSource[q.GetAlias()] = srcAliases[i]
		}
		aliasToQ[q.GetAlias()] = q
		allAliases[i] = q.GetAlias()
	}

	// Legacy programmatic predicates may name a source inside an existential.
	// Keep those predicates with their owner rather than stranding the source.
	buriedToExistential := make(map[values.CorrelationIdentifier]values.CorrelationIdentifier)
	for _, q := range quantifiers {
		if q.Kind() != expressions.QuantifierExistential {
			continue
		}
		for buried := range boundAliasesOfReference(q.GetRangesOver()) {
			if _, isSelectAlias := aliasToQ[buried]; isSelectAlias {
				continue
			}
			buriedToExistential[buried] = q.GetAlias()
		}
	}

	// Compute the full transitive correlation closure among quantifiers.
	// For each quantifier alias A, fullCorrelationOrder[A] is the set of
	// other quantifier aliases that A transitively depends on.
	fullCorrelationOrder := computeTransitiveCorrelationOrder(quantifiers)

	// Compute independent quantifiers partitioning — used to defer
	// cross products when configured to do so.
	independentPartitioning := computeIndependentQuantifiersPartitioning(sel, fullCorrelationOrder)
	projectedContinuation, hasProjectedContinuation := independentForEachBlockBelowProjectedExistential(sel, fullCorrelationOrder)
	filteringContinuation, hasFilteringContinuation := independentForEachBlockBelowFilteringExistential(sel, fullCorrelationOrder)

	// The select's conjuncts (its list, lifted flat by the constructor): the classifier loop
	// consumes them per bipartition, and the disconnected-lower guard judges
	// lower connectivity against the FULL set, including spanning predicates
	// whose upper dependencies prevent placing them in the lower.
	allPredicates := splitRangesByLocalCorrelation(sel.GetPredicates(), aliasToQ, buriedToExistential)

	return partitionSelectContext{
		sel:                      sel,
		quantifiers:              quantifiers,
		resultValue:              sel.GetResultValue(),
		quantAliasToSource:       quantAliasToSource,
		aliasToQ:                 aliasToQ,
		buriedToExistential:      buriedToExistential,
		fullCorrelationOrder:     fullCorrelationOrder,
		independentPartitioning:  independentPartitioning,
		projectedContinuation:    projectedContinuation,
		hasProjectedContinuation: hasProjectedContinuation,
		filteringContinuation:    filteringContinuation,
		hasFilteringContinuation: hasFilteringContinuation,
		allPredicates:            allPredicates,
		allAliases:               allAliases,
	}
}

func (r *PartitionSelectRule) processPartitionMask(
	call *ExpressionRuleCall,
	ctx *partitionSelectContext,
	mask int,
	shouldJoinRightDeep, shouldDeferCrossProducts bool,
) bool {
	lowerAliases, upperAliases, keepsForEachBlock, keepsFilteredBlock, ok := buildPartitionHalves(
		ctx, mask, shouldJoinRightDeep, shouldDeferCrossProducts,
	)
	if !ok {
		return false
	}

	uppersDependingOnLowers, lowersCorrelatedToByUpperAliases, lowerAliasCorrelatedToByUpperAliases, ok := checkPartitionDependencies(ctx, lowerAliases, upperAliases)
	if !ok {
		return false
	}

	lowerPredicates, upperPredicates, deeplyCorrelatedPredicates, lowersCorrelatedToByUppers, liveViaPredicate := classifyPartitionPredicates(ctx, lowerAliases, upperAliases, uppersDependingOnLowers)

	if !isPartitionAdmissible(
		ctx, lowerAliases, upperAliases, lowersCorrelatedToByUpperAliases,
		lowerAliasCorrelatedToByUpperAliases, lowersCorrelatedToByUppers,
		liveViaPredicate, lowerPredicates, keepsForEachBlock, keepsFilteredBlock,
	) {
		return false
	}

	lowerBuilder := buildPartitionLowerBuilder(ctx, lowerAliases, lowerPredicates, deeplyCorrelatedPredicates)
	return yieldPartitionedSelect(
		call, r, ctx, lowerAliases, upperAliases,
		lowersCorrelatedToByUpperAliases, lowerAliasCorrelatedToByUpperAliases,
		lowersCorrelatedToByUppers, lowerBuilder, upperPredicates,
	)
}

func buildPartitionLowerBuilder(
	ctx *partitionSelectContext,
	lowerAliases map[values.CorrelationIdentifier]struct{},
	lowerPredicates, deeplyCorrelatedPredicates []predicates.QueryPredicate,
) *GraphExpansionBuilder {
	// Build the lower GraphExpansion.
	lowerBuilder := NewGraphExpansionBuilder()
	for _, a := range ctx.allAliases {
		if _, inLower := lowerAliases[a]; inLower {
			lowerBuilder.AddQuantifier(ctx.aliasToQ[a])
		}
	}
	for _, p := range lowerPredicates {
		lowerBuilder.AddPredicate(p)
	}
	for _, p := range deeplyCorrelatedPredicates {
		lowerBuilder.AddPredicate(p)
	}
	return lowerBuilder
}

// addPartitionUpperQuantifiers appends the new lower quantifier, the upper tables, and the
// upper predicates to a fresh upper builder. It serves case 1 / case 2
// only (the ≥2-live-lowers merge case routes through
// positionalMergeCase, which translates the upper predicates onto the
// merge quantifier itself): the lower keeps each live table under its
// ORIGINAL alias (case 2 flows the single live table's row unchanged),
// so an upper predicate referencing it resolves directly and passes
// through unchanged. (RFC-043.)
func addPartitionUpperQuantifiers(
	ctx *partitionSelectContext,
	newLowerQ expressions.Quantifier,
	upperAliases map[values.CorrelationIdentifier]struct{},
	upperPredicates []predicates.QueryPredicate,
) *GraphExpansionBuilder {
	upperBuilder := NewGraphExpansionBuilder()
	upperBuilder.AddQuantifier(newLowerQ)
	for _, a := range ctx.allAliases {
		if _, inUpper := upperAliases[a]; inUpper {
			upperBuilder.AddQuantifier(ctx.aliasToQ[a])
		}
	}
	for _, p := range upperPredicates {
		upperBuilder.AddPredicate(p)
	}
	return upperBuilder
}

func yieldPartitionedSelect(
	call *ExpressionRuleCall,
	r *PartitionSelectRule,
	ctx *partitionSelectContext,
	lowerAliases, upperAliases, lowersCorrelatedToByUpperAliases map[values.CorrelationIdentifier]struct{},
	lowerAliasCorrelatedToByUpperAliases values.CorrelationIdentifier,
	lowersCorrelatedToByUppers []values.CorrelationIdentifier,
	lowerBuilder *GraphExpansionBuilder,
	upperPredicates []predicates.QueryPredicate,
) bool {
	// Build the upper SelectExpression.
	var upperSelectExpression *expressions.SelectExpression
	var abort bool

	// The upper select flows the parent result value UNCHANGED — an
	// ordinal seed names exactly the aliases it references, and the
	// positional merge
	// arm (positionalMergeCase) owns the ≥2-live-lowers collapse.

	if len(lowersCorrelatedToByUpperAliases) == 0 && len(lowersCorrelatedToByUppers) == 0 {
		upperSelectExpression, abort = buildCase1PartitionSelect(
			call, ctx, lowerAliasCorrelatedToByUpperAliases, upperAliases, lowerBuilder, upperPredicates,
		)
	} else if len(lowersCorrelatedToByUppers) >= 2 {
		// Merge case: ≥2 live lower tables. The POSITIONAL merge arm is the
		// sole owner.
		upperSelectExpression = r.positionalMergeCase(
			call, ctx.sel, ctx.resultValue, ctx.aliasToQ, ctx.allAliases,
			upperAliases, lowersCorrelatedToByUppers, lowerBuilder, upperPredicates,
		)
		if upperSelectExpression == nil {
			return false
		}
		upperSelectExpression = applyPartitionExistentialSourceAliases(
			call, upperSelectExpression, ctx.quantAliasToSource,
		)
		if upperSelectExpression == nil {
			return true
		}
		call.Yield(upperSelectExpression)
		return false
	} else {
		upperSelectExpression, abort = buildCase2PartitionSelect(
			call, ctx, lowersCorrelatedToByUpperAliases, lowerAliasCorrelatedToByUpperAliases,
			lowersCorrelatedToByUppers, upperAliases, lowerBuilder, upperPredicates,
		)
	}

	if upperSelectExpression == nil {
		return abort
	}
	upperSelectExpression = applyPartitionExistentialSourceAliases(
		call, upperSelectExpression, ctx.quantAliasToSource,
	)
	if upperSelectExpression == nil {
		return true
	}
	call.Yield(upperSelectExpression)
	return false
}

// buildCase1PartitionSelect handles Case 1: No upper-to-lower correlation. Lower result is a
// literal scalar 1 (cross-product style).
func buildCase1PartitionSelect(
	call *ExpressionRuleCall,
	ctx *partitionSelectContext,
	lowerAliasCorrelatedToByUpperAliases values.CorrelationIdentifier,
	upperAliases map[values.CorrelationIdentifier]struct{},
	lowerBuilder *GraphExpansionBuilder,
	upperPredicates []predicates.QueryPredicate,
) (*expressions.SelectExpression, bool) {
	lowerBuilder.AddColumn("", &values.ConstantValue{
		Value: int64(1),
		Typ:   values.NotNullLong,
	})
	lowerSelectExpr, err := lowerBuilder.Build().Seal().BuildSelect()
	if err != nil {
		call.Fail(err)
		return nil, true
	}
	lowerSelectExpr = applyPartitionExistentialSourceAliases(call, lowerSelectExpr, ctx.quantAliasToSource)
	if lowerSelectExpr == nil {
		return nil, true
	}
	newLowerQ := expressions.NamedForEachQuantifier(
		lowerAliasCorrelatedToByUpperAliases,
		call.MemoizeExpression(lowerSelectExpr),
	)
	upperSelectExpression, err := addPartitionUpperQuantifiers(
		ctx, newLowerQ, upperAliases, upperPredicates,
	).Build().Seal().BuildSelectWithResultValue(ctx.resultValue)
	if err != nil {
		call.Fail(err)
		return nil, true
	}
	return upperSelectExpression, false
}

// buildCase2PartitionSelect handles Case 2: Exactly one live lower alias. Lower's result value is that
// alias's flowed object value (a single table's row).
func buildCase2PartitionSelect(
	call *ExpressionRuleCall,
	ctx *partitionSelectContext,
	lowersCorrelatedToByUpperAliases map[values.CorrelationIdentifier]struct{},
	lowerAliasCorrelatedToByUpperAliases values.CorrelationIdentifier,
	lowersCorrelatedToByUppers []values.CorrelationIdentifier,
	upperAliases map[values.CorrelationIdentifier]struct{},
	lowerBuilder *GraphExpansionBuilder,
	upperPredicates []predicates.QueryPredicate,
) (*expressions.SelectExpression, bool) {
	var lowerAlias values.CorrelationIdentifier
	if len(lowersCorrelatedToByUpperAliases) == 0 {
		lowerAlias = lowersCorrelatedToByUppers[0]
	} else {
		lowerAlias = lowerAliasCorrelatedToByUpperAliases
	}

	// Java's `Quantifier.getFlowedObjectValue()` is
	// `QuantifiedObjectValue.of(getAlias(), getFlowedObjectType())`
	// (Quantifier.java:801-803) — ALWAYS typed, so no Java site flows a row
	// whose shape is unstated. This lower select flows one table's whole row,
	// and the row it flows is that quantifier's, type included.
	//
	// The type is not decoration here. A downstream reader that has to bake an
	// ordinal against this row has no domain to bake in without it, so every
	// read through the leg falls through to the qualified NAME; and a
	// reference left source-relative evaluates to NULL against the build-bound
	// row, which is a join returning nothing with no error.
	//
	// A member DISAGREEMENT declines this bipartition rather than falling back
	// to an untyped row. The fallback is the tempting move and it is the wrong
	// one: it would flow a row shape chosen by memo insertion order, which is
	// precisely what the agreement verification exists to refuse. Declining
	// costs one bipartition; the others still yield, and the rules that do not
	// partition are untouched.
	flowedValue, flowedErr := ctx.aliasToQ[lowerAlias].RequireFlowedObjectValue()
	if flowedErr != nil {
		return nil, false
	}
	lowerSelectExpr, err := lowerBuilder.Build().Seal().BuildSelectWithResultValue(flowedValue)
	if err != nil {
		call.Fail(err)
		return nil, true
	}
	lowerSelectExpr = applyPartitionExistentialSourceAliases(call, lowerSelectExpr, ctx.quantAliasToSource)
	if lowerSelectExpr == nil {
		return nil, true
	}
	newLowerQ := expressions.NamedForEachQuantifier(
		lowerAlias,
		call.MemoizeExpression(lowerSelectExpr),
	)
	// The lower flows its single live table's row UNDER ITS ORIGINAL
	// ALIAS, so an upper predicate referencing that alias still resolves
	// directly — nothing buried under a new name.
	// (Every lower alias a spanning predicate touches is added to the live
	// set, so with exactly one live lower the only lower alias an upper
	// predicate can name is this one.)
	upperSelectExpression, err := addPartitionUpperQuantifiers(
		ctx, newLowerQ, upperAliases, upperPredicates,
	).Build().Seal().BuildSelectWithResultValue(ctx.resultValue)
	if err != nil {
		call.Fail(err)
		return nil, true
	}
	return upperSelectExpression, false
}

// applyPartitionExistentialSourceAliases preserves explicit source bindings and
// ensures [ForEach outer, Existential inner] ordering required by ImplementNLJRule.
func applyPartitionExistentialSourceAliases(
	call *ExpressionRuleCall,
	s *expressions.SelectExpression,
	quantAliasToSource map[values.CorrelationIdentifier]string,
) *expressions.SelectExpression {
	if len(s.GetSourceAliases()) > 0 {
		return s
	}
	orig := s.GetQuantifiers()
	hasExistential := false
	for _, q := range orig {
		if q.Kind() == expressions.QuantifierExistential {
			hasExistential = true
			break
		}
	}
	if !hasExistential {
		return s
	}
	// ImplementNestedLoopJoinRule reads the OUTER from source-alias/quantifier
	// slot 0 and the existential INNER from slot 1, so the quantifiers must be
	// ordered [ForEach outer, Existential inner] — the shape the flat translator
	// build always emits but a partition bipartition can invert. Reorder
	// ForEach-first (a select's quantifier order is not semantically load-bearing
	// — the result value binds by alias), and set source aliases parallel.
	qs := make([]expressions.Quantifier, 0, len(orig))
	for _, q := range orig {
		if q.Kind() == expressions.QuantifierForEach {
			qs = append(qs, q)
		}
	}
	for _, q := range orig {
		if q.Kind() != expressions.QuantifierForEach {
			qs = append(qs, q)
		}
	}
	srcs := make([]string, len(qs))
	for i, q := range qs {
		if src, ok := quantAliasToSource[q.GetAlias()]; ok {
			srcs[i] = src
		} else {
			srcs[i] = q.GetAlias().Name() // a fresh lower/merge quantifier: alias IS its source
		}
	}
	rebuilt, err := expressions.NewSelectExpressionWithAliases(s.GetResultValue(), qs, s.GetPredicates(), srcs)
	if err != nil {
		call.Fail(err)
		return nil
	}
	return rebuilt
}

var _ ExpressionRule = (*PartitionSelectRule)(nil)
