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
	"errors"

	"fdb.dev/internal/relational/exceptionutil"

	"fdb.dev/internal/unicode15"

	"github.com/antlr4-go/antlr/v4"

	cascades "fdb.dev/internal/recordlayer/query/plan/cascades"
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/plans"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/pkg/recordlayer"
)

// updateHasDefaultAssignment reports whether an UPDATE has a `SET col = DEFAULT`
// assignment. The grammar is `updatedElement : fullColumnName '=' (expression | DEFAULT)`,
// so the DEFAULT alternative is detected via the DEFAULT() terminal.
func updateHasDefaultAssignment(upd antlrgen.IUpdateStatementContext) bool {
	if upd == nil {
		return false
	}
	for _, el := range upd.AllUpdatedElement() {
		if el != nil && el.DEFAULT() != nil {
			return true
		}
	}
	return false
}

// updateHasSubqueryAssignment reports whether any UPDATE ... SET RHS contains
// a query-bearing form: the scalar atom `(SELECT ...)`, its sibling atom
// `EXISTS(SELECT ...)`, or an `IN (SELECT ...)` list carrying a query body —
// three DISTINCT grammar contexts, each probed writing its literal text.
// Subqueries in SET are unsupported, and without this guard the builder
// treated the RHS as a plain expression whose CANONICAL TEXT became the
// written string value (silent data corruption, review probes; identical on
// master). Java's ExpressionVisitor has no subquery arm for the SET RHS
// either, so per the conformance principle the shape gets a CLEAN error,
// never a corrupt write. Contains-anywhere by design: the corruption
// mechanism is whole-RHS text canonicalization, so a subquery nested in
// CASE/arithmetic in SET hits the identical path. A plain value-list IN
// (`IN (1,2,3)`, no query body) passes through untouched.
func updateHasSubqueryAssignment(upd antlrgen.IUpdateStatementContext) bool {
	if upd == nil {
		return false
	}
	var containsSubquery func(t antlr.Tree) bool
	containsSubquery = func(t antlr.Tree) bool {
		if t == nil {
			return false
		}
		switch n := t.(type) {
		case *antlrgen.SubqueryExpressionAtomContext, *antlrgen.ExistsExpressionAtomContext:
			return true
		case *antlrgen.InListContext:
			if n.QueryExpressionBody() != nil {
				return true
			}
		}
		for i := 0; i < t.GetChildCount(); i++ {
			if containsSubquery(t.GetChild(i)) {
				return true
			}
		}
		return false
	}
	for _, el := range upd.AllUpdatedElement() {
		if el != nil && el.Expression() != nil && containsSubquery(el.Expression()) {
			return true
		}
	}
	return false
}

