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
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/relapi"
)

// andOf combines predicates into a single QueryPredicate: nil for an empty list,
// the lone predicate for one, an AndPredicate for several. Used to rebuild a
// filter's predicate from a filtered subset (e.g. only the EXISTS markers).
func andOf(preds []predicates.QueryPredicate) predicates.QueryPredicate {
	switch len(preds) {
	case 0:
		return nil
	case 1:
		return preds[0]
	default:
		return predicates.NewAnd(preds...)
	}
}

// buildExistentialSelect builds the SelectExpression for a LogicalFilter that
// carries existential subqueries (RFC-141). It attaches a ForEach(outer) plus
// one Existential quantifier per subquery, threading the WHERE predicates (the
// ExistentialValuePredicate routes to the residual semi-join filter in the NLJ
// rule) and each subquery's correlation predicate. The resultValue is:
//
//   - resultOverride when non-nil — a PROJECTED EXISTS folds its projection's
//     RecordConstructor in here so the existential boolean is evaluated by the
//     FlatMap's result value with the inner binding live (matching Java's
//     "FLATMAP q0 -> { ... DEFAULT NULL AS q1 RETURN (q0.ID, exists(q1)) }");
//   - the bare outer QuantifiedObjectValue otherwise (WHERE-EXISTS — a separate
//     projection above handles the SELECT list).
func (t *cascadesTranslator) buildExistentialSelect(
	f *logical.LogicalFilter,
	innerRef *expressions.Reference,
	resultOverride values.Value,
) expressions.RelationalExpression {
	// Projected EXISTS + JOIN in FROM (no WHERE): the existential filter's input
	// is a LogicalJoin. Flatten the join's two ForEach quantifiers and the
	// existential quantifier(s) into ONE SelectExpression with the projection as
	// the result value — the same 2+1 flatten translateJoinWithExists does for
	// WHERE-EXISTS, but emitting the folded projection. Nesting the join
	// SelectExpression inside the existential one (the non-join path's single
	// outer quantifier over translateJoin(join)) would put the projected
	// ExistsValue above the join's own select; the flatten keeps the projection —
	// and its ExistsValue — in the same SelectExpression that owns the existential
	// quantifier, so the §8 guard passes and the boolean is computed with the
	// inner binding live (Java's single SelectExpression: all FROM quantifiers +
	// the existential + the projection).
	if join, ok := f.Input.(*logical.LogicalJoin); ok && resultOverride != nil {
		// B1: a gated arity>=3 non-dup INNER cluster
		// ordinalizes via the existential wrap over its own gathered cluster —
		// the join stays a separately-enumerated (SARG-preserving) expression
		// and the projection + EXISTS correlations rebase onto its positional
		// output. Fail-open: nil falls through below.
		if sel := t.translateExistsOverGatheredCluster(join, f, resultOverride); sel != nil {
			return sel
		}
		if !projectionReferencesExistsSubquery([]values.Value{resultOverride}) {
			// The WIDENED fold (a plain WHERE-EXISTS with no projected EXISTS)
			// exists ONLY for the B1 arm; when it declines, bail the fold so the
			// ordinary (un-folded) path keeps today's name-model plan shape —
			// folding it through the name-model flatten would CHANGE plan shapes
			// for shapes B1 doesn't serve.
			return nil
		}
		return t.buildExistentialJoinSelect(join, f, resultOverride)
	}

	outerAlias := sourceBinding(f.Input)
	outerQ := t.namedQuantifier(outerAlias, innerRef)
	quantifiers := []expressions.Quantifier{outerQ}

	allPreds := splitNonExistsPredicates(f.Predicate)
	allPreds = append(allPreds, extractExistsPredicates(f.Predicate)...)
	var innerCorrNames []string
	for _, esq := range f.ExistsSubqueries {
		subRef := t.existsInputRef(esq)
		if subRef == nil {
			return nil
		}
		existQ := expressions.NamedExistentialQuantifier(esq.Alias, subRef)
		quantifiers = append(quantifiers, existQ)
		innerCorrNames = append(innerCorrNames, esq.Alias.Name())
	}

	var sourceAliases []string
	if outerAlias != "" {
		sourceAliases = []string{outerAlias}
		sourceAliases = append(sourceAliases, innerCorrNames...)
	}

	resultValue := resultOverride
	if resultValue == nil {
		// THE UNTYPED-QOV DIVERGENCE IS MINTED HERE, not at the FlatMap
		// constructions that were previously credited with it.
		//
		// Java builds a simple select's result value as
		// overQuantifier.getFlowedObjectValue() (GraphExpansion.java:401), which is
		// typed unconditionally — QuantifiedObjectValue.of has no untyped overload
		// (QuantifiedObjectValue.java:187) and Quantifier.getFlowedObjectType is a
		// Verify.verify plus requireNonNull (Quantifier.java:801-810). Java cannot
		// express what this line builds.
		//
		// The three cascades sites that hand this value to a RecordQueryFlatMapPlan
		// flow it verbatim, exactly as Java's three constructions flow
		// selectExpression.getResultValue() (ImplementNestedLoopJoinRule.java:187,
		// 201, 214), so their untyped counts are a count of COURIERS. This mint is
		// the author, and it is counted here so the divergence is booked against a
		// measurement instead of against an inference.
		flowed, err := outerQ.RequireFlowedObjectValue()
		if err != nil {
			t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
				"existential outer quantifier has no exact flowed object: %v", err))
			return nil
		}
		resultValue = flowed
		if h := values.Census(); h != nil {
			h.SelectResultMint(values.SelectResultMintExistsSelect, resultValue)
		}
	}
	return t.exactSelectWithAliases(
		resultValue,
		quantifiers,
		allPreds,
		sourceAliases,
	)
}

