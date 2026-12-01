// Portions derived from FoundationDB Record Layer (PlanContext.java,
// QueryPlan.java, RecordMetaData.java, LogicalOperator.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"context"

	"fdb.dev/internal/relational/exceptionutil"

	cascades "fdb.dev/internal/recordlayer/query/plan/cascades"
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/pkg/recordlayer"
)

// planSelect routes a SELECT statement through the Cascades pipeline.
func (g *Generator) planSelect(ctx context.Context, sel antlrgen.ISelectStatementContext) (query.Plan, error) {
	h := g.h
	q := sel.Query()
	if q == nil {
		return nil, api.NewError(api.ErrCodeUnsupportedQuery, "malformed SELECT statement")
	}

	// Explain-only mode: no FDB available, produce logical plan text only.
	// Used by NewExplainOnlyGenerator / NewExplainOnlyGeneratorWithSchema.
	// A stored-query warm-up has no FDB either, but plans for real.
	if sess := h.Session(); (sess == nil || sess.DB == nil) && !h.OfflineAllIndexesReadable() {
		return g.planSelectExplainOnly(sel, q)
	}

	// INFORMATION_SCHEMA queries go through a minimal, executor-free
	// system-table handler that serves the simple
	// `SELECT [*|cols] FROM INFORMATION_SCHEMA.X [WHERE] [ORDER BY] [LIMIT]`
	// shape directly off the catalog (no legacy embedded interpreter).
	// INFORMATION_SCHEMA is a Go-only extension Java rejects entirely, so this
	// path has no cross-engine reference; RFC-145 Phase 1 detached it from the
	// executor island so Phase 2 can delete the island.
	if referencesInformationSchema(q) {
		return &query.PlanFunc{
			ExecFn: func(execCtx context.Context) (query.Result, error) {
				rows, selErr := g.execSystemTableQuery(execCtx, sel, q)
				if selErr != nil {
					return query.Result{}, selErr
				}
				return query.Result{Rows: rows}, nil
			},
			UpdateFn: func() bool { return false },
			ExplainFn: func() string {
				md := h.CachedMetaData()
				if md != nil {
					if op, err := buildLogicalPlanForQueryWithTemplate(q, md, g.sessionTemplate()); err == nil && op != nil {
						return op.Explain("")
					}
				}
				if op := buildLogicalPlanForQuery(q); op != nil {
					return op.Explain("")
				}
				return explainStatement("SELECT", sel)
			},
		}, nil
	}

	if err := g.h.EnsureMetaData(ctx); err != nil {
		return nil, err
	}
	md := g.h.CachedMetaData()
	if md == nil {
		return nil, api.NewError(api.ErrCodeUnsupportedQuery,
			"no schema metadata available")
	}

	return g.planSelectCascades(ctx, q, md, true, statementOptionsFor(sel, g.h.Options()))
}

// planSelectExplainOnly produces a PlanFunc that renders a logical plan
// without touching FDB. Used by NewExplainOnlyGenerator and
// NewExplainOnlyGeneratorWithSchema for the plan-equivalence harness.
func (g *Generator) planSelectExplainOnly(sel antlrgen.ISelectStatementContext, q antlrgen.IQueryContext) (query.Plan, error) {
	h := g.h
	return &query.PlanFunc{
		// Explain-only mode renders the Cascades logical plan via ExplainFn and
		// is never executed: the plan-equivalence harness (plandiff) calls only
		// Plan().Explain(). The ExecFn is therefore dead — it formerly re-entered
		// the legacy embedded interpreter, which RFC-145 detached (Phase 1) and
		// deleted (Phase 2). This stub remains as the unreachable ExecFn.
		ExecFn: func(_ context.Context) (query.Result, error) {
			return query.Result{}, api.NewError(api.ErrCodeUnsupportedOperation,
				"explain-only generator does not execute queries")
		},
		UpdateFn: func() bool { return false },
		ExplainFn: func() string {
			md := h.CachedMetaData()
			if md != nil {
				if op, err := buildLogicalPlanForQueryWithTemplate(q, md, g.sessionTemplate()); err == nil && op != nil {
					return op.Explain("")
				}
			}
			if op := buildLogicalPlanForQuery(q); op != nil {
				return op.Explain("")
			}
			return explainStatement("SELECT", sel)
		},
	}, nil
}

