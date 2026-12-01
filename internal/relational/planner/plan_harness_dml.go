package planner

import (
	"database/sql/driver"
	"fmt"

	cascades "fdb.dev/internal/recordlayer/query/plan/cascades"
	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
	"fdb.dev/internal/recordlayer/query/plan/plans"
	"fdb.dev/internal/relational/parser"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
	"fdb.dev/pkg/recordlayer"
)

// PlanPhysicalDMLForTest is PlanPhysicalForTest for a DELETE or UPDATE
// statement: it routes the DML through the SAME logical-build → translate →
// Cascades-plan → extract → ValidatePlanInvariants pipeline the production DML
// generator (Generator.planDML) runs, but metadata-only — no live
// store, planner-default statistics when stats is nil — exactly as
// PlanPhysicalForTest does for SELECT.
//
// It exists so the explain-differ corpus dump can pin DML plan SHAPES. A
// planner change that reads differ-clean on every SELECT while corrupting the
// DELETE-WHERE-EXISTS path (RFC-184 W2) is invisible to a SELECT-only dump;
// planning DELETE/UPDATE too catches that class at the plan level.
//
// Only DELETE and UPDATE are handled. INSERT carries no interesting winning
// plan: INSERT … VALUES is literal rows (no scanned tree), and INSERT … SELECT
// is planned as its SELECT body, already covered by PlanPhysicalForTest. The
// sql passed here MUST be a single DELETE or UPDATE statement; anything else is
// a caller error (ErrCodeUnsupportedQuery).
func PlanPhysicalDMLForTest(sql, schemaDDL string, stats properties.StatisticsProvider) (plans.RecordQueryPlan, error) {
	return planPhysicalDMLForTest(sql, schemaDDL, nil, stats, nil, plannerOptionsFrom(nil))
}

// PlanPhysicalDMLForTestWithOptions is PlanPhysicalDMLForTest planned under a
// connection's options.
func PlanPhysicalDMLForTestWithOptions(sql, schemaDDL string, stats properties.StatisticsProvider, opts *api.Options) (plans.RecordQueryPlan, error) {
	return planPhysicalDMLForTest(sql, schemaDDL, nil, stats, nil, plannerOptionsFrom(opts))
}

// PlanPhysicalDMLForTestWithReachability is PlanPhysicalDMLForTest with
// RFC-183's yield-time plan-reachability accounting routed into the caller's
// collector. nil = collect nothing (identical to PlanPhysicalDMLForTest).
func PlanPhysicalDMLForTestWithReachability(
	sql, schemaDDL string,
	stats properties.StatisticsProvider,
	reach *cascades.ReachabilityCollector,
) (plans.RecordQueryPlan, error) {
	return planPhysicalDMLForTest(sql, schemaDDL, nil, stats, reach, plannerOptionsFrom(nil))
}

// PlanPhysicalDMLForTestWithArgs is PlanPhysicalDMLForTestWithReachability
// with the statement's parameters bound as the connection binds them, under
// the connection's options (nil for the defaults).
func PlanPhysicalDMLForTestWithArgs(
	sql, schemaDDL string,
	args []driver.NamedValue,
	opts *api.Options,
	stats properties.StatisticsProvider,
	reach *cascades.ReachabilityCollector,
) (plans.RecordQueryPlan, error) {
	return planPhysicalDMLForTest(sql, schemaDDL, args, stats, reach, plannerOptionsFrom(opts))
}

// planPhysicalDMLForTest is the no-FDB DML twin of planPhysicalForTest. It
// mirrors the plan-shape-determining core of Generator.planDML: the
// WithCatalog logical build, qualified-name resolution, the DML EXISTS
// correctness guards (the pre-lowering window-aggregate reject plus
// CheckProjectedExistsFolded / CheckBuriedExistentialPredicate — the guards
// that gate the DELETE-WHERE-EXISTS case this harness targets),
// and the DML planning rule set (Batch-A + DMLImplementationRules). The
// production-only steps that need a live connection (statistics fetch, plan
// logging, dry-run/OPTIONS handling) are dropped, exactly as the SELECT harness
// drops the production SELECT generator's connection-bound steps.
func planPhysicalDMLForTest(
	sql, schemaDDL string,
	args []driver.NamedValue,
	stats properties.StatisticsProvider,
	reach *cascades.ReachabilityCollector,
	popts plannerOptions,
) (plans.RecordQueryPlan, error) {
	tmpl, err := buildSchemaTemplateFromDDL(schemaDDL)
	if err != nil {
		return nil, fmt.Errorf("schema DDL: %w", err)
	}
	return planPhysicalDMLWithMetadata(sql, tmpl.Underlying(), args, stats, reach, popts)
}