// isScanFamilyLeg reports whether a logical leg is a single scan source
// (optionally under filters), unwrapping Filter/Fetch/FetchOnDemand to a
// Scan/Index base. It is the SOLE gate on this decision: it began as the logical
// proxy for a physical leg walk that made the same call, and that walk retired
// with the three-quantifier NLJ arm (RFC-235), leaving no second opinion to
// diverge from. The F2-LEFT projected-EXISTS fold ordinalizes ONLY when both
// legs are scan-family; a join/unnest/union/aggregate leg (a buried box) is not
// and must decline rather than fall to the name-model producer path. Conservative:
// anything not recognised as scan-under-filters returns false (decline).
func isScanFamilyLeg(op logical.LogicalOperator) bool {
	for {
		switch n := op.(type) {
		case *logical.LogicalScan:
			return true
		case *logical.LogicalFilter:
			op = n.Input
		default:
			return false
		}
	}
}

// existsLegBuildsPositional reports whether a projected-EXISTS fold leg is a
// bare all-INNER cluster of scan-family leaves. Such a leg is translated
// UN-ENCLOSED (AXIS 1) so its INNER box is born as a mergeable ordinal select;
// SelectMergeRule can then expose the flat `[ForEach×N, Existential]` form.
// RFC-190 routes that form through PartitionSelectRule's alias-aware
// decomposition and ordinary binary NLJ implementation; the former generalized
// the three-quantifier arm is retired. A scan leg is already positional
// regardless of enclosure (returns false — no box to un-enclose); an OUTER box
// or a wrapped join returns false (non-mergeable / out of INNER-first scope).
func existsLegBuildsPositional(op logical.LogicalOperator) bool {
	j, isJoin := op.(*logical.LogicalJoin)
	if !isJoin || j.Kind != logical.JoinInner {
		return false
	}
	return existsLegAllInnerScanFamily(j.Left) && existsLegAllInnerScanFamily(j.Right)
}

// existsLegAllInnerScanFamily is the recursion arm of existsLegBuildsPositional:
// a scan, or a bare INNER join recursively of such.
func existsLegAllInnerScanFamily(op logical.LogicalOperator) bool {
	switch o := op.(type) {
	case *logical.LogicalScan:
		return true
	case *logical.LogicalJoin:
		return o.Kind == logical.JoinInner &&
			existsLegAllInnerScanFamily(o.Left) && existsLegAllInnerScanFamily(o.Right)
	default:
		return false
	}
}

