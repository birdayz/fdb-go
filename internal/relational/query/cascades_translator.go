// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, FieldValue.java, NumericAggregationValue.java,
// and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package query

import (
	"strings"

	"fdb.dev/internal/recordlayer/query/plan/cascades"
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/pkg/recordlayer"
)

// ScalarSubqueryPlan pairs a correlation alias with a logical operator
// tree for a scalar subquery. Collected during translation and passed
// to the executor for pre-evaluation.
type ScalarSubqueryPlan struct {
	Alias values.CorrelationIdentifier
	Plan  logical.LogicalOperator
}

// TranslateToCascadesWithError converts a logical.LogicalOperator tree into a
// cascades RelationalExpression tree rooted in a Reference, returning any
// scalar subquery plans collected during translation plus an explicit error.
// The plans must be planned independently and pre-evaluated by the executor
// before running the main plan.
//
// md carries the record metadata used to source join-leg columns when building
// the source-anchored join result value (RFC-077 7.6). Pass nil only from
// metadata-free unit tests; without md, join legs are not derivable and joins
// are untranslatable.
// The scan leaf is NEVER typed from md (it stays Type.AnyRecord/UnknownType,
// matching Java — see RFC-077 v3 amendment); md is consulted only to enumerate
// a leg's columns for the anchored RecordConstructor.
//
// A non-nil error carries a specific SQL error code (e.g.
// ErrCodeWrongObjectType for AT-ordinality on a non-array source, RFC-142)
// that a bare nil ref (untranslatable → UNSUPPORTED_QUERY) cannot. The caller
// surfaces it verbatim instead of the generic "could not plan".
func TranslateToCascadesWithError(op logical.LogicalOperator, md *recordlayer.RecordMetaData) (*expressions.Reference, []ScalarSubqueryPlan, error) {
	return translateWithOwnedInputs(op, md, nil, translateQuery)
}

// TranslateSubqueryToCascades translates a subquery planned on its own (a
// scalar subquery, an EXISTS body): not a top level, so no sort is stated
// above it.
func TranslateSubqueryToCascades(op logical.LogicalOperator, md *recordlayer.RecordMetaData) (*expressions.Reference, []ScalarSubqueryPlan, error) {
	return translateWithOwnedInputs(op, md, nil, translateSubquery)
}

// TranslateIndexDefinitionToCascades translates an index definition's query.
// Java's QueryVisitor leaves an index definition's COUNT unadjusted
// (isForDdl), so its aggregate stays the index's aggregate.
func TranslateIndexDefinitionToCascades(op logical.LogicalOperator, md *recordlayer.RecordMetaData) (*expressions.Reference, []ScalarSubqueryPlan, error) {
	return translateWithOwnedInputs(op, md, nil, translateIndexDefinition)
}

// translation is what a translated operator tree is: a top-level query, an
// index definition (also top level), or a subquery.
type translation int

const (
	translateSubquery translation = iota
	translateQuery
	translateIndexDefinition
)