// PlanPhysicalDMLWithMetadata is PlanPhysicalDMLForTest against PRE-BUILT
// metadata, the DML counterpart of PlanQueryWithMetadata. DDL upper-cases every
// unquoted identifier, so a record type whose STORED name is mixed-case or
// otherwise not what DDL would produce cannot be expressed through the DDL form
// at all -- and that shape is exactly what the identifier-namespace probes need
// to measure.
func PlanPhysicalDMLWithMetadata(
	sql string,
	md *recordlayer.RecordMetaData,
	stats properties.StatisticsProvider,
) (plans.RecordQueryPlan, error) {
	return planPhysicalDMLWithMetadata(sql, md, nil, stats, nil, plannerOptionsFrom(nil))
}

func planPhysicalDMLWithMetadata(
	sql string,
	md *recordlayer.RecordMetaData,
	args []driver.NamedValue,
	stats properties.StatisticsProvider,
	reach *cascades.ReachabilityCollector,
	popts plannerOptions,
) (plans.RecordQueryPlan, error) {
	root, err := parser.Parse(sql)
	if err != nil {
		return nil, fmt.Errorf("parse SQL: %w", err)
	}
	release, err := bindHarnessParameters(root, args)
	if err != nil {
		return nil, err
	}
	defer release()
	stmts := root.Statements()
	if stmts == nil || len(stmts.AllStatement()) == 0 {
		return nil, fmt.Errorf("no statements in SQL")
	}
	dml := stmts.AllStatement()[0].DmlStatement()
	if dml == nil {
		return nil, api.NewError(api.ErrCodeUnsupportedQuery, "not a DML statement")
	}
	// Mirror planDML's parse-tree guard. OVER is lost during aggregate lowering,
	// so the metadata-only harness must reject it before building the logical
	// plan just like production does.
	if err := rejectWindowedAggregate(dml); err != nil {
		return nil, err
	}
	if err := rejectArrayAggOrderBy(dml); err != nil {
		return nil, err
	}

	logicalOp, err := buildHarnessDMLLogicalPlan(dml, md)
	if err != nil {
		return nil, err
	}
	logicalOp, err = validateHarnessDMLLogicalPlan(dml, logicalOp, md)
	if err != nil {
		return nil, err
	}
	plan, err := planHarnessDMLLogicalPlan(logicalOp, md, stats, reach, popts)
	if err == nil {
		err = rejectAggregateInRowClause(dml)
	}
	if err != nil {
		return nil, err
	}
	return plan, nil
}

// buildHarnessDMLLogicalPlan builds the DELETE or UPDATE logical plan against
// the schema catalog.
func buildHarnessDMLLogicalPlan(dml antlrgen.IDmlStatementContext, md *recordlayer.RecordMetaData) (logical.LogicalOperator, error) {
	var err error
	// Route DELETE→delete-build, UPDATE→update-build against the schema catalog,
	// exactly as planDML does. INSERT is out of scope (see PlanPhysicalDMLForTest).
	var logicalOp logical.LogicalOperator
	switch {
	case dml.DeleteStatement() != nil:
		logicalOp, err = buildLogicalPlanForDeleteWithCatalog(dml.DeleteStatement(), md, defaultEmbeddedTemplate)
	case dml.UpdateStatement() != nil:
		// Production's two UPDATE parse-tree rejections run BEFORE the builder, so
		// a harness that skips them builds a plan for SQL production never accepts
		// -- and the golden then records a failure message production does not
		// emit. That is not a missing rejection, it is a wrong answer pinned as
		// truth: three corpus entries recorded a builder-stage error where
		// production rejects at the parse tree with a different message entirely.
		if updateHasDefaultAssignment(dml.UpdateStatement()) {
			return nil, api.NewError(api.ErrCodeUnsupportedQuery,
				"DEFAULT is not supported in UPDATE ... SET")
		}
		if updateHasSubqueryAssignment(dml.UpdateStatement()) {
			return nil, api.NewError(api.ErrCodeUnsupportedQuery,
				"subqueries are not supported in UPDATE ... SET")
		}
		logicalOp, err = buildLogicalPlanForUpdateWithCatalog(dml.UpdateStatement(), md, defaultEmbeddedTemplate)
	default:
		return nil, api.NewError(api.ErrCodeUnsupportedQuery, "DML harness handles only DELETE and UPDATE")
	}
	if err != nil {
		// A carried SQLSTATE from a WHERE-EXISTS subquery build (RFC-142) — surface
		// it as the production DML path does.
		return nil, err
	}
	if logicalOp == nil {
		return nil, api.NewError(api.ErrCodeUnsupportedQuery, "DML logical plan failed")
	}
	return logicalOp, nil
}