// planSelectCascades runs the full Cascades pipeline for a query.
// logMetrics gates the per-query planning-metrics hook (RFC-034). The real
// query path passes true; the EXPLAIN re-entry from computeExplainText passes
// false so EXPLAIN does not emit a phantom planning event (Java's getPlan
// funnel does not fire for EXPLAIN-internal planning).
func (g *Generator) planSelectCascades(ctx context.Context, q antlrgen.IQueryContext, md *recordlayer.RecordMetaData, logMetrics bool, so statementOptions) (plan query.Plan, err error) {
	if err := exceptionutil.ContextCancellationError(ctx); err != nil {
		return nil, err
	}
	// The logging scope opens FIRST, before anything that can fail.
	//
	// PlanGenerationLogger's contract is ONE callback per Plan() call
	// (plan_logging.go:73-77), and a contract that holds only on the paths that
	// reach the end of the function is not a contract — an operator watching for
	// planning failures would see silence from exactly the failures worth
	// watching. The store open below is the first fallible step and it fails
	// CLOSED, so opening the scope after it would have made every one of those
	// failures invisible. planDML already orders it this way.
	//
	// Consequence, and it is the correct one: PlanningDuration now includes the
	// index-state store open. That open IS planning work — it decides which
	// indexes may back the plan — and excluding the dominant cost on this path
	// from the metric that exists to report planning cost would be the bug.
	//
	// Log the original whitespace-preserved SQL (canonicalTextOf), not
	// q.GetText() — the latter concatenates tokens without whitespace
	// ("SELECTid=1FROMorders"), which is useless to an operator. The plan-cache
	// key below is built off canonicalTextOf too, so both are injective.
	var ls *planLogScope
	if logMetrics {
		ls = g.beginPlanLog(ctx, canonicalTextOf(q))
		ls.setLogQuery(so.logQuery)
	}
	defer func() { ls.finish(err) }()

	popts, optsErr := g.selectPlannerOptions(ctx, md, so)
	if optsErr != nil {
		return nil, optsErr
	}
	// Plan-cache key parts: a VERBATIM schema+version+planner-options scope
	// (case-sensitive) and the token-rendered query text.
	bindings, releaseBindings, bindErr := normalizeQueryBindingsWith(q, md, g.programs, g.params)
	if bindErr != nil {
		return nil, bindErr
	}
	defer releaseBindings()
	planKey, cacheable := g.planCacheKey(md, popts, bindings.text)
	cacheTemplate := g.sessionTemplate()
	cache := g.cache
	if so.noCache || !cacheable {
		cache = nil
	}

	if cache != nil {
		if cached, ok := cache.lookup(cacheTemplate, planKey, bindings); ok {
			ls.setPlan(cached.plan)
			ls.setCache(PlanCacheHit)
			return g.cachedSelectPlan(q, md, so, bindings, cached), nil
		}
	}

	logicalOp, outputLabels, buildErr := g.buildSelectLogicalPlan(q, md)
	if buildErr != nil {
		return nil, buildErr
	}

	ref, scalarSubqueryPlans, translateErr := translateSelectToCascades(logicalOp, md)
	if translateErr != nil {
		return nil, translateErr
	}

	physPlan, scalarSubs, physErr := g.planSelectPhysical(ctx, md, popts, ref, scalarSubqueryPlans)
	if physErr != nil {
		return nil, physErr
	}
	if err := rejectAggregateInRowClause(q); err != nil {
		return nil, err
	}

	ls.setPlan(physPlan)
	// LIMIT/OFFSET queries are cacheable: the limit is now carried by the
	// RecordQueryLimitPlan operator inside the cached physical plan (RFC-128),
	// not applied post-execution, so the cached plan is complete.
	if cache != nil {
		ls.setCache(PlanCacheMiss)
		cache.store(cacheTemplate, planKey, bindings, &planCacheEntry{plan: physPlan, scalarSubs: scalarSubs, outputLabels: outputLabels})
	} else {
		ls.setCache(PlanCacheSkip)
	}
	return g.newSelectPlan(q, md, so, bindings, outputLabels, physPlan, scalarSubs), nil
}