func translateWithOwnedInputs(op logical.LogicalOperator, md *recordlayer.RecordMetaData, owned map[logical.LogicalOperator]*logical.ExistsInput, mode translation) (*expressions.Reference, []ScalarSubqueryPlan, error) {
	logical.BindCTESources(op, logical.CTERegistry{})
	t := &cascadesTranslator{
		forDDL:          mode == translateIndexDefinition,
		ownedInputs:     owned,
		md:              md,
		cteScope:        logical.CTERegistry{},
		cteExprScope:    make(map[*logical.CTEProducer]expressions.RelationalExpression),
		cteColumnsScope: make(map[*logical.CTEProducer][]values.Field),
	}
	ref := t.translateRef(translateCtx{}, op)
	if ref != nil && t.translateErr == nil {
		bodies := t.scopeBodies()
		bound, err := readSiblingsThroughRows(ref, bodies)
		if err != nil {
			return nil, t.scalarSubqueries, api.NewErrorf(api.ErrCodeUnsupportedQuery,
				"a source buried in a join cannot be read through it: %v", err)
		}
		// Nothing downstream binds a buried source: a read that survived would
		// evaluate NULL at execution and drop or null-extend rows silently. The
		// RFC-141 guards name the unsupported EXISTS shapes among such reads.
		if violations := buriedReadViolations(bound, bodies); len(violations) > 0 {
			if existsErr := CheckProjectedExistsFolded(bound); existsErr != nil {
				return nil, t.scalarSubqueries, api.NewError(api.ErrCodeUnsupportedQuery, existsErr.Error())
			}
			if buriedErr := CheckBuriedExistentialPredicate(bound); buriedErr != nil {
				return nil, t.scalarSubqueries, api.NewError(api.ErrCodeUnsupportedQuery, buriedErr.Error())
			}
			return nil, t.scalarSubqueries, api.NewErrorf(api.ErrCodeInternalError,
				"translated graph reads a buried source: %s", strings.Join(violations, "; "))
		}
		ref = bound
		if mode != translateSubquery {
			if ref, err = t.topLevelSort(ref); err != nil {
				return nil, t.scalarSubqueries, err
			}
		}
	}
	return ref, t.scalarSubqueries, t.translateErr
}

// topLevelSort states the top of a query as Java's generateSelect does for
// the top level: the sort of its ORDER BY, or an unsorted sort over a top
// without one. Go's LIMIT, which Java's SQL lacks, stays above the sort.
func (t *cascadesTranslator) topLevelSort(ref *expressions.Reference) (*expressions.Reference, error) {
	top := ref.Get()
	if limit, ok := top.(*expressions.LogicalLimitExpression); ok {
		inner, err := t.topLevelSort(limit.GetInner().GetRangesOver())
		if err != nil {
			return nil, err
		}
		if inner == limit.GetInner().GetRangesOver() {
			return ref, nil
		}
		limited, err := limit.WithQuantifiers([]expressions.Quantifier{expressions.ForEachQuantifier(inner)})
		if err != nil {
			return nil, api.NewErrorf(api.ErrCodeUnsupportedQuery, "LIMIT over the query's sort: %v", err)
		}
		return expressions.InitialOf(limited), nil
	}
	if _, sorted := top.(*expressions.LogicalSortExpression); sorted {
		return ref, nil
	}
	if sel, ok := top.(*expressions.SelectExpression); ok && len(sel.GetQuantifiers()) == 1 {
		if sort, isSort := sel.GetQuantifiers()[0].GetRangesOver().Get().(*expressions.LogicalSortExpression); isSort && t.orderBySorts[sort] {
			return ref, nil
		}
	}
	switch top.(type) {
	case *expressions.FullUnorderedScanExpression, *expressions.LogicalTypeFilterExpression:
		// A bare table read (`SELECT * FROM t`) is still a query block: Java's
		// generateSelect states it as a Select returning its quantifier's row
		// under the sort, and the data-access rules match the index candidates
		// against that Select (`SELECT * FROM T1` reads ISCAN(I1 <,>) under
		// PREFER_INDEX). Without it the read only ever planned as the primary
		// scan.
		q := expressions.ForEachQuantifier(ref)
		row, err := q.RequireFlowedObjectValue()
		if err != nil {
			return nil, api.NewErrorf(api.ErrCodeUnsupportedQuery, "query has no exact result row: %v", err)
		}
		block, err := expressions.NewSelectExpression(row, []expressions.Quantifier{q}, nil)
		if err != nil {
			return nil, api.NewErrorf(api.ErrCodeUnsupportedQuery, "query block over a table read: %v", err)
		}
		ref = expressions.InitialOf(block)
	}
	sort, err := expressions.UnsortedLogicalSortExpression(expressions.ForEachQuantifier(ref))
	if err != nil {
		return nil, api.NewErrorf(api.ErrCodeUnsupportedQuery, "query has no exact result row: %v", err)
	}
	return expressions.InitialOf(sort), nil
}