func (g *Generator) planDML(ctx context.Context, dml antlrgen.IDmlStatementContext) (plan query.Plan, err error) {
	if err := exceptionutil.ContextCancellationError(ctx); err != nil {
		return nil, err
	}
	h := g.h

	if err := rejectUnsupportedDMLShapes(dml); err != nil {
		return nil, err
	}

	// Explain-only mode: no FDB available, produce logical plan text only.
	// No planning happens here, so it is outside the metrics funnel.
	if sess := h.Session(); sess == nil || sess.DB == nil {
		return g.planDMLExplainOnly(dml)
	}

	// UPDATE and DELETE plans are cached as SELECT plans are; INSERT plans are
	// not (Java's PlanGenerator.shouldNotCache: an INSERT's plan carries its
	// rows). Log the original whitespace-preserved SQL (see planSelectCascades).
	so := statementOptionsFor(dml, h.Options())
	ls := g.beginPlanLog(ctx, canonicalTextOf(dml))
	if ls != nil {
		ls.setLogQuery(so.logQuery)
	}
	defer func() { ls.finish(err) }()

	if err := h.EnsureMetaData(ctx); err != nil {
		return nil, err
	}
	md := h.CachedMetaData()
	if md == nil {
		return nil, api.NewError(api.ErrCodeUnsupportedQuery, "no schema metadata available")
	}

	// DML … OPTIONS (DRY RUN): preview the would-be-affected rows without committing.
	// Java honors it — AstNormalizer.visitQueryOptions → Options.DRY_RUN →
	// ExecuteProperties.setDryRun (QueryPlan.java:435) → the DML plans branch to
	// dryRunSave/DeleteRecordAsync. The flag is the statement's typed OPTIONS clause
	// merged with the connection's DRY_RUN (Java's PlanGenerator merge, :170), decided
	// here per statement (it is not part of a cached plan) and carried on the cascadesPlan →
	// PaginatingRows.dryRun → ExecuteProperties.DryRun, where executeInsert/Update/Delete
	// branch onto the store DryRun* primitives. A connection DRY_RUN set through SetOption
	// lasts one pool borrow: ResetSession restores the connector's options, so the next
	// borrower's plain DML never silently no-ops. NOCACHE/LOG
	// QUERY remain accepted-and-ignored hints. Detection walks the whole DML subtree so the
	// INSERT…SELECT spelling — whose OPTIONS the grammar attaches to the inner SELECT, not
	// insertStatement.queryOptions — cannot silently bypass DRY RUN and commit.
	dryRun := so.dryRun
	bindings, releaseBindings, bindErr := g.dmlQueryBindings(dml, md)
	if bindErr != nil {
		return nil, bindErr
	}
	if releaseBindings != nil {
		defer releaseBindings()
	}

	lowered, lowerErr := g.lowerDML(dml, md)
	if lowerErr != nil {
		return nil, lowerErr
	}

	popts, optsErr := g.dmlPlannerOptions(ctx, md)
	if optsErr != nil {
		return nil, optsErr
	}

	// The plan cache, keyed as a SELECT's is. The statement's checks above
	// ran, and its RETURNING labels and explain come from the logical plan,
	// so a hit supplies only the physical plan and its scalar subqueries.
	planKey, cacheable := g.planCacheKey(md, popts, bindings.text)
	var cache QueryPlanCache
	if dml.InsertStatement() == nil && !so.noCache && cacheable {
		cache = g.cache
	}
	cacheTemplate := g.sessionTemplate()
	newDMLPlan := func(physPlan plans.RecordQueryPlan, subs []PlannedScalarSubquery) *cascadesPlan {
		ls.setPlan(physPlan)
		return g.newDMLCascadesPlan(md, dml, lowered, bindings, dryRun, physPlan, subs)
	}
	if cache != nil {
		if cached, ok := cache.lookup(cacheTemplate, planKey, bindings); ok {
			ls.setCache(PlanCacheHit)
			return newDMLPlan(cached.plan, cached.scalarSubs), nil
		}
	}

	physPlan, dmlScalarSubs, physErr := g.planDMLPhysical(ctx, md, popts, lowered)
	if physErr != nil {
		return nil, physErr
	}
	if err := rejectAggregateInRowClause(dml); err != nil {
		return nil, err
	}

	if cache != nil {
		ls.setCache(PlanCacheMiss)
		cache.store(cacheTemplate, planKey, bindings, &planCacheEntry{plan: physPlan, scalarSubs: dmlScalarSubs})
	} else {
		ls.setCache(PlanCacheSkip)
	}
	return newDMLPlan(physPlan, dmlScalarSubs), nil
}

// rejectUnsupportedDMLShapes runs the parse-tree rejections every DML planning
// surface shares, before any planning state exists.
func rejectUnsupportedDMLShapes(dml antlrgen.IDmlStatementContext) error {
	// Keep DML on the same pre-lowering correctness boundary as SELECT.
	// Aggregate lowering discards OVER, so allowing a windowed aggregate through
	// an EXISTS in DELETE/UPDATE would make the correlated fallback test raw-row
	// existence instead of the query's aggregate/window cardinality. Reject the
	// unsupported construct while its parse-tree distinction is still present.
	// This runs before the explain-only split so every DML planning surface has
	// identical correct-or-loud semantics.
	if err := rejectWindowedAggregate(dml); err != nil {
		return err
	}
	return rejectArrayAggOrderBy(dml)
}