// buildExistentialJoinSelect folds a projection (resultValue) over a
// JOIN-in-FROM that carries projected-EXISTS subqueries into a single
// SelectExpression: ForEach(left), ForEach(right), and one Existential
// quantifier per subquery, with the join ON predicate and each subquery's
// correlation predicate threaded. Mirrors translateJoinWithExists but emits the
// folded projection as the result value instead of the join's anchored record,
// so the projected ExistsValue is evaluated by the FlatMap with the inner
// binding live (RFC-141 §8). INNER and LEFT-with-scan-legs reach here for the
// projected fold (the LEFT case emits a JoinLeftOuter select — the F2-LEFT
// arm); a LEFT with a non-scan (buried-box) leg, and RIGHT/FULL, are left
// unfolded and the §8 guard rejects them cleanly.

func (t *cascadesTranslator) buildExistentialJoinSelect(
	j *logical.LogicalJoin,
	f *logical.LogicalFilter,
	resultValue values.Value,
) expressions.RelationalExpression {
	if existentialJoinFoldDeclined(j, f) {
		return nil
	}
	if gathered, handled := t.buildExistentialGatheredSelect(j, f, resultValue); handled {
		return gathered
	}
	leftRef, rightRef, ok := t.translateExistentialJoinLegRefs(j)
	if !ok {
		return nil
	}
	// The fold's quantifiers and source aliases
	// carry the BINDING correlation (== the alias for every non-duplicate
	// leg; the parser-minted id for a later duplicate). The resolver emits
	// binding-qualified references for a duplicate leg (QOV(Q$DUPn).COL), and
	// every downstream consumer — the implementation arm's rebase, the NLJ
	// merged row's qualified LEG.COL keys, the hidden ORDER BY columns — keys
	// legs by these names: display-named [A, A] quantifiers left the second
	// leg's binding unbound and its columns served NULL. The name-model
	// merged row distinguishes duplicate legs exactly when the leg keys are
	// the distinct bindings.
	leftAlias := sourceBinding(j.Left)
	rightAlias := sourceBinding(j.Right)

	leftQ := expressions.NamedForEachQuantifier(
		values.NamedCorrelationIdentifier(leftAlias), leftRef,
	)
	rightQ := expressions.NamedForEachQuantifier(
		values.NamedCorrelationIdentifier(rightAlias), rightRef,
	)
	quantifiers := []expressions.Quantifier{leftQ, rightQ}

	var allPreds []predicates.QueryPredicate
	if j.OnPredicate != nil {
		if qp, ok := j.OnPredicate.(predicates.QueryPredicate); ok {
			allPreds = append(allPreds, qp)
		}
	}
	// A projected EXISTS with no WHERE carries no filter predicate, but defend
	// against a residual non-EXISTS predicate riding on the synthesized filter.
	allPreds = append(allPreds, splitNonExistsPredicates(f.Predicate)...)
	allPreds = append(allPreds, extractExistsPredicates(f.Predicate)...)

	// Every existential of the block is on the filter: an inner join's
	// ON-clause EXISTS was folded into the WHERE by the builder
	// (embedded/on_exists_fold.go), so a Select owning a marker always owns
	// its quantifier; CheckBuriedExistentialPredicate refuses a dangling one
	// (DanglingExistentialPredicateError) should a marker ever arrive alone.
	sourceAliases := []string{leftAlias, rightAlias}
	{
		for _, esq := range f.ExistsSubqueries {
			subRef := t.existsInputRef(esq)
			if subRef == nil {
				return nil
			}
			existQ := expressions.NamedExistentialQuantifier(esq.Alias, subRef)
			quantifiers = append(quantifiers, existQ)
			sourceAliases = append(sourceAliases, esq.Alias.Name())
		}
	}

	// F2-LEFT: a LEFT-outer FROM join folds as a JoinLeftOuter select
	// — RewriteOuterJoinRule dissolves the p×q box into INNER + a null-on-empty
	// q quantifier, and the executor builds the positional seed with q NULL-filled
	// on non-matching outer rows (the projected EXISTS then reads that NULL).
	foldJoinType := expressions.JoinInner
	if j.Kind == logical.JoinLeft {
		foldJoinType = expressions.JoinLeftOuter
	}
	return t.exactSelectWithJoinType(
		resultValue,
		quantifiers,
		allPreds,
		sourceAliases,
		foldJoinType,
	)
}