// cachedSelectPlan wraps a plan-cache hit in the executable plan.
func (g *Generator) cachedSelectPlan(q antlrgen.IQueryContext, md *recordlayer.RecordMetaData, so statementOptions, bindings queryBindings, cached *planCacheEntry) *cascadesPlan {
	cachedPlan, cachedSubs, cachedLabels := cached.plan, cached.scalarSubs, cached.outputLabels
	return &cascadesPlan{
		Snapshot:         so.snapshot,
		Hooks:            g.h.ExecHooks(),
		MD:               md,
		PhysicalPlan:     cachedPlan,
		ExplainText:      cachedPlan.Explain(),
		ScalarSubqueries: cachedSubs,
		Constants:        bindings.constants,
		OutputLabels:     cachedLabels,
		SQL:              g.execLogSQL(q),
		// Dependencies are a function of the PLAN, so a cache hit derives
		// them from the cached plan rather than carrying anything in the
		// cache entry. A cached plan gets the same guarantee as a freshly
		// planned one, which is what the cache exists to be transparent
		// about.
		IndexDependencies: collectPlanIndexDependencies(md, cachedPlan, cachedSubs),
	}
}

// newSelectPlan wraps a freshly planned physical plan in the executable plan.
func (g *Generator) newSelectPlan(q antlrgen.IQueryContext, md *recordlayer.RecordMetaData, so statementOptions, bindings queryBindings, outputLabels []string, physPlan plans.RecordQueryPlan, scalarSubs []PlannedScalarSubquery) *cascadesPlan {
	return &cascadesPlan{
		Snapshot:         so.snapshot,
		Hooks:            g.h.ExecHooks(),
		MD:               md,
		PhysicalPlan:     physPlan,
		ExplainText:      physPlan.Explain(),
		ScalarSubqueries: scalarSubs,
		Constants:        bindings.constants,
		OutputLabels:     outputLabels,
		SQL:              g.execLogSQL(q),
		// The fourth argument is the PROOF-ONLY dependency set: indexes whose
		// metadata property licensed a transformation without the index being
		// scanned. It is nil because no rule currently produces one — the only
		// such proof this engine had, a secondary UNIQUE index licensing a
		// DISTINCT elision, is declined outright today
		// (rule_implement_distinct_final.go), and every other consumer of an
		// index property reads it FOR the index plan it is building, which the
		// leaf walk already collects. The seam is real and unit-tested rather
		// than notional: whoever lifts that decline records the proving index
		// here, and TestDistinctFinal_SecondaryUniqueIndexIsNeverAnEliminationProof
		// is what fails if they lift it without doing so.
		IndexDependencies: collectPlanIndexDependencies(md, physPlan, scalarSubs),
	}
}