// dmlQueryBindings normalizes a DML statement's literals; an INSERT keeps its
// plain text bindings (its plan is never cached and carries its rows).
func (g *Generator) dmlQueryBindings(dml antlrgen.IDmlStatementContext, md *recordlayer.RecordMetaData) (queryBindings, func(), error) {
	bindings := queryBindings{text: planCacheText(dml)}
	if dml.InsertStatement() != nil {
		if sharesStream(g.params, dml.GetStart()) {
			bindings.table = g.params
		}
		return bindings, nil, nil
	}
	return normalizeQueryBindingsWith(dml, md, g.programs, g.params)
}

// newDMLCascadesPlan wraps a DML's physical plan and scalar subqueries in the
// executable plan, whether freshly planned or served from the plan cache.
func (g *Generator) newDMLCascadesPlan(md *recordlayer.RecordMetaData, dml antlrgen.IDmlStatementContext, lowered loweredDML, bindings queryBindings, dryRun bool, physPlan plans.RecordQueryPlan, subs []PlannedScalarSubquery) *cascadesPlan {
	return &cascadesPlan{
		Hooks:            g.h.ExecHooks(),
		MD:               md,
		PhysicalPlan:     physPlan,
		ExplainText:      lowered.logicalOp.Explain(""),
		ScalarSubqueries: subs,
		Constants:        bindings.constants,
		SQL:              g.execLogSQL(dml),

		IndexDependencies: collectPlanIndexDependencies(md, physPlan, subs),
		DryRun:            dryRun,
		OutputLabels:      lowered.outputLabels,
	}
}

// loweredDML is a DML statement after logical lowering and Cascades translation.
type loweredDML struct {
	logicalOp           logical.LogicalOperator
	outputLabels        []string
	ref                 *expressions.Reference
	scalarSubqueryPlans []query.ScalarSubqueryPlan
}

// lowerDML builds the DML's logical plan, validates its tables and body, applies
// RETURNING, and translates it to a Cascades reference.
func (g *Generator) lowerDML(dml antlrgen.IDmlStatementContext, md *recordlayer.RecordMetaData) (loweredDML, error) {
	logicalOp, insStmt, err := g.buildDMLLogicalPlan(dml, md)
	var bodyErr *insertBodyError
	if errors.As(err, &bodyErr) {
		err = nil
	}
	if err != nil {
		return loweredDML{}, err
	}
	if err := g.resolveDMLTargets(logicalOp, md); err != nil {
		return loweredDML{}, err
	}
	if bodyErr != nil {
		return loweredDML{}, insertBodyFault(insStmt, bodyErr)
	}
	if err := g.checkDMLBody(dml, logicalOp, insStmt, md); err != nil {
		return loweredDML{}, err
	}
	logicalOp, outputLabels, err := g.applyDMLReturning(dml, logicalOp, md)
	if err != nil {
		return loweredDML{}, err
	}
	ref, subPlans, err := translateDMLToCascades(logicalOp, md)
	if err != nil {
		return loweredDML{}, err
	}
	return loweredDML{logicalOp: logicalOp, outputLabels: outputLabels, ref: ref, scalarSubqueryPlans: subPlans}, nil
}