// existentialJoinFoldDeclined reports whether the join shape is left unfolded so
// the §8 guard rejects the projected EXISTS cleanly.
func existentialJoinFoldDeclined(j *logical.LogicalJoin, f *logical.LogicalFilter) bool {
	if j.Kind == logical.JoinFull || j.Kind == logical.JoinRight {
		// FULL: the existential semi-join cannot carry the FULL drain (never
		// rewritten, never merged). RIGHT: the fold's JoinType has no
		// JoinRightOuter — RIGHT needs the operand swap translateJoin does, a
		// booked follow-on. Both return nil → the §8 guard rejects the unfolded
		// projected EXISTS cleanly. LEFT DOES fold (the F2-LEFT arm): the box
		// dissolves to INNER + null-on-empty and the executor builds the positional
		// seed with the null-supplying leg NULL-filled — Java folds and answers it
		// (live-verified 4.12.11.0).
		return true
	}
	if j.Kind == logical.JoinLeft && (!isScanFamilyLeg(j.Left) || !isScanFamilyLeg(j.Right)) {
		// F2-LEFT is SCAN-leg scope only. A buried box
		// `(a JOIN b) LEFT JOIN c` — any non-scan preserved/null-supplying leg —
		// does not ordinalize — no ordinal path admits a non-scan leg here — so
		// folding it would fall through to a
		// name-model path with a null-extended name-keyed row: correct today
		// via the row's name-keyed Datum, but that path is slated for removal.
		// Decline (→ §8 → clean 0AF00) as a reach gap (Java answers it; Go rejects)
		// rather than mint a new name-model producer. INNER keeps its buried-box
		// behavior (name-keyed, no null-extension); the asymmetry is deliberate —
		// the LEFT null-extension is exactly what the ordinal seed must carry.
		return true
	}
	if j.Kind == logical.JoinLeft && f != nil && len(splitNonExistsPredicates(f.Predicate)) > 0 {
		// F2-LEFT is the NO-WHERE shape. A non-EXISTS WHERE predicate over
		// a LEFT fold would land in the JoinLeftOuter select's predicate list where the
		// NLJ treats it as an ON condition — null-extending non-matching rows instead
		// of FILTERING them: `... LEFT JOIN q ON q.qid = p.id WHERE p.v = 10` keeps
		// p.v = 20 null-extended (wrong rows; Java correctly returns only p.v = 10).
		// Java places the WHERE ABOVE the outer join; the fold cannot express that in a
		// single select yet, so decline (→ §8 → clean 0AF00) rather than yield wrong
		// rows. Booked follow-on: above-join WHERE placement for the LEFT fold. INNER
		// is unaffected — ON ≡ WHERE for an inner join, so the predicate filters.
		return true
	}
	return false
}

// buildExistentialGatheredSelect folds an INNER cluster of three or more legs
// into one flat select; handled is false when the join is not such a cluster.
func (t *cascadesTranslator) buildExistentialGatheredSelect(
	j *logical.LogicalJoin,
	f *logical.LogicalFilter,
	resultValue values.Value,
) (expressions.RelationalExpression, bool) {
	// RFC-190 190.1 direct-emit: an INNER cluster of ≥3 legs is dissolved into a
	// flat NAME-model [ForEach×N, Existential] select (QueryVisitor.java:429-434
	// port, alias-bound). PartitionSelectRule decomposes it by alias.
	if j.Kind == logical.JoinInner && f != nil {
		legs := t.gatherInnerClusterLegs(j)
		if len(legs) > 2 {
			ops := make([]logical.LogicalOperator, len(legs))
			for i, l := range legs {
				ops[i] = l.op
			}
			if mintedBindingLeg(ops...) != "" {
				return nil, true
			}
			prevEnc := t.inInnerCluster
			quants := make([]expressions.Quantifier, 0, len(legs)+len(f.ExistsSubqueries))
			srcAliases := make([]string, 0, len(legs)+len(f.ExistsSubqueries))
			for _, leg := range legs {
				t.inInnerCluster = true
				legRef := t.translateRef(leg.op)
				t.inInnerCluster = prevEnc
				if legRef == nil {
					return nil, true
				}
				quants = append(quants, expressions.NamedForEachQuantifier(
					values.NamedCorrelationIdentifier(leg.binding), legRef))
				srcAliases = append(srcAliases, leg.binding)
			}
			var preds []predicates.QueryPredicate
			preds = append(preds, t.gatherInnerClusterOnPredicates(j)...)
			preds = append(preds, splitNonExistsPredicates(f.Predicate)...)
			preds = append(preds, extractExistsPredicates(f.Predicate)...)
			for _, esq := range f.ExistsSubqueries {
				subRef := t.existsInputRef(esq)
				if subRef == nil {
					return nil, true
				}
				quants = append(quants, expressions.NamedExistentialQuantifier(esq.Alias, subRef))
				srcAliases = append(srcAliases, esq.Alias.Name())
			}
			return t.exactSelectWithAliases(resultValue, quants, preds, srcAliases), true
		}
	}
	return nil, false
}

