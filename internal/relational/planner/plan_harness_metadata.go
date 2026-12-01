package planner

import (
	"context"
	"fmt"

	cascades "fdb.dev/internal/recordlayer/query/plan/cascades"
	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
	"fdb.dev/internal/recordlayer/query/plan/plans"
	relexec "fdb.dev/internal/relational/executor"
	"fdb.dev/internal/relational/parser"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/relational/resultset"
	"fdb.dev/internal/unicode15"
	"fdb.dev/pkg/recordlayer"
)

// PlanQueryWithMetadata is like PlanQueryForTest but accepts pre-built
// RecordMetaData instead of DDL. Used for testing features that require
// index types not expressible in DDL (aggregate indexes).
func PlanQueryWithMetadata(sql string, md *recordlayer.RecordMetaData, stats properties.StatisticsProvider) (string, error) {
	root, err := parser.Parse(sql)
	if err != nil {
		return "", fmt.Errorf("parse SQL: %w", err)
	}
	stmts := root.Statements()
	if stmts == nil || len(stmts.AllStatement()) == 0 {
		return "", fmt.Errorf("no statements in SQL")
	}
	sel := stmts.AllStatement()[0].SelectStatement()
	if sel == nil {
		return "", fmt.Errorf("not a SELECT statement")
	}
	q := sel.Query()
	if q == nil {
		return "", fmt.Errorf("malformed SELECT")
	}

	visitor := NewPlanVisitor(md)
	logicalOp, buildErr := visitor.VisitQuery(q)
	if buildErr != nil {
		return "", buildErr
	}
	if logicalOp == nil {
		return "", api.NewError(api.ErrCodeUnsupportedQuery, "could not build logical plan")
	}
	if fn := query.FindUnsupportedFunction(logicalOp); fn != "" {
		return "", api.NewError(api.ErrCodeUnsupportedQuery, "Unsupported operator "+fn)
	}
	if err := resolveQualifiedTableNames(logicalOp, defaultEmbeddedTemplate); err != nil {
		return "", err
	}
	if err := validateTablesAndColumns(logicalOp, md); err != nil {
		return "", err
	}
	if msg := findDistinctAggregate(logicalOp); msg != "" {
		// Java rejects DISTINCT aggregates with UNSUPPORTED_QUERY (0AF00); match it.
		return "", api.NewError(api.ErrCodeUnsupportedQuery, msg)
	}

	if arityErr := query.ValidateCTEAliasArities(logicalOp); arityErr != nil {
		return "", arityErr
	}
	ref, _, translateErr := query.TranslateToCascadesWithError(logicalOp, md)
	if translateErr != nil {
		// Surface the translator's typed diagnostic over the generic fallback —
		// same precedence the production generator applies.
		return "", translateErr
	}
	if ref == nil {
		return "", api.NewError(api.ErrCodeUnsupportedQuery, "Cascades translation failed")
	}

	// No connection here, so no api.Options: plan under the Java-default
	// planner options via the shared construction site.
	planner := newCascadesPlanner(md, harnessPlannerOptions(plannerOptionsFrom(nil)), cascades.BatchAExpressionRules(), stats)

	bestExpr, _, planErr := planner.PlanWithContext(context.Background(), ref)
	if planErr != nil {
		return "", fmt.Errorf("planning failed: %w", planErr)
	}
	if bestExpr == nil {
		return "", api.NewError(api.ErrCodeUnsupportedQuery, "no plan found")
	}

	type planExtractor interface {
		GetRecordQueryPlan() plans.RecordQueryPlan
	}
	ph, ok := bestExpr.(planExtractor)
	if !ok {
		return "", fmt.Errorf("best expression is not a physical plan: %T", bestExpr)
	}
	physPlan := ph.GetRecordQueryPlan()
	if physPlan == nil {
		return "", fmt.Errorf("physical plan is nil")
	}
	// RFC-164 WS-2: structural plan invariants — an always-on backstop that fails
	// loudly on a malformed extracted plan (e.g. a relink that dropped a child).
	if err := cascades.ValidatePlanInvariants(physPlan); err != nil {
		return "", fmt.Errorf("plan invariant violated: %w", err)
	}
	if err := rejectAggregateInRowClause(q); err != nil {
		return "", err
	}
	return physPlan.Explain(), nil
}