// buildDMLLogicalPlan lowers the DELETE, UPDATE or INSERT to its logical
// operator; insStmt is the INSERT statement, nil for the other kinds.
func (g *Generator) buildDMLLogicalPlan(dml antlrgen.IDmlStatementContext, md *recordlayer.RecordMetaData) (logical.LogicalOperator, antlrgen.IInsertStatementContext, error) {
	var logicalOp logical.LogicalOperator
	var insStmt antlrgen.IInsertStatementContext
	if del := dml.DeleteStatement(); del != nil {
		// RFC-141 R4: an EXISTS buried in a SCALAR expression in the DML
		// WHERE clause (`DELETE … WHERE CASE WHEN EXISTS(...) THEN 1 ELSE 0 END =
		// 1`) is lowered to a constant in the DML WHERE-build path (which differs
		// from the SELECT PlanVisitor path), so it silently affects the wrong rows.
		// Detect the buried EXISTS structurally and reject, same as the SELECT path.
		if w := del.WhereExpr(); w != nil {
			buried, guardErr := whereExistsInScalarPosition(w.Expression())
			if guardErr != nil {
				return nil, nil, guardErr
			}
			if buried {
				return nil, nil, api.NewError(api.ErrCodeUnsupportedQuery,
					"EXISTS nested in a scalar expression is not yet supported")
			}
		}
		var delErr error
		logicalOp, delErr = buildLogicalPlanForDeleteWithCatalog(del, md, g.sessionTemplate())
		if delErr != nil {
			// A carried SQLSTATE from a WHERE-EXISTS subquery plan failure (RFC-142:
			// AT-on-a-table → WRONG_OBJECT_TYPE) — surface it as the SELECT path does.
			return nil, nil, delErr
		}
	} else if upd := dml.UpdateStatement(); upd != nil {
		// `SET col = DEFAULT` is rejected. The grammar accepts it, but this schema system
		// has no column DEFAULT definitions, and Java doesn't support it either —
		// ExpressionVisitor.visitUpdatedElement (:1089) calls ctx.expression().accept(this),
		// which NPEs when the RHS is DEFAULT (expression() is null). Per the conformance
		// principle (Java NPE → Go emits a CLEAN error, not a crash or silent no-op), reject
		// it: the builder would otherwise silently DROP the assignment (logical_builder.go's
		// `el.Expression()==nil` continue), leaving the column UNCHANGED while reporting
		// success — a misleading silent ignore.
		if updateHasDefaultAssignment(upd) {
			return nil, nil, api.NewError(api.ErrCodeUnsupportedQuery,
				"DEFAULT is not supported in UPDATE ... SET")
		}
		if updateHasSubqueryAssignment(upd) {
			return nil, nil, api.NewError(api.ErrCodeUnsupportedQuery,
				"subqueries are not supported in UPDATE ... SET")
		}
		if w := upd.WhereExpr(); w != nil {
			buried, guardErr := whereExistsInScalarPosition(w.Expression())
			if guardErr != nil {
				return nil, nil, guardErr
			}
			if buried {
				return nil, nil, api.NewError(api.ErrCodeUnsupportedQuery,
					"EXISTS nested in a scalar expression is not yet supported")
			}
		}
		var updErr error
		logicalOp, updErr = buildLogicalPlanForUpdateWithCatalog(upd, md, g.sessionTemplate())
		if updErr != nil {
			return nil, nil, updErr
		}
	} else if ins := dml.InsertStatement(); ins != nil {
		// RFC-141 R4: an INSERT … SELECT whose SELECT-body WHERE buries an
		// EXISTS in a scalar (`INSERT … SELECT … WHERE CASE WHEN EXISTS(...) …`) is
		// rebuilt through a path that bypasses the per-statement WHERE guard, so the
		// buried EXISTS folds to a constant and the wrong rows are inserted. Scan the
		// INSERT subtree for any such WHERE and reject (the SELECT body's other
		// EXISTS positions are guarded when its body plans through the SELECT path).
		buried, guardErr := anyWhereExistsInScalarPosition(ins)
		if guardErr != nil {
			return nil, nil, guardErr
		}
		if buried {
			return nil, nil, api.NewError(api.ErrCodeUnsupportedQuery,
				"EXISTS nested in a scalar expression is not yet supported")
		}
		insStmt = ins
		var insErr error
		logicalOp, insErr = buildLogicalPlanForInsertWithCatalog(ins, md, g.sessionTemplate())
		var bodyErr *insertBodyError
		if errors.As(insErr, &bodyErr) {
			// The body's own fault comes back beside the INSERT, for lowerDML to
			// report after the target and the column list.
			return logicalOp, insStmt, insErr
		}
		if insErr != nil {
			// A carried SQLSTATE from the INSERT … SELECT body build (RFC-142:
			// AT-on-a-table comma source → WRONG_OBJECT_TYPE) — surface it.
			return nil, nil, insErr
		}
	}
	if logicalOp == nil {
		return nil, nil, api.NewError(api.ErrCodeUnsupportedQuery, "DML logical plan failed")
	}
	return logicalOp, insStmt, nil
}