type cascadesTranslator struct {
	md *recordlayer.RecordMetaData
	// orderBySorts are the sorts of blocks whose ORDER BY reads a column the
	// SELECT list drops: the block is a Select over the sort.
	orderBySorts map[*expressions.LogicalSortExpression]bool
	// forDDL translates an index definition, whose COUNT is not adjusted.
	forDDL       bool
	cteScope     logical.CTERegistry
	producerRefs map[*logical.CTEProducer]*expressions.Reference
	// recursiveProducerRows is the row a lowered recursive producer's shared
	// reference publishes to its consumers.
	recursiveProducerRows map[*logical.CTEProducer]*values.RecordType
	// ownedInputs are explicit retained edges of an existential composition,
	// not a translation cache. A child already lowered by its owner keeps its
	// Reference and exact layout when a containing EXISTS becomes a product.
	ownedInputs  map[logical.LogicalOperator]*logical.ExistsInput
	cteExprScope map[*logical.CTEProducer]expressions.RelationalExpression
	// cteColumnsScope holds the OUTPUT column schema of each pre-translated CTE
	// (recursive CTE / temp-table self-reference) registered in cteExprScope,
	// keyed by retained producer identity (RFC-077 7.6). cteExprScope stores an opaque
	// RelationalExpression whose column names legColumns cannot recover; this
	// parallel map records them so a CTE reference used as a JOIN LEG anchors
	// (FieldValue(QOV(cteAlias), col) per column). nil/absent entry → not
	// column-derivable → the leg cannot anchor (a join over it is untranslatable;
	// the opaque-merge fallback was retired in RFC-077 7.6).
	cteColumnsScope  map[*logical.CTEProducer][]values.Field
	scalarSubqueries []ScalarSubqueryPlan
	// translateErr records the FIRST translation error that carries a
	// specific SQL error code the bare nil-ref signal cannot (RFC-142:
	// AT-ordinality on a non-array source → ErrCodeWrongObjectType). Set once
	// (first writer wins) so the original cause surfaces; the caller reads it
	// when ref is nil and reports it instead of the generic "could not plan".
	translateErr error

	// unnestGatherBoxLegTypes records, per unnest-join node, the legTypes map
	// the gathered BOX-outer seed was built with (translateGatheredUnnestCluster's
	// non-INNER arm). The WHERE-merge arm consumes it: the seed⟺merge
	// ONE-AUTHORITY LAW — the conjunct must bake over the EXACT map the seed
	// used (the box-as-one-leg buried windows, bakeCorr = the $BOX quantifier),
	// never a re-derived map (gatedJoinLegTypes would decompose the box into
	// top-level legs keyed by aliases the gathered select does not bind). A
	// carried record is a reachability FACT where re-derivation is a
	// reachability argument.
	unnestGatherBoxLegTypes map[*logical.LogicalJoin]map[string]bakeLegType
	// enclosedGatherCache memoizes the flat select translateFilter's
	// enclosed-gather PROBE built, keyed by the ORIGINAL join root, so the
	// dispatch (translateEnclosedUnnestGather via translateJoin) consumes it
	// instead of translating the whole cluster a second time. Consume-once
	// (deleted on read): the probe runs immediately before the dispatch on
	// the same tree, and a stale entry surviving a decline elsewhere would be
	// a wrong-tree translation. This also closes the latent side-state
	// hazard both W5 impl reviews flagged: a discarded probe translation
	// re-runs translateRef per leg, which is pure ONLY while ordinalEligible
	// bars subquery-bearing legs (a scalar-subquery leg would double-append
	// t.scalarSubqueries — the translateUnnestJoin call-ordering hazard).
	enclosedGatherCache map[*logical.LogicalJoin]expressions.RelationalExpression
	// wedgeGate records the ordinal-wedge gate decision per translateJoin seed —
	// consumed by the ordinal seed, pinned by tests. Lazily initialized so
	// hand-built test translators need no constructor change.
	wedgeGate map[*logical.LogicalJoin]wedgeGateDecision
}