// selectPlannerOptions derives the planner options for a SELECT, including the
// readable-index view from one index-state snapshot.
func (g *Generator) selectPlannerOptions(ctx context.Context, md *recordlayer.RecordMetaData, so statementOptions) (plannerOptions, error) {
	popts := plannerOptionsFrom(g.h.Options())
	// ONE index-state read serves both the readable-index VIEW and the plan's
	// index DEPENDENCIES, and it is taken before the cache key is built.
	//
	// The view decides which indexes may back a plan and is PART of the cache
	// key; Java keys its plan cache the same way (PlannerConfiguration carries
	// readableIndexes, QueryCacheKey carries the whole configuration —
	// QueryCacheKey.java:127,142). The dependencies are the indexes the finished
	// plan's correctness rests on, revalidated inside every execution
	// transaction; the cache key cannot do that job, because an auto-commit
	// statement's pages are separate transactions and the key is consulted once
	// per statement. See index_state_planning.go.
	//
	// One open, not two: the open is the dominant cost on this path
	// (TestFDB_ReadableIndexViewLatency measures ~1.28 ms of a 2.71 ms cached
	// point-lookup SELECT), and it must be one read anyway — the view decides
	// which indexes become candidates, and the dependencies are read off the
	// plan those candidates produce, so two reads could have the plan built
	// against one moment's states and its dependencies pinned to another's.
	//
	// Opening the store, rather than reading the index-state subspace directly,
	// is what makes the state the one checkVersion has already reconciled — see
	// fetchIndexStateSnapshot.
	indexStateSnapshot, stateErr := g.fetchIndexStateSnapshot(ctx, md)
	if stateErr != nil {
		return plannerOptions{}, stateErr
	}
	popts.config.ReadableIndexes = readableIndexesFrom(md, indexStateSnapshot)
	if g.h.OfflineAllIndexesReadable() {
		popts.config.ReadableIndexes = cascades.AllIndexesReadable()
	}
	// A cross-row uniqueness proof is a statement about an INSTANT, so it only
	// licenses anything when the WHOLE result comes from one read version.
	// fetchPage routes on exactly this condition: with an explicit transaction
	// every page joins it and shares its read version; without one each page
	// after the first runs its own auto-commit transaction at a fresh one (the
	// first may share the planning transaction's, statement_read.go), so a
	// value can move between pages and be emitted twice. See
	// PlannerConfiguration.SingleReadVersion.
	popts.config.SingleReadVersion = g.h.InTransaction()
	if so.rightDeep {
		popts.config.ShouldJoinRightDeep = true
	}
	return popts, nil
}

// buildSelectLogicalPlan builds the SELECT's logical plan and runs the
// pre-translation safety guards; outputLabels is its SQL publication contract.
func (g *Generator) buildSelectLogicalPlan(q antlrgen.IQueryContext, md *recordlayer.RecordMetaData) (logical.LogicalOperator, []string, error) {
	// A windowed aggregate (`SUM(v) OVER (PARTITION BY g)`) is not supported. The
	// aggregate planner ignores the OVER clause and computes a bare aggregate,
	// which silently returns WRONG results, so reject it up front — a true
	// front-end pre-pass (before building a soon-discarded logical plan). Detected
	// on the parse tree because the OVER clause is dropped during lowering, so the
	// logical plan provably cannot carry it (mirrors findAggregateInTree).
	if err := rejectWindowedAggregate(q); err != nil {
		return nil, nil, err
	}

	visitor := NewPlanVisitorWithTemplate(md, g.sessionTemplate())
	logicalOp, buildErr := visitor.VisitQuery(q)
	if buildErr == nil {
		buildErr = rejectArrayAggOrderBy(q)
	}
	if buildErr != nil {
		return nil, nil, buildErr
	}
	if logicalOp == nil {
		return nil, nil, api.NewError(api.ErrCodeUnsupportedQuery, plannerUnableToPlanMessage)
	}
	if fn := query.FindUnsupportedFunction(logicalOp); fn != "" {
		return nil, nil, api.NewError(api.ErrCodeUnsupportedQuery,
			"Unsupported operator "+fn)
	}

	if err := runFromResolutionPostPasses(logicalOp, g.sessionTemplate(), md, g.h.CachedMetaData()); err != nil {
		return nil, nil, err
	}
	outputLabels, labelErr := query.ExactLogicalOutputLabels(logicalOp, md, nil)
	if labelErr != nil {
		return nil, nil, api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"query has no exact output-label contract: %v", labelErr)
	}

	if msg := findDistinctAggregate(logicalOp); msg != "" {
		// Java rejects DISTINCT aggregates with UNSUPPORTED_QUERY (0AF00) in
		// ExpressionVisitor.visitAggregateWindowedFunction; match that SQLSTATE.
		return nil, nil, api.NewError(api.ErrCodeUnsupportedQuery, msg)
	}

	if msg := findFullOuterWithExists(logicalOp); msg != "" {
		return nil, nil, api.NewError(api.ErrCodeUnsupportedOperation, msg)
	}

	// RFC-141 §8 safety guard (logical half): a projected EXISTS in a shape the
	// fold cannot thread through (GROUP BY / aggregate / DISTINCT / UNION between
	// the projection and the existential filter) is dropped before translation —
	// the post-translation guard below cannot see a value that no longer exists,
	// so catch it here.
	if msg := findUnfoldableProjectedExists(logicalOp); msg != "" {
		return nil, nil, api.NewError(api.ErrCodeUnsupportedQuery, msg)
	}

	// Point-of-truth CTE alias arity over the WHOLE built tree — covers
	// unused CTEs (whose bodies the translator registers lazily and never
	// descends into) and CTEs nested inside another CTE's body.
	if arityErr := query.ValidateCTEAliasArities(logicalOp); arityErr != nil {
		return nil, nil, arityErr
	}
	return logicalOp, outputLabels, nil
}