// resolveDMLTargets strips the template qualifier from the DML's table names and
// checks that its target and source tables exist.
func (g *Generator) resolveDMLTargets(logicalOp logical.LogicalOperator, md *recordlayer.RecordMetaData) error {
	if err := resolveQualifiedTableNames(logicalOp, g.sessionTemplate()); err != nil {
		return err
	}

	// DML target-table existence: surface a clean 42F01 (matching INSERT INTO <missing>
	// and the SELECT path), not a downstream generic 0AF00 "DML Cascades translation
	// failed". Run AFTER resolveQualifiedTableNames so (a) a BAD template qualifier's 42F00
	// already errored above and takes precedence, and (b) a VALID qualifier (or none) has
	// been stripped to the bare Target, which is checked here — so `DELETE FROM
	// <session_schema>.missing` and `DELETE FROM missing` both get 42F01, while
	// `DELETE FROM badschema.missing` keeps its 42F00.
	var dmlTarget string
	switch dop := logicalOp.(type) {
	case *logical.LogicalDelete:
		dmlTarget = dop.Target
	case *logical.LogicalUpdate:
		dmlTarget = dop.Target
	case *logical.LogicalInsert:
		// INSERT belongs here too, and its absence was the worst of the three.
		// INSERT ... VALUES has its own strict check further down, but
		// INSERT ... SELECT had NO planning-time target check at all: the target
		// is resolved lazily per row in the executor, so a source that produces
		// rows raises a raw non-SQLSTATE `executor: INSERT target record type %q
		// not found`, and a source that produces NONE never reaches the lookup
		// and the statement reports SUCCESS against a table that does not exist.
		dmlTarget = dop.Table
	}
	// STRICT resolution for a DML target -- GetRecordType, not the case-folding
	// recordTypeCI. An unquoted `DELETE FROM customer` against a table declared
	// `"Customer"` is UNDEFINED, and every other path already says so: the SELECT
	// path rejects it, INSERT ... VALUES rejects it (`md.GetRecordType(insOp.Table)`
	// below), and Java rejects it -- `select * from restaurant` against a table
	// declared `"Restaurant"` throws UNDEFINED_TABLE / "Unknown table RESTAURANT"
	// (CaseSensitivityQueryTests.caseSensitiveConnectionTestCase3).
	//
	// Folding here was worse than a validation divergence. It ACCEPTED the
	// statement and then carried the SQL-normalised `CUSTOMER` into the plan,
	// where no record type answers to it: the scan matched nothing and the DELETE
	// reported success having removed no rows. Canonicalising the name instead
	// would be worse still -- it would let an unquoted write mutate a table that
	// can only be named with quotes.
	// The target is bare here: resolveQualifiedTableNames stripped any
	// qualifier from its segments, and a dot left in it belongs to the name.
	if dmlTarget != "" && md.GetRecordType(dmlTarget) == nil {
		return api.NewErrorf(api.ErrCodeUndefinedTable, "Unknown table %s", unicode15.ToUpperString(dmlTarget))
	}

	// SOURCE tables too, and AFTER the target check so the target keeps its own
	// wording. Both raise 42F01, but they say it differently -- "Unknown table X"
	// here versus the SELECT path's `table "X" does not exist` -- and the
	// cross-engine corpus pins the target one. Running the source sweep first
	// silently re-worded every `DELETE FROM nosuchtable`, which the corpus caught
	// as an error-wording divergence rather than as anything about sources.
	if err := validateScanTables(logicalOp, md); err != nil {
		return err
	}

	// INSERT … SELECT with an explicit column list is rejected (Java:
	// "setting column ordering for insert with select is not supported").
	if insOp, ok := logicalOp.(*logical.LogicalInsert); ok && insOp.Source != nil && len(insOp.Columns) > 0 {
		return insertSelectColumnListError()
	}
	return nil
}