// translateCtx is the contextual state a translation inherits from its
// ancestors, passed by value down the translate call graph. A callee that must
// see a changed field receives a modified copy (the with* methods); the caller's
// own ctx, and every sibling and later call, keeps the original — there is no
// save/restore, so an early return can never leak a stale field. Accumulated
// state (caches, collected subqueries, the first error) stays on the translator.
type translateCtx struct {
	// inInnerCluster is the enclosure flag: true while
	// translating a subtree whose selects merge (post-flattening) into an
	// enclosing name-model select — inner-join legs and the existential/unnest
	// flatten legs. A join translated under the flag is a leg of a bigger
	// cluster and stays name-model (ordinalWedgeGate). The flag is PRESERVED
	// through transparent translations (filter/project/CTE-body inlining —
	// SelectMergeRule merges through their selects) and RESET at opaque
	// boundaries (translateOp entry: aggregate/distinct/sort/limit/union/DML;
	// translateJoin: outer-join legs). Safety direction: a missed reset leaves
	// the flag true → the nested join under-gates to the name model — never
	// the reverse.
	inInnerCluster bool
	// existsFoldHasChain is set while translateProjectOverExistsFilter folds a
	// projection whose chain carries intervening Sort/Limit operators. It is a
	// DEFENSE-IN-DEPTH TRIPWIRE, currently UNREACHABLE at its sole consult site
	// (the B1 arm): the translateProject gate only widens the fold for UN-chained
	// shapes (its `len(chain) == 0` condition is the LIVE ORDER BY/LIMIT
	// scope-out), and a chained fold implies a projected EXISTS, which the arm
	// declines before consulting this flag. It guards a FUTURE gate widening:
	// a chained fold reaching the wrap would re-apply the sort/cleanup above it
	// with unrebased leg-qualified emissions — resolvable over a name-model
	// output row, unbound (silent NULL) over the wrap's positional output.
	existsFoldHasChain bool
	// underAggregate is set while lowering the INPUT of a GROUP BY / aggregate
	// (translateAggregate). A gathered multi-source unnest's grouped element / leg
	// reference used to group every row under NULL (`SELECT EL, COUNT(*) FROM a, a.arr
	// AS EL, b GROUP BY EL`) because the flat positional seed had no name key for it.
	// The gather now UN-COLLAPSES: translateGatheredUnnestCluster returns the RAW
	// per-leg seed and translateAggregate POSITIONALLY BAKES the group keys / operands
	// over it — leg columns via OrdinalSeedLegWindows, the element by its rc slot
	// (fieldValueReferencesInner) — so the grouped read resolves by ordinal, no
	// name-keyed wrap. This flag is only what marks the input as an aggregate INPUT
	// (so the bake site knows to look); the wrap it once gated is deleted.
	underAggregate bool
	// unnestUnderExistential is set while lowering a lateral unnest that is the
	// OUTER of an EXISTS composition (translateUnnestExistsFilter). This class
	// ordinalizes: the ordinal-seed gate is taken when the outer
	// is a SINGLE ALIAS (unnestExistsSeedSafe), and the EXISTS correlation rebases
	// on ONE layout authority (translateUnnestExistsFilter) — the translator
	// pre-bakes when the seed has no executor windows (mixed/AT-only), else the
	// executor's below-FOD window branch owns it (fully-baked AS+AT). A MULTI-ALIAS
	// outer (a merge-opaque FULL OUTER box) still stays name-model: the ordinal
	// rebase cannot disambiguate two aliases' same-named columns. The flag is what
	// unnestExistsSeedSafe keys the single-alias restriction on. Preserved across
	// the unnest lowering only; reset at every other seed by the translator's
	// normal flow.
	unnestUnderExistential bool
	// unnestExistentialGatherOK admits the under-EXISTS unnest to the GATHERED
	// ordinal cluster (the multi-alias box path) instead of the name-model
	// binary seed. Computed PRE-translation, metadata-only in
	// translateUnnestExistsFilter (a decline is never poisoned by translation
	// side state), and read only by the gathered-cluster admission check in
	// translateUnnestJoin. Admission: a
	// non-INNER box left with Kind ∈ {LEFT,RIGHT} at verdict ∈ {None,Bakeable}
	// or Kind==FULL at Bakeable only (FULL+None rides the certified binary
	// seed); single esq for LEFT/RIGHT/FULL boxes (a multi-esq box wrap strands, so
	// it stays name-model), any esq count for the INNER cluster; no inner/outer scope
	// collision; the esq a simple
	// leg-correlation (buried-outer-only and whole-row-read esq shapes decline
	// to name-model — they keep today's rows, never a loud plan failure). Reset
	// after the unnest lowering like unnestUnderExistential.
	unnestExistentialGatherOK bool
	// unnestExistsScopeCollision forces the under-EXISTS unnest to the ANCHORED
	// (name-model) seed when an EXISTS inner subquery's plan carries a source
	// alias equal to an outer FROM leg's. Since the collision mint
	// (buildCorrelatedExists), a SINGLE-TABLE catalog inner is born under a
	// unique correlation, so it can never trip this — the flag now fires only
	// for the UNMINTED inner shapes (multi-source and CTE inners, which keep
	// their SQL names). Those route by source-alias name keys the rename never
	// touches, so a colliding name would be served from the wrong scope at the
	// merged row; declining to name-model is the conservative floor until
	// mint-per-leg lands (booked). Scoped like unnestUnderExistential.
	unnestExistsScopeCollision bool
	// unnestBoxLegConjunct is the three-state verdict for a WHERE conjunct
	// referencing a MULTI-ALIAS box leg under a lateral unnest (`(a LEFT b),
	// a.arr AS x WHERE a.col = V`): boxConjNone (no such conjunct),
	// boxConjBakeable (a NON-EXISTS conjunct whose every box-leg reference
	// resolves in the box seed's buried windows — the gathered ordinal path
	// ADMITS the shape and the WHERE-merge arm bakes the conjunct over the
	// gather's RECORDED legTypes), or boxConjUnbakeable (an EXISTS-path
	// conjunct, a subquery-carrying conjunct, or an unresolvable reference —
	// the gather declines and the shape keeps the name-model plan, correct via
	// qualified keys). Bakeability is computed PRE-translation (metadata-only)
	// so a decline is never poisoned by translation side state. Set by the
	// non-EXISTS filter-over-unnest merge and the EXISTS path
	// (translateUnnestExistsFilter — always Unbakeable this slice); read by the
	// gather's box arm (Unbakeable-only decline) and unnestExistsSeedSafe
	// (any non-None state declines the BINARY seed — it has no merge window
	// for the conjunct in either verdict). Scoped like unnestUnderExistential.
	unnestBoxLegConjunct boxConjVerdict
}