// PlanRecordQueryWithMetadata is like PlanQueryWithMetadata but returns the
// physical RecordQueryPlan, not just its Explain string. This is a metadata-only
// TEST/HARNESS API: it has no record store from which to load mutable index
// state. A caller that executes the result against a real store must
// independently establish that EVERY secondary index in md is strictly
// READABLE and remains so through execution. Otherwise a metadata-only UNIQUE
// proof can survive even when the final plan contains no index leaf for the
// executor to reject. Live SQL must use Generator, which snapshots,
// cache-keys, and revalidates authoritative store state. A table's qualifier
// is defaultEmbeddedTemplate, the name the embedded planner gives a harness's
// absent schema template.
//
// The query's scalar subqueries are planned but NOT returned — fine for
// plan-only callers (Explain/shape assertions); a caller that EXECUTES a
// subquery-bearing plan without pre-binding results fails loudly with
// values.UnboundScalarSubqueryError. Executing callers use
// PlanRecordQueryWithSubqueries.
func PlanRecordQueryWithMetadata(sql string, md *recordlayer.RecordMetaData, stats properties.StatisticsProvider) (plans.RecordQueryPlan, error) {
	return PlanRecordQueryWithMetadataTemplate(sql, md, defaultEmbeddedTemplate, stats)
}

// PlanRecordQueryWithSubqueries is PlanRecordQueryWithMetadata plus the
// query's planned scalar subqueries — planned through planScalarSubqueryPlans,
// the same pipeline the production generator uses. Callers that execute the
// returned plan must pre-evaluate each subquery
// (executor.EvaluateScalarSubquery) and bind the results via
// EvaluationContext.WithScalarSubqueries, exactly as the sql driver's
// fetchPage does; running the outer plan without the bindings fails loudly
// with values.UnboundScalarSubqueryError (never a silent NULL that vanishes
// rows — the bug this API closed). The same all-secondary-indexes-strictly-
// READABLE execution precondition applies.
func PlanRecordQueryWithSubqueries(sql string, md *recordlayer.RecordMetaData, stats properties.StatisticsProvider) (plans.RecordQueryPlan, []PlannedScalarSubquery, error) {
	return planRecordQueryAndSubqueries(sql, md, defaultEmbeddedTemplate, stats)
}

// PlanRecordQueryWithMetadataTemplate is PlanRecordQueryWithMetadata bound to a
// specific schema template's name, the name a table's qualifier must carry (the
// session path uses its schema's template, Generator.sessionTemplate).
// It flows through NewPlanVisitorWithTemplate AND the qualified-table
// demotion/resolution, so a qualified source — including INSIDE a subquery
// (`… EXISTS (SELECT 1 FROM PA AS main, main.PB AS B)` with template `MAIN`)
// — is resolved against that template, not the default. RFC-142 (P2b). It remains a metadata-only harness and
// inherits the strictly-READABLE execution precondition above.
func PlanRecordQueryWithMetadataTemplate(sql string, md *recordlayer.RecordMetaData, templateName string, stats properties.StatisticsProvider) (plans.RecordQueryPlan, error) {
	plan, _, err := planRecordQueryAndSubqueries(sql, md, templateName, stats)
	return plan, err
}