func insertSelectColumnListError() error {
	return api.NewError(api.ErrCodeUnsupportedQuery,
		"setting column ordering for insert with select is not supported")
}

// insertBodyFault is what an INSERT … SELECT whose body fails to classify ends
// in once its target exists: the column-list rejection if it has one, else the
// body's own error.
func insertBodyFault(ins antlrgen.IInsertStatementContext, bodyErr *insertBodyError) error {
	if ins != nil && ins.UidListWithNestingsInParens() != nil {
		return insertSelectColumnListError()
	}
	return bodyErr.err
}

// checkDMLBody builds an INSERT's VALUES array and rejects unsupported functions
// in an UPDATE's SET list or anywhere in the logical plan.
func (g *Generator) checkDMLBody(dml antlrgen.IDmlStatementContext, logicalOp logical.LogicalOperator, insStmt antlrgen.IInsertStatementContext, md *recordlayer.RecordMetaData) error {
	// INSERT … VALUES: build the literal rows into a Cascades array Value
	// (resolved table name is now available). translateInsert explodes it
	// as the InsertExpression inner, so VALUES rides the Cascades path.
	if insOp, ok := logicalOp.(*logical.LogicalInsert); ok && insOp.Source == nil && insOp.ValuesArray == nil && insStmt != nil {
		rt := md.GetRecordType(insOp.Table)
		if rt == nil {
			return api.NewErrorf(api.ErrCodeUndefinedTable, "Unknown table %s", unicode15.ToUpperString(insOp.Table))
		}
		arr, vErr := g.buildInsertValuesArray(insStmt, rt.Descriptor, insOp.Table, md)
		if vErr != nil {
			return vErr
		}
		insOp.ValuesArray = arr
	}

	// UPDATE: reject unsupported functions in SET RHS (parse-tree scan, the
	// same mechanism the SELECT projection path uses — catches functions
	// the resolver can't build a Value for, e.g. UPPER). A NULL assigned to a
	// field that cannot hold it is Java's run-time NULL_ASSIGNMENT, refused
	// by the executor when a row is transformed (MessageHelpers.coerceObject),
	// not here.
	if _, ok := logicalOp.(*logical.LogicalUpdate); ok {
		if upd := dml.UpdateStatement(); upd != nil {
			for _, el := range upd.AllUpdatedElement() {
				if el == nil || el.Expression() == nil {
					continue
				}
				if fn := findUnsupportedFunctionInParseTree(el.Expression()); fn != "" {
					return api.NewError(api.ErrCodeUnsupportedQuery, "Unsupported operator "+fn)
				}
			}
		}
	}

	if fn := query.FindUnsupportedFunction(logicalOp); fn != "" {
		return api.NewError(api.ErrCodeUnsupportedQuery,
			"Unsupported operator "+fn)
	}
	return nil
}

// applyDMLReturning wraps the logical plan with its RETURNING list; the labels
// are nil when the statement has none.
func (g *Generator) applyDMLReturning(dml antlrgen.IDmlStatementContext, logicalOp logical.LogicalOperator, md *recordlayer.RecordMetaData) (logical.LogicalOperator, []string, error) {
	var outputLabels []string
	if elements := returningSelectElements(dml); elements != nil {
		returning, err := buildReturning(logicalOp, elements, md, g.sessionTemplate())
		if err != nil {
			return nil, nil, err
		}
		if fn := query.FindUnsupportedFunction(returning); fn != "" {
			return nil, nil, api.NewError(api.ErrCodeUnsupportedQuery, "Unsupported operator "+fn)
		}
		if outputLabels, err = query.ExactLogicalOutputLabels(returning, md, nil); err != nil {
			return nil, nil, api.NewErrorf(api.ErrCodeUnsupportedQuery,
				"RETURNING has no exact output-label contract: %v", err)
		}
		logicalOp = returning
	}
	return logicalOp, outputLabels, nil
}