func (c translateCtx) withInnerCluster(v bool) translateCtx {
	c.inInnerCluster = v
	return c
}

func (c translateCtx) withExistsFoldHasChain(v bool) translateCtx {
	c.existsFoldHasChain = v
	return c
}

func (c translateCtx) withUnderAggregate(v bool) translateCtx {
	c.underAggregate = v
	return c
}

func (c translateCtx) withUnnestExistentialGatherOK(v bool) translateCtx {
	c.unnestExistentialGatherOK = v
	return c
}

func (c translateCtx) withUnnestUnderExistential(v bool) translateCtx {
	c.unnestUnderExistential = v
	return c
}

func (c translateCtx) withUnnestExistsScopeCollision(v bool) translateCtx {
	c.unnestExistsScopeCollision = v
	return c
}

func (c translateCtx) withUnnestBoxLegConjunct(v boxConjVerdict) translateCtx {
	c.unnestBoxLegConjunct = v
	return c
}

// setTranslateErr records a translation error (first writer wins) so a
// specific SQL error code survives to the caller. RFC-142.
func (t *cascadesTranslator) setTranslateErr(err error) {
	if t.translateErr == nil {
		t.translateErr = err
	}
}

// scopeBodies is every derived-table and CTE body translated so far; a body is
// translated before any block reading it.
func (t *cascadesTranslator) scopeBodies() scopeBodies {
	bodies := scopeBodies{}
	for _, ref := range t.producerRefs {
		for _, member := range ref.AllMembers() {
			bodies[member] = true
		}
	}
	return bodies
}