// translateExistentialJoinLegRefs translates the fold's two legs under the
// enclosure the existential flatten needs, restoring it before returning.
func (t *cascadesTranslator) translateExistentialJoinLegRefs(j *logical.LogicalJoin) (*expressions.Reference, *expressions.Reference, bool) {
	// Same enclosure as translateJoinWithExists — the
	// existential flatten is a name-model parent; its ForEach legs are enclosed.
	// AXIS 1: a bare INNER gated-box fold leg is translated
	// UN-ENCLOSED so its box is born as a mergeable ordinal select; SelectMergeRule
	// flattens it into the fold, making the fold an N-way [ForEach×N, Existential]
	// select that PartitionSelectRule decomposes into ordinary binary NLJs while
	// preserving the live existential. A non-bare-INNER-box leg (scan, OUTER box,
	// wrapped) stays enclosed.
	prevEnclosure := t.inInnerCluster
	t.inInnerCluster = !existsLegBuildsPositional(j.Left)
	leftRef := t.translateRef(j.Left)
	if leftRef == nil {
		t.inInnerCluster = prevEnclosure
		return nil, nil, false
	}
	t.inInnerCluster = !existsLegBuildsPositional(j.Right)
	rightRef := t.translateRef(j.Right)
	t.inInnerCluster = prevEnclosure
	if rightRef == nil {
		return nil, nil, false
	}
	return leftRef, rightRef, true
}

// findExistsFilterUnderUnaryChain descends from a project's input through any
// intervening single-child unary operators (ORDER BY / LIMIT) to find a
// LogicalFilter that carries existential subqueries. It returns that filter and
// the chain of intervening operators ordered top-to-bottom (closest to the
// project first), or (nil, nil) when the input is not such a shape. Only Sort
// and Limit are treated as "transparent" intervening operators — a Project,
// Join, Aggregate, etc. between the outer project and the filter changes the
// row shape and is NOT folded through.
func findExistsFilterUnderUnaryChain(input logical.LogicalOperator) (*logical.LogicalFilter, []logical.LogicalOperator) {
	var chain []logical.LogicalOperator
	cur := input
	for {
		if f, ok := cur.(*logical.LogicalFilter); ok {
			if len(f.ExistsSubqueries) > 0 {
				return f, chain
			}
			return nil, nil
		}
		// Descend only through fold-transparent unary operators (Sort/Limit);
		// logical.FoldTransparentUnaryInput is the shared transparency set the
		// generator's existsFilterReachableForFold also consults.
		next, ok := logical.FoldTransparentUnaryInput(cur)
		if !ok {
			return nil, nil
		}
		chain = append(chain, cur)
		cur = next
	}
}

// projectionReferencesExistsSubquery reports whether any projected Value is (or
// contains) an ExistsValue — the structural signal that the projection must be
// folded into the existential SelectExpression's result value (RFC-141 Phase 2)
// so the boolean is computed with the inner existential binding live.
func projectionReferencesExistsSubquery(projected []values.Value) bool {
	for _, v := range projected {
		if v == nil {
			continue
		}
		found := false
		values.WalkValue(v, func(node values.Value) bool {
			if _, ok := node.(*values.ExistsValue); ok {
				found = true
				return false
			}
			return true
		})
		if found {
			return true
		}
	}
	return false
}