// PlanRecordQueryAssertingAllIndexesReadable is PlanRecordQueryWithMetadata
// under the AFFIRMATIVE all-indexes-readable view instead of the UNKNOWN one.
//
// The plain harness deliberately leaves index state UNKNOWN — it has no store
// to ask — and RFC-210 §5.1.1 makes that demotion load-bearing: a planning run
// that never consulted a store may still plan an index scan, but it may not
// prove anything from an index's declared UNIQUENESS. That is why the harness
// never yields R2 or R3, and it is a property worth keeping.
//
// It also means a metadata-only test cannot obtain a NARROWED plan from the
// planner. Before this entry existed, the tests that needed one built it by
// hand — `distinct.WithNarrowedDedup("BY_EMAIL", []int{0})` — which asserts
// nothing about the mapping from the index's key columns onto dedup-key slot
// positions (rule_implement_distinct_final.go's exemptSlotsFor). That mapping is
// the part that can be wrong: aim it at the wrong slot and the operator tests a
// column the index does not key, retaining rows on a passenger column's NULLs
// and missing the key column's. A hand-written [0] agrees with a broken
// exemptSlotsFor on every fixture where the key column happens to be first.
//
// The CALLER states the assertion, which is the whole point: this is the same
// affirmative claim Generator mints after fetching a snapshot and
// finding every index strictly READABLE (readableIndexesFrom), so a caller
// using it is asserting the store condition rather than being handed it. Use
// it only where that condition is established independently — a freshly built
// store whose indexes were never transitioned. Everything the plain harness
// documents about executing its result applies here unchanged and with more
// force: this one CAN produce a plan whose correctness rests on an index's
// state.
func PlanRecordQueryAssertingAllIndexesReadable(
	sql string, md *recordlayer.RecordMetaData, stats properties.StatisticsProvider,
) (plans.RecordQueryPlan, error) {
	popts := plannerOptionsFrom(nil)
	popts.config.ReadableIndexes = cascades.AllIndexesReadable()
	// The caller asserts BOTH conditions the secondary-UNIQUE proof rests on.
	// The second is that the whole result comes from ONE read version — true of
	// a metadata-only planning run by construction, since it executes nothing
	// and pages nowhere.
	popts.config.SingleReadVersion = true
	plan, _, err := planRecordQueryAndSubqueriesWithOptions(
		sql, md, defaultEmbeddedTemplate, stats, popts,
	)
	return plan, err
}

// planRecordQueryAndSubqueries is the shared body of the record-plan harness
// entry points: parse → logical build → translate → Cascades-plan the main
// query AND its collected scalar subqueries.
func planRecordQueryAndSubqueries(sql string, md *recordlayer.RecordMetaData, templateName string, stats properties.StatisticsProvider) (plans.RecordQueryPlan, []PlannedScalarSubquery, error) {
	// No connection here, so no api.Options: the Java-default planner options,
	// which leave the index-state view UNKNOWN.
	return planRecordQueryAndSubqueriesWithOptions(sql, md, templateName, stats, plannerOptionsFrom(nil))
}

// planRecordQueryAndSubqueriesWithOptions is the body, with the planner options
// supplied rather than defaulted. Every harness entry funnels through here for
// the same reason newCascadesPlanner is the package's only planner-construction
// site: an entry point that assembled its own options could honor one and drop
// another.
func planRecordQueryAndSubqueriesWithOptions(
	sql string,
	md *recordlayer.RecordMetaData,
	templateName string,
	stats properties.StatisticsProvider,
	popts plannerOptions,
) (plans.RecordQueryPlan, []PlannedScalarSubquery, error) {
	popts = harnessPlannerOptions(popts)
	if templateName == "" {
		templateName = defaultEmbeddedTemplate
	}
	logicalOp, q, err := harnessLogicalOp(sql, md, templateName)
	if err != nil {
		return nil, nil, err
	}

	if arityErr := query.ValidateCTEAliasArities(logicalOp); arityErr != nil {
		return nil, nil, arityErr
	}
	ref, scalarSubqueryPlans, translateErr := query.TranslateToCascadesWithError(logicalOp, md)
	if translateErr != nil {
		// Surface a specific translation error code (RFC-142: AT ordinality on a
		// non-array source → WRONG_OBJECT_TYPE) over the generic fallback.
		return nil, nil, translateErr
	}
	if ref == nil {
		return nil, nil, api.NewError(api.ErrCodeUnsupportedQuery, "Cascades translation failed")
	}

	planner := newCascadesPlanner(md, popts, cascades.BatchAExpressionRules(), stats)

	bestExpr, _, planErr := planner.PlanWithContext(context.Background(), ref)
	if planErr != nil {
		return nil, nil, fmt.Errorf("planning failed: %w", planErr)
	}
	if bestExpr == nil {
		return nil, nil, api.NewError(api.ErrCodeUnsupportedQuery, "no plan found")
	}
	type planExtractor interface {
		GetRecordQueryPlan() plans.RecordQueryPlan
	}
	ph, ok := bestExpr.(planExtractor)
	if !ok {
		return nil, nil, fmt.Errorf("best expression is not a physical plan: %T", bestExpr)
	}
	physPlan := ph.GetRecordQueryPlan()
	if physPlan == nil {
		return nil, nil, fmt.Errorf("physical plan is nil")
	}
	// RFC-164 WS-2: structural plan invariants (see ValidatePlanInvariants).
	if err := cascades.ValidatePlanInvariants(physPlan); err != nil {
		return nil, nil, fmt.Errorf("plan invariant violated: %w", err)
	}
	// Plan the translator-collected scalar subqueries through the SAME pipeline
	// the production generator uses; PlanRecordQueryWithSubqueries surfaces
	// them, the plan-only entry points drop them (execution without the
	// bindings is loud — values.UnboundScalarSubqueryError).
	subs, subErr := planScalarSubqueryPlans(context.Background(), scalarSubqueryPlans, md, stats, popts)
	if subErr != nil {
		return nil, nil, subErr
	}
	if err := rejectAggregateInRowClause(q); err != nil {
		return nil, nil, err
	}
	return physPlan, subs, nil
}