func (t *cascadesTranslator) translateRef(tc translateCtx, op logical.LogicalOperator) *expressions.Reference {
	if input := t.ownedInputs[op]; input != nil && input.Reference() != nil {
		for _, scalar := range input.Scalars() {
			t.scalarSubqueries = append(t.scalarSubqueries, ScalarSubqueryPlan{Alias: scalar.Alias, Plan: scalar.Plan})
		}
		return input.Reference()
	}
	expr := t.translateOp(tc, op)
	if expr == nil {
		return nil
	}
	if scan, ok := op.(*logical.LogicalScan); ok {
		if ref := t.producerRefs[scan.Source.Producer()]; ref != nil {
			return ref
		}
	}
	return expressions.InitialOf(expr)
}

// translateSubqueryRef translates an EXISTS-subquery plan. An existential
// quantifier's child select is NEVER merged into its parent
// (SelectMergeRule only targets ForEach quantifiers), so the subquery roots a
// FRESH cluster regardless of where the enclosing select sits — a 2-way join
// inside an EXISTS gates on its own arity, not the outer enclosure.
func (t *cascadesTranslator) translateSubqueryRef(tc translateCtx, op logical.LogicalOperator) *expressions.Reference {
	return t.translateRef(tc.withInnerCluster(false), op)
}

func (t *cascadesTranslator) translateOp(tc translateCtx, op logical.LogicalOperator) expressions.RelationalExpression {
	if op == nil {
		return nil
	}
	// Opaque boundaries cut inner-join-cluster enclosure —
	// they lower to non-SelectExpression boxes SelectMergeRule cannot merge
	// through, so a join beneath them roots its OWN cluster (fresh gate walk).
	// Transparent ops (scan/filter/project/CTE) and joins (which manage their
	// legs' enclosure themselves) preserve the flag. Missing a type here fails
	// SAFE: the nested join stays "enclosed" → name model.
	switch op.(type) {
	case *logical.LogicalAggregate, *logical.LogicalDistinct, *logical.LogicalSort,
		*logical.LogicalLimit, *logical.LogicalUnion,
		*logical.LogicalInsert, *logical.LogicalUpdate, *logical.LogicalDelete:
		tc = tc.withInnerCluster(false)
	}
	switch o := op.(type) {
	case *logical.LogicalSingleton:
		return t.translateSingleton()
	case *logical.LogicalInlineValues:
		return t.translateInlineValues(o)
	case *logical.LogicalScan:
		return t.translateScan(tc, o)
	case *logical.LogicalUnnest:
		return t.translateCorrelatedPrimaryUnnest(o)
	case *logical.LogicalFilter:
		return t.translateFilter(tc, o)
	case *logical.LogicalLimit:
		// (helper below threads o.LimitValue for parameterized RFC-156 rank caps)
		// Every LIMIT — top-level and nested alike — is translated to a
		// LogicalLimitExpression (→ RecordQueryLimitPlan) so it is applied
		// at its correct pipeline position by the operator. There is no
		// post-execution hoist anymore (see RFC-128): a nested LIMIT under
		// a Filter/Sort/Join inside a derived table must NOT be lifted to
		// the top-level pagination, which produced wrong rows. This mirrors
		// the correlated-scalar path (translateProjectWithCorrelatedScalar),
		// which already peels the inner LIMIT and re-emits it here.
		innerRef := t.translateRef(tc, o.Input)
		if innerRef == nil {
			return nil
		}
		limitQ := t.namedQuantifier(sourceBinding(o.Input), innerRef)
		limitExpr, err := newLimitExprFromLogical(o, limitQ)
		if err != nil {
			t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
				"LIMIT input has no exact flowed row: %v", err))
			return nil
		}
		return limitExpr
	case *logical.LogicalUnion:
		return t.translateUnion(tc, o)
	case *logical.LogicalSort:
		return t.translateSort(tc, o)
	case *logical.LogicalProject:
		return t.translateProject(tc, o)
	case *logical.LogicalJoin:
		return t.translateJoin(tc, o)
	case *logical.LogicalAggregate:
		return t.translateAggregate(tc, o)
	case *logical.LogicalDistinct:
		return t.translateDistinct(tc, o)
	case *logical.LogicalCTE:
		return t.translateCTE(tc, o)
	case *logical.LogicalInsert:
		return t.translateInsert(tc, o)
	case *logical.LogicalUpdate:
		return t.translateUpdate(tc, o)
	case *logical.LogicalDelete:
		return t.translateDelete(tc, o)
	default:
		return nil
	}
}