// translateSelectToCascades translates the logical plan and runs the EXISTS
// safety guards over the translated reference.
func translateSelectToCascades(logicalOp logical.LogicalOperator, md *recordlayer.RecordMetaData) (*expressions.Reference, []query.ScalarSubqueryPlan, error) {
	ref, scalarSubqueryPlans, translateErr := query.TranslateToCascadesWithError(logicalOp, md)
	if translateErr != nil {
		// A translation error carrying a specific SQL error code (RFC-142:
		// AT-ordinality on a non-array source → WRONG_OBJECT_TYPE) takes
		// precedence over the generic "could not plan" so the user sees the
		// faithful diagnostic.
		return nil, nil, translateErr
	}
	if ref == nil {
		return nil, nil, api.NewError(api.ErrCodeUnsupportedQuery, plannerUnableToPlanMessage)
	}

	// RFC-141 §8 safety guard: a projected ExistsValue is correct ONLY when it is
	// folded into the result value of the SelectExpression that owns its
	// existential quantifier (evaluated by the FlatMap with the inner binding
	// live). If the fold's structural pattern-matching did NOT recognize the
	// query shape, the projected ExistsValue is left in a Map above the FlatMap
	// where its binding is dead — ExistsValue.Evaluate would silently return
	// false for every row. Reject such a plan cleanly rather than ship wrong rows.
	if existsErr := query.CheckProjectedExistsFolded(ref); existsErr != nil {
		return nil, nil, api.NewError(api.ErrCodeUnsupportedQuery, existsErr.Error())
	}

	// RFC-141 R4 convergence backstop (P1a): a WHERE existential
	// predicate buried under a wrapper the NLJ rule's IsExistentialPredicate /
	// IsNotExistentialPredicate routing does not recognize (`WHERE NOT (NOT
	// EXISTS(...))`, deeper AND/OR/NOT nesting) falls into the regular-predicate
	// bucket, where the empty FirstOrDefault inner's NULL default is never removed
	// and every outer row silently passes. Detect any such buried existential
	// structurally and reject cleanly rather than mis-evaluate it.
	if buriedErr := query.CheckBuriedExistentialPredicate(ref); buriedErr != nil {
		return nil, nil, api.NewError(api.ErrCodeUnsupportedQuery, buriedErr.Error())
	}
	return ref, scalarSubqueryPlans, nil
}