// translateDMLToCascades translates the logical plan and runs the EXISTS safety
// guards over the translated reference.
func translateDMLToCascades(logicalOp logical.LogicalOperator, md *recordlayer.RecordMetaData) (*expressions.Reference, []query.ScalarSubqueryPlan, error) {
	// Pass md so DML join legs (e.g. UPDATE … FROM a JOIN b) anchor (RFC-077 7.6).
	ref, dmlScalarSubqueryPlans, translateErr := query.TranslateToCascadesWithError(logicalOp, md)
	if translateErr != nil {
		return nil, nil, translateErr
	}
	if ref == nil {
		return nil, nil, api.NewError(api.ErrCodeUnsupportedQuery, "DML Cascades translation failed")
	}

	// RFC-141 §8 / R4: the same EXISTS safety guards as the SELECT path
	// must run for DML (`DELETE/UPDATE … WHERE NOT (NOT EXISTS(...))`) — the DML
	// planner reuses the existential NLJ rule, so a buried WHERE existential is
	// just as silently-wrong (every targeted row matches) without the guard.
	if existsErr := query.CheckProjectedExistsFolded(ref); existsErr != nil {
		return nil, nil, api.NewError(api.ErrCodeUnsupportedQuery, existsErr.Error())
	}
	if buriedErr := query.CheckBuriedExistentialPredicate(ref); buriedErr != nil {
		return nil, nil, api.NewError(api.ErrCodeUnsupportedQuery, buriedErr.Error())
	}
	return ref, dmlScalarSubqueryPlans, nil
}

// dmlPlannerOptions derives the planner options for a DML statement, including
// the readable-index view from one index-state snapshot.
func (g *Generator) dmlPlannerOptions(ctx context.Context, md *recordlayer.RecordMetaData) (plannerOptions, error) {
	// DML reads through the same match candidates a SELECT does (the WHERE of an
	// UPDATE/DELETE is planned identically), so it needs the same readable-index
	// view — Java applies the filter in MetaDataPlanContext, below both — and it
	// carries the same index-state dependency and the same staleness check. One
	// snapshot supplies both, as on the SELECT path.
	dmlIndexStateSnapshot, dmlStateErr := g.fetchIndexStateSnapshot(ctx, md)
	if dmlStateErr != nil {
		return plannerOptions{}, dmlStateErr
	}
	popts := plannerOptionsFrom(g.h.Options())
	popts.config.ReadableIndexes = readableIndexesFrom(md, dmlIndexStateSnapshot)
	// A cross-row uniqueness proof is a statement about an INSTANT, so it only
	// licenses anything when the WHOLE result comes from one read version.
	// fetchPage routes on exactly this condition: with an explicit transaction
	// every page joins it and shares its read version; without one each page
	// runs its own auto-commit transaction and takes a fresh one, so a value
	// can move between pages and be emitted twice. See
	// PlannerConfiguration.SingleReadVersion.
	popts.config.SingleReadVersion = g.h.InTransaction()
	return popts, nil
}