// splitNonExistsPredicates extracts conjuncts without existential consumers.
// Their complement is retained intact by extractExistsPredicates.
func splitNonExistsPredicates(pred predicates.QueryPredicate) []predicates.QueryPredicate {
	if pred == nil {
		return nil
	}
	if _, ok := predicates.IsExistentialPredicate(pred); ok {
		return nil
	}
	if _, ok := predicates.IsNotExistentialPredicate(pred); ok {
		return nil
	}
	if and, ok := pred.(*predicates.AndPredicate); ok {
		var result []predicates.QueryPredicate
		for _, sub := range and.SubPredicates {
			result = append(result, splitNonExistsPredicates(sub)...)
		}
		return result
	}
	if predicates.ContainsExistentialPredicate(pred) {
		return nil
	}
	return []predicates.QueryPredicate{pred}
}

// extractExistsPredicates retains whole conjuncts that consume an existential
// binding. OR siblings must remain together above FirstOrDefault.
func extractExistsPredicates(pred predicates.QueryPredicate) []predicates.QueryPredicate {
	if pred == nil {
		return nil
	}
	if _, ok := predicates.IsExistentialPredicate(pred); ok {
		return []predicates.QueryPredicate{pred}
	}
	if _, ok := predicates.IsNotExistentialPredicate(pred); ok {
		return []predicates.QueryPredicate{pred}
	}
	if and, ok := pred.(*predicates.AndPredicate); ok {
		var result []predicates.QueryPredicate
		for _, sub := range and.SubPredicates {
			result = append(result, extractExistsPredicates(sub)...)
		}
		return result
	}
	if predicates.ContainsExistentialPredicate(pred) {
		return []predicates.QueryPredicate{pred}
	}
	return nil
}

// existsInnerSafeToRename reports whether an existential subquery's plan has
// ONE well-defined source alias (sourceAlias(op)) that fully captures the
// plan's correlatable identity as seen from OUTSIDE — the shape for which
// rebasing esq.JoinPredicate's references to that alias, onto the unique
// existential alias, is safe. Returns false for a JOIN (a merged row keyed by
// SEVERAL leg aliases — one rebase target cannot capture them all) and a
// unbound or scope-only CTE. An explicitly bound, nonrecursive derived carrier
// exports one identity and is safe: only the separate JoinPredicate is rebased,
// never its definition. A LogicalFilter carrying
// its OWN nested ExistsSubqueries is safe to walk through: the rename only
// rewrites esq.JoinPredicate (a value tree entirely separate from esq.Plan),
// so it can never reach — and never needs to reach — a correlation buried
// INSIDE esq.Plan. That inner reference resolves in the nested plan's OWN
// re-translation (translateFilter's own sourceAlias(f.Input) call), which
// walks the SAME unchanged scan and so recomputes the SAME alias regardless
// of what the enclosing existential quantifier ends up named. Declining to
// rename here left esq.JoinPredicate referencing the plan's OLD internal
// alias while the enclosing quantifier is registered under esq.Alias — two
// different CorrelationIdentifiers — so the join predicate resolved against
// nothing the outer SelectExpression's row-eval context ever bound (a
// nested-EXISTS-with-its-own-correlation middle, e.g. `EXISTS (SELECT 1 FROM
// t WHERE t.c < outer.x AND EXISTS (SELECT 1 FROM u WHERE u.c < t.c))`, hit
// this: the middle correlation `t.c < outer.x` rode the plan's un-renamed
// scan alias, and nothing in the enclosing select bound it). Walks the
// single-child chain the same way sourceAlias does.
func existsInnerSafeToRename(op logical.LogicalOperator) bool {
	for cur := op; cur != nil; {
		switch o := cur.(type) {
		case *logical.LogicalInlineValues:
			return true
		case *logical.LogicalScan:
			return true
		case *logical.LogicalJoin:
			return false
		case *logical.LogicalCTE:
			// An explicit derived export owns one outward binding. Its Body
			// has a separate lexical scope and is not part of this rebase.
			return o.Binding != "" && !o.Recursive() && !o.PreserveMainSource
		case *logical.LogicalFilter:
			ch := o.Children()
			if len(ch) == 1 {
				cur = ch[0]
				continue
			}
			return false
		default:
			ch := cur.Children()
			if len(ch) == 1 {
				cur = ch[0]
				continue
			}
			return false
		}
	}
	return false
}