// validateHarnessDMLLogicalPlan runs planDML's target, source-table and function
// guards and attaches RETURNING.
func validateHarnessDMLLogicalPlan(dml antlrgen.IDmlStatementContext, logicalOp logical.LogicalOperator, md *recordlayer.RecordMetaData) (logical.LogicalOperator, error) {
	if err := resolveQualifiedTableNames(logicalOp, defaultEmbeddedTemplate); err != nil {
		return nil, err
	}
	// Mirror planDML's TARGET guard and source sweep, in that order. This harness
	// is a hand-maintained copy of that function and explain-differ plans the
	// whole corpus through it, so a check living only in production is a check the
	// golden cannot see -- which is how the DML path came to be missing the SELECT
	// path's validation at all. The ORDER is load-bearing for the same reason it
	// is in production: both raise 42F01 and they word it differently, so a
	// harness that ran only the sweep reported the SELECT wording where production
	// reports the target's.
	var harnessTarget string
	switch dop := logicalOp.(type) {
	case *logical.LogicalDelete:
		harnessTarget = dop.Target
	case *logical.LogicalUpdate:
		harnessTarget = dop.Target
	case *logical.LogicalInsert:
		harnessTarget = dop.Table
	}
	if harnessTarget != "" && md.GetRecordType(harnessTarget) == nil {
		return nil, api.NewErrorf(api.ErrCodeUndefinedTable, "Unknown table %s", unicode15.ToUpperString(harnessTarget))
	}
	if err := validateScanTables(logicalOp, md); err != nil {
		return nil, err
	}
	// Preserve production's error precedence: target, source tables, then functions.
	if fn := query.FindUnsupportedFunction(logicalOp); fn != "" {
		return nil, api.NewError(api.ErrCodeUnsupportedQuery, "Unsupported operator "+fn)
	}
	if elements := returningSelectElements(dml); elements != nil {
		returning, err := buildReturning(logicalOp, elements, md, defaultEmbeddedTemplate)
		if err != nil {
			return nil, err
		}
		if fn := query.FindUnsupportedFunction(returning); fn != "" {
			return nil, api.NewError(api.ErrCodeUnsupportedQuery, "Unsupported operator "+fn)
		}
		logicalOp = returning
	}
	return logicalOp, nil
}

// planHarnessDMLLogicalPlan translates the logical plan to Cascades, runs the
// DML EXISTS guards and plans it to a physical plan.
func planHarnessDMLLogicalPlan(
	logicalOp logical.LogicalOperator,
	md *recordlayer.RecordMetaData,
	stats properties.StatisticsProvider,
	reach *cascades.ReachabilityCollector,
	popts plannerOptions,
) (plans.RecordQueryPlan, error) {
	// Preserve production translation errors. The source-table sweep is still
	// needed for attached subqueries, whose plans this harness does not translate.
	ref, _, transErr := query.TranslateToCascadesWithError(logicalOp, md)
	if transErr != nil {
		return nil, transErr
	}
	if ref == nil {
		return nil, api.NewError(api.ErrCodeUnsupportedQuery, "DML Cascades translation failed")
	}

	// RFC-141 §8/R4: the DML EXISTS correctness guards. These reject a buried or
	// folded WHERE-existential BEFORE planning, in production and here alike — so
	// an error-pinned corpus stanza renders the same <PLAN-ERROR> marker instead
	// of a bogus plan. They are the guards directly relevant to the
	// DELETE-WHERE-EXISTS class this harness exists to protect.
	if existsErr := query.CheckProjectedExistsFolded(ref); existsErr != nil {
		return nil, api.NewError(api.ErrCodeUnsupportedQuery, existsErr.Error())
	}
	if buriedErr := query.CheckBuriedExistentialPredicate(ref); buriedErr != nil {
		return nil, api.NewError(api.ErrCodeUnsupportedQuery, buriedErr.Error())
	}

	planningRules := append(cascades.BatchAExpressionRules(), cascades.DMLImplementationRules()...)
	physPlan, _, err := planReferenceToPhysical(ref, md, stats, planningRules, false, reach, popts)
	return physPlan, err
}