// planDMLPhysical plans the lowered DML into its physical plan and plans the
// statement's scalar subqueries.
func (g *Generator) planDMLPhysical(ctx context.Context, md *recordlayer.RecordMetaData, popts plannerOptions, lowered loweredDML) (plans.RecordQueryPlan, []PlannedScalarSubquery, error) {
	planningRules := append(cascades.BatchAExpressionRules(), cascades.DMLImplementationRules()...)
	ref := lowered.ref
	// Collected statistics take precedence; the legacy count-key source is the
	// fallback. Placed after popts exists, since gate 1 reads the flag from it.
	dmlStats, dmlStructurallyRefused := g.fetchCollectedStatistics(ctx, md, popts)
	if dmlStats == nil && !dmlStructurallyRefused {
		// Same rule as the SELECT path: a structural refusal suppresses the
		// legacy source too. This second site was NOT named in the review that
		// found the first -- the compiler surfaced it when the signature changed,
		// which is the argument for changing the signature rather than adding a
		// guard at the one call site somebody happened to look at.
		dmlStats = g.fetchTableStatistics(ctx, md)
	}
	planner := newCascadesPlanner(md, popts, planningRules, dmlStats)

	bestExpr, _, planErr := planner.PlanWithContext(ctx, ref)
	if planErr != nil {
		return nil, nil, translatePlannerError(planErr, plannerUnableToPlanMessage)
	}
	if bestExpr == nil {
		return nil, nil, api.NewError(api.ErrCodeUnsupportedQuery,
			"DML Cascades planning returned no expression")
	}

	type planExtractor interface {
		GetRecordQueryPlan() plans.RecordQueryPlan
	}
	ph, ok := bestExpr.(planExtractor)
	if !ok {
		return nil, nil, api.NewError(api.ErrCodeUnsupportedQuery, "DML plan extraction failed")
	}
	physPlan := ph.GetRecordQueryPlan()
	if physPlan == nil {
		return nil, nil, api.NewError(api.ErrCodeUnsupportedQuery, "DML physical plan nil")
	}
	// RFC-164 WS-2: structural plan invariants on the production DML path.
	if err := cascades.ValidatePlanInvariants(physPlan); err != nil {
		return nil, nil, api.NewError(api.ErrCodeInternalError, "malformed DML plan: "+err.Error())
	}
	if err := plans.FinalizePlan(physPlan); err != nil {
		return nil, nil, api.NewError(api.ErrCodeInternalError, "result descriptor: "+err.Error())
	}

	// Plan the DML statement's scalar subqueries (`DELETE … WHERE v > (SELECT
	// …)`) through the same shared pipeline as SELECT and carry them on the
	// plan so fetchPage pre-binds their results. This path historically
	// DISCARDED them (`ref, _ :=`), and the unbound value silently evaluated
	// NULL — the DELETE compared v > NULL (UNKNOWN) and removed NOTHING, with
	// both differential models identically wrong; the loud
	// values.UnboundScalarSubqueryError is what surfaced it.
	dmlScalarSubs, dmlSubErr := planScalarSubqueryPlans(ctx, lowered.scalarSubqueryPlans, md, dmlStats, popts)
	if dmlSubErr != nil {
		return nil, nil, dmlSubErr
	}
	return physPlan, dmlScalarSubs, nil
}

// planDMLExplainOnly produces a PlanFunc for DML (INSERT/UPDATE/DELETE) in
// explain-only mode (no live FDB): ExplainFn renders the logical plan
// without touching FDB, used by NewExplainOnlyGenerator /
// NewExplainOnlyGeneratorWithSchema where only ExplainFn is called.
// ExecFn is unreachable in this mode — DML with a live connection goes
// through planDML (the Cascades path) — so it returns an error rather
// than touch FDB.
func (g *Generator) planDMLExplainOnly(dml antlrgen.IDmlStatementContext) (query.Plan, error) {
	h := g.h
	return &query.PlanFunc{
		ExecFn: func(ctx context.Context) (query.Result, error) {
			return query.Result{}, api.NewError(api.ErrCodeUnsupportedOperation,
				"DML execution requires a live connection (explain-only generator)")
		},
		UpdateFn: func() bool { return true },
		ExplainFn: func() string {
			md := h.CachedMetaData()
			if del := dml.DeleteStatement(); del != nil {
				if md != nil {
					if op, _ := buildLogicalPlanForDeleteWithCatalog(del, md, g.sessionTemplate()); op != nil {
						return op.Explain("")
					}
				}
				if op := buildLogicalPlanForDelete(del); op != nil {
					return op.Explain("")
				}
			}
			if upd := dml.UpdateStatement(); upd != nil {
				if md != nil {
					if op, _ := buildLogicalPlanForUpdateWithCatalog(upd, md, g.sessionTemplate()); op != nil {
						return op.Explain("")
					}
				}
				if op := buildLogicalPlanForUpdate(upd); op != nil {
					return op.Explain("")
				}
			}
			if ins := dml.InsertStatement(); ins != nil {
				if md != nil {
					if op, _ := buildLogicalPlanForInsertWithCatalog(ins, md, g.sessionTemplate()); op != nil {
						return op.Explain("")
					}
				}
				if op := buildLogicalPlanForInsert(ins); op != nil {
					return op.Explain("")
				}
			}
			return "DML"
		},
	}, nil
}