// planSelectPhysical plans the translated reference into its physical plan and
// plans the statement's scalar subqueries.
func (g *Generator) planSelectPhysical(ctx context.Context, md *recordlayer.RecordMetaData, popts plannerOptions, ref *expressions.Reference, scalarSubqueryPlans []query.ScalarSubqueryPlan) (plans.RecordQueryPlan, []PlannedScalarSubquery, error) {
	// COLLECTED statistics (RFC-236) take precedence when the connection opted in
	// and every gate passes; otherwise the legacy record-count-key source, which
	// is inert for SQL-created schemas since RFC-204 removed that key. Both are
	// best-effort and both degrade to the cost model's constant.
	stats, structurallyRefused := g.fetchCollectedStatistics(ctx, md, popts)
	if stats == nil && !structurallyRefused {
		// Only ABSENCE falls through to the legacy source. A structural refusal
		// is a statement about the SCHEMA, so no other count source is safe for
		// it either -- and the legacy path is live precisely for the hand-built
		// metadata that can declare synthetic types.
		stats = g.fetchTableStatistics(ctx, md)
	}
	planner := newCascadesPlanner(md, popts, cascades.BatchAExpressionRules(), stats)

	bestExpr, _, planErr := planner.PlanWithContext(ctx, ref)
	if planErr != nil {
		return nil, nil, translatePlannerError(planErr, plannerUnableToPlanMessage)
	}
	if bestExpr == nil {
		return nil, nil, api.NewError(api.ErrCodeUnsupportedQuery, plannerUnableToPlanMessage)
	}

	type planExtractor interface {
		GetRecordQueryPlan() plans.RecordQueryPlan
	}
	ph, ok := bestExpr.(planExtractor)
	if !ok {
		return nil, nil, api.NewError(api.ErrCodeUnsupportedQuery, plannerUnableToPlanMessage)
	}
	physPlan := ph.GetRecordQueryPlan()
	if physPlan == nil {
		return nil, nil, api.NewError(api.ErrCodeUnsupportedQuery, plannerUnableToPlanMessage)
	}
	// RFC-164 WS-2: structural plan invariants on the PRODUCTION path — a relink
	// that dropped a child fails loudly here rather than executing to wrong/zero
	// rows (the IN-LIMIT symptom).
	if err := cascades.ValidatePlanInvariants(physPlan); err != nil {
		return nil, nil, api.NewError(api.ErrCodeInternalError, "malformed query plan: "+err.Error())
	}
	// RFC-204 §4.5.1: bake one type repository into the plan's record
	// constructors. This is the plan-cache MISS path — the hit path above
	// returns the same plan pointer to concurrent executions, so this is the
	// only point at which stamping is not a data race.
	if err := plans.FinalizePlan(physPlan); err != nil {
		return nil, nil, api.NewError(api.ErrCodeInternalError, "result descriptor: "+err.Error())
	}
	// Plan scalar subqueries independently through the Cascades pipeline
	// (planScalarSubqueryPlans — the one planning path, shared with the
	// plan harness).
	scalarSubs, subErr := planScalarSubqueryPlans(ctx, scalarSubqueryPlans, md, stats, popts)
	if subErr != nil {
		return nil, nil, subErr
	}
	return physPlan, scalarSubs, nil
}

func findDistinctAggregate(op logical.LogicalOperator) string {
	if op == nil {
		return ""
	}
	if agg, ok := op.(*logical.LogicalAggregate); ok && agg.HasDistinctAggregate {
		return "DISTINCT aggregates are not supported"
	}
	for _, ch := range op.Children() {
		if msg := findDistinctAggregate(ch); msg != "" {
			return msg
		}
	}
	return ""
}