// harnessLogicalOp builds a SELECT's logical plan through the production
// front end, up to translation, and returns the query it built from.
func harnessLogicalOp(sql string, md *recordlayer.RecordMetaData, templateName string) (logical.LogicalOperator, antlrgen.IQueryContext, error) {
	root, err := parser.Parse(sql)
	if err != nil {
		return nil, nil, fmt.Errorf("parse SQL: %w", err)
	}
	stmts := root.Statements()
	if stmts == nil || len(stmts.AllStatement()) == 0 {
		return nil, nil, fmt.Errorf("no statements in SQL")
	}
	sel := stmts.AllStatement()[0].SelectStatement()
	if sel == nil {
		return nil, nil, fmt.Errorf("not a SELECT statement")
	}
	q := sel.Query()
	if q == nil {
		return nil, nil, fmt.Errorf("malformed SELECT")
	}
	logicalOp, err := NewPlanVisitorWithTemplate(md, templateName).VisitQuery(q)
	if err != nil {
		return nil, nil, err
	}
	if logicalOp == nil {
		return nil, nil, api.NewError(api.ErrCodeUnsupportedQuery, "could not build logical plan")
	}
	if err := runFromResolutionPostPasses(logicalOp, templateName, md, md); err != nil {
		return nil, nil, err
	}
	return logicalOp, q, nil
}

// ResultColumnLabelsForQuery returns the labels the driver reports for a
// SELECT: the names of its logical output row (Java's semantic struct type),
// which Execute applies over the plan's columns.
func ResultColumnLabelsForQuery(sql string, md *recordlayer.RecordMetaData) ([]string, error) {
	op, _, err := harnessLogicalOp(sql, md, defaultEmbeddedTemplate)
	if err != nil {
		return nil, err
	}
	return query.ExactLogicalOutputLabels(op, md, nil)
}

// ResultColumnTypesForPlan returns the SQL type name of each result column,
// from the plan's result row type as Execute reports it.
func ResultColumnTypesForPlan(plan plans.RecordQueryPlan) []string {
	cols := relexec.ResultColumns(plan)
	types := make([]string, len(cols))
	for i, c := range cols {
		types[i] = unicode15.ToUpperString(c.TypeName)
	}
	return types
}

// ResultColumnNullabilityForPlan returns the JDBC nullability of each result
// column, from the plan's result row type as Execute reports it.
func ResultColumnNullabilityForPlan(plan plans.RecordQueryPlan) []int {
	cols := relexec.ResultColumns(plan)
	nulls := make([]int, len(cols))
	for i, c := range cols {
		nulls[i] = c.Nullable
	}
	return nulls
}

// ResultColumnDefsForPlan returns the columns Execute hands to
// NewRecordLayerResultSet before applying the query's labels.
func ResultColumnDefsForPlan(plan plans.RecordQueryPlan) []resultset.ColumnDef {
	return relexec.ResultColumns(plan)
}

// harnessTaskBudget backstops the drivers that plan generated SQL through this
// harness; connection planning stays unbounded, as in Java.
const harnessTaskBudget = 150_000

func harnessPlannerOptions(popts plannerOptions) plannerOptions {
	if popts.maxTotalTaskCount == 0 {
		popts.maxTotalTaskCount = harnessTaskBudget
	}
	return popts
}