// foldKnownExists substitutes exact cardinality-derived EXISTS results in a
// filter's top-level AND conjuncts. KnownTruth describes EXISTS itself; a
// NOT-EXISTS marker receives the boolean inverse. TRUE conjuncts disappear and
// FALSE absorbs the entire AND. The corresponding subquery plan is removed, so
// neither correlation routing nor execution can perturb the constant result.
//
// Boolean consumers are folded recursively without splitting disjunctions.
func (t *cascadesTranslator) foldKnownExists(f *logical.LogicalFilter) *logical.LogicalFilter {
	if f == nil || f.Predicate == nil || len(f.ExistsSubqueries) == 0 {
		return f
	}
	known := make(map[values.CorrelationIdentifier]predicates.TriBool)
	for _, esq := range f.ExistsSubqueries {
		if esq.KnownTruth != nil {
			known[esq.Alias] = esq.KnownTruth
		}
	}
	if len(known) == 0 {
		return f
	}

	foldedAliases := make(map[values.CorrelationIdentifier]struct{})
	var fold func(predicates.QueryPredicate) predicates.QueryPredicate
	fold = func(p predicates.QueryPredicate) predicates.QueryPredicate {
		if alias, ok := predicates.IsExistentialPredicate(p); ok {
			if truth, known := known[alias]; known {
				foldedAliases[alias] = struct{}{}
				return predicates.NewConstantPredicate(truth)
			}
		}
		switch p := p.(type) {
		case *predicates.AndPredicate:
			copy := *p
			copy.SubPredicates = make([]predicates.QueryPredicate, len(p.SubPredicates))
			for i, child := range p.SubPredicates {
				copy.SubPredicates[i] = fold(child)
			}
			return &copy
		case *predicates.OrPredicate:
			copy := *p
			copy.SubPredicates = make([]predicates.QueryPredicate, len(p.SubPredicates))
			for i, child := range p.SubPredicates {
				copy.SubPredicates[i] = fold(child)
			}
			return &copy
		case *predicates.NotPredicate:
			copy := *p
			copy.Child = fold(p.Child)
			return &copy
		default:
			return p
		}
	}
	rewritten := fold(f.Predicate)
	if len(foldedAliases) == 0 {
		return f
	}
	rewritten, err := cascades.Simplify(rewritten, cascades.TranslatorConstantPredicateRules())
	if err != nil {
		t.setTranslateErr(err)
		return f
	}
	remaining := predicates.GetCorrelatedToOfPredicate(rewritten)
	f2 := *f
	f2.Predicate = rewritten
	f2.ExistsSubqueries = nil
	for _, esq := range f.ExistsSubqueries {
		_, folded := foldedAliases[esq.Alias]
		_, stillUsed := remaining[esq.Alias]
		if !predicates.IsContradiction(rewritten) && (!folded || stillUsed) {
			f2.ExistsSubqueries = append(f2.ExistsSubqueries, esq)
		}
	}
	return &f2
}

func hasKnownExistsTruth(subqueries []logical.ExistsSubquery) bool {
	for _, esq := range subqueries {
		if esq.KnownTruth != nil {
			return true
		}
	}
	return false
}

func (t *cascadesTranslator) namedQuantifier(alias string, ref *expressions.Reference) expressions.Quantifier {
	if alias != "" {
		return expressions.NamedForEachQuantifier(
			values.NamedCorrelationIdentifier(alias), ref,
		)
	}
	return expressions.ForEachQuantifier(ref)
}

// A statement-pool reference stands for a literal, so it reads no column.
func isPoolReference(v values.Value) bool {
	_, ok := v.(*values.ConstantObjectValue)
	return ok
}