// findUnfoldableProjectedExists rejects a PROJECTED EXISTS (an ExistsValue in a
// SELECT-list value) in a query shape the RFC-141 fold cannot thread through, so
// the EXISTS would otherwise be silently dropped before translation (the
// post-translation §8 guard can't see a value that no longer exists). This is
// the logical-tree half of the safety guard.
//
// The fold (translateProject → findExistsFilterUnderUnaryChain) folds the
// projection into the existential SelectExpression only when the existential
// filter is reachable from the project's input through transparent unary
// operators — Sort / Limit — or sits directly over a JOIN in FROM. A GROUP BY /
// aggregate, DISTINCT, UNION, or a second Project between the projection and the
// existential filter changes the row shape and is NOT foldable; the projected
// ExistsValue cannot be evaluated with the existential binding live. Reject those
// cleanly with ErrCodeUnsupportedQuery (returned as a message) rather than
// returning constant-false rows.
func findUnfoldableProjectedExists(op logical.LogicalOperator) string {
	if op == nil {
		return ""
	}
	if proj, ok := op.(*logical.LogicalProject); ok && projectValuesReferenceExists(proj.ProjectedValues) {
		if !existsFilterReachableForFold(proj.Input) {
			return "projected EXISTS in this query shape is not yet supported"
		}
		// A projected EXISTS alongside a CORRELATED scalar subquery in the SAME
		// SELECT list (`SELECT id, EXISTS(...), (SELECT v FROM t2 WHERE t2.fk =
		// t1.id) FROM t1`) cannot be folded: the projected-EXISTS fold builds an
		// existential SelectExpression whose result value is the projection
		// RecordConstructor evaluated by the FlatMap, while the correlated-scalar
		// path (translateProjectWithCorrelatedScalar) builds a DIFFERENT structure
		// — a LEFT-OUTER join select over the outer row (the ordinal scalar seed)
		// with its own per-row LIMIT-peel. Composing
		// both into one SelectExpression is a 3-way quantifier nest the NLJ rule
		// does not implement (the multi-quantifier boundary the port rejects).
		// Without this check the fold's early return in translateProject bypasses
		// the correlated-scalar dispatch and the correlated ScalarSubqueryValue is
		// left unbound → that column silently reads NULL every row. Reject cleanly.
		// (Uncorrelated scalar subqueries DO compose — they are pre-evaluated and
		// collected before the fold's early return, so they are not rejected here.)
		if len(proj.CorrelatedScalarSubqueries) > 0 {
			return "projected EXISTS in this query shape is not yet supported"
		}
	}
	// A projected EXISTS that also appears as a GROUP BY key or an aggregate
	// operand lands in the LogicalAggregate's resolved Value trees, NOT the
	// project's — the aggregate never folds an existential, so the EXISTS would
	// be silently dropped. Reject.
	if agg, ok := op.(*logical.LogicalAggregate); ok {
		gkVals := make([]values.Value, len(agg.GroupKeys))
		for i, k := range agg.GroupKeys {
			gkVals[i] = k.Value
		}
		if projectValuesReferenceExists(gkVals) || projectValuesReferenceExists(agg.AggregateOperands) {
			return "projected EXISTS in this query shape is not yet supported"
		}
	}
	for _, ch := range op.Children() {
		if msg := findUnfoldableProjectedExists(ch); msg != "" {
			return msg
		}
	}
	return ""
}

// projectValuesReferenceExists reports whether any projected Value is (or
// contains) an ExistsValue — structurally, no text matching.
func projectValuesReferenceExists(vals []values.Value) bool {
	for _, v := range vals {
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

// existsFilterReachableForFold reports whether a LogicalFilter carrying
// existential subqueries is reachable from `input` through ONLY fold-transparent
// unary operators (Sort/Limit). It consults logical.FoldTransparentUnaryInput —
// the SAME shared transparency set the translator's findExistsFilterUnderUnaryChain
// folds through — so a shape this accepts is exactly a shape the translator folds,
// and the two can never silently diverge. Any other intervening operator (Project,
// Aggregate, Distinct, Union) means the projected EXISTS cannot be folded.
func existsFilterReachableForFold(input logical.LogicalOperator) bool {
	cur := input
	for {
		if f, ok := cur.(*logical.LogicalFilter); ok {
			return len(f.ExistsSubqueries) > 0
		}
		next, ok := logical.FoldTransparentUnaryInput(cur)
		if !ok {
			return false
		}
		cur = next
	}
}

// findFullOuterWithExists rejects FULL OUTER JOIN combined with an
// EXISTS / NOT EXISTS subquery in the same WHERE. The join+EXISTS
// flatten path (translateJoinWithExists) builds a semi-join shape that
// cannot carry the FULL-outer drain, so such a query would otherwise be
// silently mistranslated to an inner join. FULL OUTER is a Go-only query
// extension; Java's SQL layer has no outer joins at all.
func findFullOuterWithExists(op logical.LogicalOperator) string {
	if op == nil {
		return ""
	}
	if f, ok := op.(*logical.LogicalFilter); ok && len(f.ExistsSubqueries) > 0 {
		if j, ok := f.Input.(*logical.LogicalJoin); ok && j.Kind == logical.JoinFull {
			return "FULL OUTER JOIN combined with an EXISTS subquery is not supported"
		}
	}
	for _, ch := range op.Children() {
		if msg := findFullOuterWithExists(ch); msg != "" {
			return msg
		}
	}
	return ""
}
