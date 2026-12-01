package planner

import (
	"context"
	"database/sql/driver"
	"fmt"
	"sync"

	cascades "fdb.dev/internal/recordlayer/query/plan/cascades"
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
	"fdb.dev/internal/recordlayer/query/plan/plans"
	"fdb.dev/internal/relational/parser"
	"fdb.dev/internal/relational/query"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/pkg/recordlayer"
	"github.com/antlr4-go/antlr/v4"
)

// PlanQueryForTest runs the full Cascades pipeline on a SQL query against
// a schema defined by DDL, with optional table statistics. Returns the
// physical plan's Explain string. No FDB connection needed.
//
// schemaDDL is a CREATE SCHEMA TEMPLATE statement (or just the table/index
// definitions — "CREATE SCHEMA TEMPLATE auto_template" is prepended if
// missing).
//
// stats may be nil to use default statistics (LeafScanCardinality for all
// record types).
func PlanQueryForTest(sql, schemaDDL string, stats properties.StatisticsProvider) (string, error) {
	physPlan, err := PlanPhysicalForTest(sql, schemaDDL, stats)
	if err != nil {
		return "", err
	}
	return physPlan.Explain(), nil
}

// PlanPhysicalForTest is PlanQueryForTest returning the TYPED physical plan
// instead of its Explain rendering. The rowdiff harness (RFC-182) buckets
// plan families over this tree — per the RFC, plan-family classification
// must come from a plan-type switch, never from string-matching EXPLAIN text.
func PlanPhysicalForTest(sql, schemaDDL string, stats properties.StatisticsProvider) (plans.RecordQueryPlan, error) {
	plan, _, err := planPhysicalForTest(sql, schemaDDL, stats, false, nil, plannerOptionsFrom(nil))
	return plan, err
}

// PlanPhysicalForTestWithOptions is PlanPhysicalForTest planned under a
// connection's options, through the same plannerOptionsFrom funnel.
func PlanPhysicalForTestWithOptions(sql, schemaDDL string, stats properties.StatisticsProvider, opts *api.Options) (plans.RecordQueryPlan, error) {
	plan, _, err := planPhysicalForTest(sql, schemaDDL, stats, false, nil, plannerOptionsFrom(opts))
	return plan, err
}

// PlanPhysicalForTestTraced is PlanPhysicalForTest with the planner's work
// attributed to trace, which then holds the run's per-rule cost and memo census.
func PlanPhysicalForTestTraced(sql, schemaDDL string, stats properties.StatisticsProvider, trace *cascades.PlannerTrace) (plans.RecordQueryPlan, error) {
	popts := plannerOptionsFrom(nil)
	popts.trace = trace
	plan, _, err := planPhysicalForTest(sql, schemaDDL, stats, false, nil, popts)
	return plan, err
}

// PlanQueryForTestWithDisabledRules is PlanQueryForTest with a set of planner
// rules excluded from selection, by the SIMPLE type name Planner.DisabledRules
// is keyed by ("MergeFetchIntoCoveringIndexRule").
//
// It exists so a causal claim about WHICH rule produces an observed plan shape
// can be asserted rather than asserted-in-prose: the observable ("the plan has
// COVERING") is one measurement, and "this rule is what put it there" is a
// different one that only a disabling experiment can make. The names go through
// the same api.Options funnel a connection's DISABLED_PLANNER_RULES uses, so a
// test cannot reach a disabled-rule configuration production cannot.
//
// An unrecognized name is INERT, not an error — Java's
// setDisabledTransformationRuleNames never resolves its strings either. A test
// relying on a name must therefore also show the name has an effect; a typo
// otherwise reads as "disabling it changed nothing".
func PlanQueryForTestWithDisabledRules(
	sql, schemaDDL string, stats properties.StatisticsProvider, disabled []string,
) (string, error) {
	opts := api.NewOptionsBuilder().Set(api.OptDisabledPlannerRules, disabled).Build()
	plan, _, err := planPhysicalForTest(sql, schemaDDL, stats, false, nil, plannerOptionsFrom(opts))
	if err != nil {
		return "", err
	}
	return plan.Explain(), nil
}

// PlanQueryForTestObservingRules is PlanQueryForTestWithDisabledRules with the
// planner's rule-call observer (WS-F W6 step 1) reporting every rule call.
func PlanQueryForTestObservingRules(
	sql, schemaDDL string, disabled []string, observe func(cascades.ObservedRuleCall),
) (string, error) {
	opts := api.NewOptionsBuilder().Set(api.OptDisabledPlannerRules, disabled).Build()
	popts := plannerOptionsFrom(opts)
	popts.ruleObserver = observe
	plan, _, err := planPhysicalForTest(sql, schemaDDL, nil, false, nil, popts)
	if err != nil {
		return "", err
	}
	return plan.Explain(), nil
}

// PlanPhysicalForTestWithReachability is PlanPhysicalForTest with RFC-183's
// yield-time plan-reachability accounting routed into the caller's collector.
//
// Exists because that tally must belong to ONE measurement. It used to live in
// package variables inside cascades, and the corpus ratchet consequently
// summed three concurrent tests' planning into a single number (edges=53748
// against a true 17916). A collector the caller owns cannot be added to, or
// reset by, anyone it was not handed to.
//
// nil collector is legal and means "collect nothing" — identical to
// PlanPhysicalForTest.
func PlanPhysicalForTestWithReachability(
	sql, schemaDDL string,
	stats properties.StatisticsProvider,
	reach *cascades.ReachabilityCollector,
) (plans.RecordQueryPlan, error) {
	plan, _, err := planPhysicalForTest(sql, schemaDDL, stats, false, reach, plannerOptionsFrom(nil))
	return plan, err
}

// PlanPhysicalForTestWithArgs is PlanPhysicalForTestWithReachability with the
// statement's parameters bound as the connection binds them, so a `?` plans
// with its driver value's type, as it executes, under the connection's options
// (nil for the defaults).
func PlanPhysicalForTestWithArgs(
	sql, schemaDDL string,
	args []driver.NamedValue,
	opts *api.Options,
	stats properties.StatisticsProvider,
	reach *cascades.ReachabilityCollector,
) (plans.RecordQueryPlan, error) {
	popts := plannerOptionsFrom(opts)
	popts.params = args
	plan, _, err := planPhysicalForTest(sql, schemaDDL, stats, false, reach, popts)
	return plan, err
}

// PlanPhysicalForTestWithBoundLiterals plans like production: literals and
// parameters become statement-pool references, as on a plan-cache miss.
func PlanPhysicalForTestWithBoundLiterals(
	sql, schemaDDL string,
	args []driver.NamedValue,
	opts *api.Options,
	stats properties.StatisticsProvider,
) (plans.RecordQueryPlan, error) {
	popts := plannerOptionsFrom(opts)
	popts.params = args
	popts.bindQueryLiterals = true
	plan, _, err := planPhysicalForTest(sql, schemaDDL, stats, false, nil, popts)
	return plan, err
}

// bindHarnessParameters binds a harness statement's parameters on its parse
// tree; the release removes them. No parameters bind nothing, leaving every
// `?` an untyped placeholder.
func bindHarnessParameters(root antlr.Tree, params []driver.NamedValue) (func(), error) {
	if len(params) == 0 {
		return func() {}, nil
	}
	release, err := bindStatementParameters(root, params)
	return release, err
}

// planPhysicalForTest is PlanPhysicalForTest plus the optional RFC-224
// extraction-path check, whose report it RETURNS rather than parking in a
// package variable.
//
// The flag and the violations used to be package-level globals. They were
// guarded by a mutex that only serialized the invariant helper against
// ITSELF: the reads live in this function, which ~40 parallel tests call
// directly without ever taking that lock. So the flag was read concurrently
// with being written (a genuine data race, -race flags it), and worse, a
// concurrent caller would enable the check for itself and overwrite the
// violations the real caller was about to read. The symptom is a SILENT
// PASS — the invariant test reporting someone else's empty result.
//
// Threading it through a parameter deletes the shared state instead of
// locking it. The signature widening is confined to this unexported helper,
// so the ~40 call sites are untouched.
//
// reach is the same treatment applied to RFC-183's reachability tally, which
// was package state in cascades for the same reason and failed the same way —
// with the inverse symptom. The verifier globals could report someone else's
// EMPTY result (a silent pass); the reachability globals reported everyone's
// SUMMED result (edges=53748 for a true 17916). Both are the same bug: a
// measurement whose scope is the process rather than the caller. nil = collect
// nothing.
//
// popts carries the planner options this run plans under, before
// harnessPlannerOptions adds the harness task backstop.
func planPhysicalForTest(
	sql, schemaDDL string,
	stats properties.StatisticsProvider,
	verifyExtraction bool,
	reach *cascades.ReachabilityCollector,
	popts plannerOptions,
) (plans.RecordQueryPlan, *cascades.ExtractionVerificationReport, error) {
	return planPhysicalForTestObserved(sql, schemaDDL, stats, verifyExtraction, reach, popts, nil)
}

// planPhysicalForTestObserved exposes the actual logical and translated inputs
// before planning. The observer is per invocation: identity assertions must
// follow this pipeline, not a separately built query or a test-minted carrier.
func planPhysicalForTestObserved(
	sql, schemaDDL string,
	stats properties.StatisticsProvider,
	verifyExtraction bool,
	reach *cascades.ReachabilityCollector,
	popts plannerOptions,
	observe func(logical.LogicalOperator, *expressions.Reference),
) (plans.RecordQueryPlan, *cascades.ExtractionVerificationReport, error) {
	md, err := harnessMetaData(schemaDDL)
	if err != nil {
		return nil, nil, fmt.Errorf("schema DDL: %w", err)
	}
	return planPhysicalForMetaData(sql, md, stats, verifyExtraction, reach, popts, observe)
}

// harnessSchemas holds the meta-data built from each schema DDL the harness
// has planned against. Corpus sweeps plan many queries over one schema, and a
// connection likewise plans every statement over its one shared, immutable
// meta-data; rebuilding it per query cost as much as a few percent of a sweep.
var harnessSchemas = struct {
	sync.Mutex
	byDDL map[string]*recordlayer.RecordMetaData
}{byDDL: map[string]*recordlayer.RecordMetaData{}}

// harnessSchemaLimit bounds the cache; past it the cache starts over.
const harnessSchemaLimit = 1024

// harnessMetaData is buildSchemaTemplateFromDDL's meta-data, built once per
// DDL. A DDL that fails to build is rebuilt, and fails, on every call.
func harnessMetaData(schemaDDL string) (*recordlayer.RecordMetaData, error) {
	harnessSchemas.Lock()
	md, ok := harnessSchemas.byDDL[schemaDDL]
	harnessSchemas.Unlock()
	if ok {
		return md, nil
	}
	tmpl, err := buildSchemaTemplateFromDDL(schemaDDL)
	if err != nil {
		return nil, err
	}
	md = tmpl.Underlying()
	harnessSchemas.Lock()
	defer harnessSchemas.Unlock()
	if cached, ok := harnessSchemas.byDDL[schemaDDL]; ok {
		return cached, nil
	}
	if len(harnessSchemas.byDDL) >= harnessSchemaLimit {
		clear(harnessSchemas.byDDL)
	}
	harnessSchemas.byDDL[schemaDDL] = md
	return md, nil
}

// planPhysicalForMetaData is planPhysicalForTestObserved over meta-data the
// caller holds, for a test whose meta-data DDL cannot write (an index option
// under a name the DDL does not emit).
func planPhysicalForMetaData(
	sql string,
	md *recordlayer.RecordMetaData,
	stats properties.StatisticsProvider,
	verifyExtraction bool,
	reach *cascades.ReachabilityCollector,
	popts plannerOptions,
	observe func(logical.LogicalOperator, *expressions.Reference),
) (plans.RecordQueryPlan, *cascades.ExtractionVerificationReport, error) {
	root, err := parser.Parse(sql)
	if err != nil {
		return nil, nil, fmt.Errorf("parse SQL: %w", err)
	}
	if expanded, changed, expErr := expandSQLFunctions(sql, root, metaDataFunctions(md)); expErr != nil {
		return nil, nil, expErr
	} else if changed {
		if root, err = parser.Parse(expanded); err != nil {
			return nil, nil, err
		}
	}
	release, err := bindHarnessParameters(root, popts.params)
	if err != nil {
		return nil, nil, err
	}
	defer release()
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
	if popts.bindQueryLiterals {
		_, releaseBindings, bindErr := normalizeQueryBindings(q, md)
		if bindErr != nil {
			return nil, nil, bindErr
		}
		defer releaseBindings()
	}
	// Match the production SELECT pre-pass before lowering discards OVER.
	// Otherwise this harness certifies a bare aggregate production rejects.
	if err := rejectWindowedAggregate(q); err != nil {
		return nil, nil, err
	}

	visitor := NewPlanVisitor(md)
	logicalOp, buildErr := visitor.VisitQuery(q)
	if buildErr == nil {
		buildErr = rejectArrayAggOrderBy(q)
	}
	if buildErr != nil {
		return nil, nil, buildErr
	}
	if logicalOp == nil {
		return nil, nil, api.NewError(api.ErrCodeUnsupportedQuery, "could not build logical plan")
	}
	ref, err := translateHarnessLogicalPlan(logicalOp, md)
	if err != nil {
		return nil, nil, err
	}

	if observe != nil {
		observe(logicalOp, ref)
	}

	// SELECT plans with the SELECT planning rule set (Batch-A). The DML harness
	// (planPhysicalDMLForTest) appends DMLImplementationRules; everything from
	// the planner build onward is identical, so it lives in the shared tail.
	plan, report, err := planReferenceToPhysical(ref, md, stats, cascades.BatchAExpressionRules(), verifyExtraction, reach, popts)
	if err == nil {
		err = rejectAggregateInRowClause(q)
	}
	if err != nil {
		return nil, nil, err
	}
	return plan, report, nil
}

// translateHarnessLogicalPlan runs the production SELECT generator's guards over a
// built logical plan and translates it to Cascades, in the generator's order.
func translateHarnessLogicalPlan(logicalOp logical.LogicalOperator, md *recordlayer.RecordMetaData) (*expressions.Reference, error) {
	if fn := query.FindUnsupportedFunction(logicalOp); fn != "" {
		return nil, api.NewError(api.ErrCodeUnsupportedQuery, "Unsupported operator "+fn)
	}
	if err := resolveQualifiedTableNames(logicalOp, defaultEmbeddedTemplate); err != nil {
		return nil, err
	}
	if err := validateTablesAndColumns(logicalOp, md); err != nil {
		return nil, err
	}
	if msg := findDistinctAggregate(logicalOp); msg != "" {
		// Java rejects DISTINCT aggregates with UNSUPPORTED_QUERY (0AF00); match it.
		return nil, api.NewError(api.ErrCodeUnsupportedQuery, msg)
	}

	// RFC-141 §8 safety guard, logical half — the SAME check the production
	// SELECT generator applies before translation. The DML twin below has run
	// both halves since it was written; the SELECT half ran neither, so this
	// harness planned queries production REFUSES and the plan-shape corpus
	// recorded a plan where the driver returns 0AF00. That is worse than a
	// missing entry: an error-pinned stanza rendered a bogus plan, and the
	// bogus plan is exactly the shape the guard exists to prevent shipping —
	// a projected ExistsValue sitting where its binding is dead.
	if msg := findUnfoldableProjectedExists(logicalOp); msg != "" {
		return nil, api.NewError(api.ErrCodeUnsupportedQuery, msg)
	}

	if arityErr := query.ValidateCTEAliasArities(logicalOp); arityErr != nil {
		return nil, arityErr
	}
	ref, _, translateErr := query.TranslateToCascadesWithError(logicalOp, md)
	if translateErr != nil {
		// Surface the translator's typed diagnostic over the generic fallback —
		// same precedence the production generator applies.
		return nil, translateErr
	}
	if ref == nil {
		return nil, api.NewError(api.ErrCodeUnsupportedQuery, "Cascades translation failed")
	}

	// RFC-141 §8 post-translation half, and the R4 buried-existential backstop.
	// Same ordering and same error code as the production SELECT generator, so a
	// corpus stanza pinned to 0AF00 renders a <PLAN-ERROR> marker rather than a
	// plan the driver would never run.
	if existsErr := query.CheckProjectedExistsFolded(ref); existsErr != nil {
		return nil, api.NewError(api.ErrCodeUnsupportedQuery, existsErr.Error())
	}
	if buriedErr := query.CheckBuriedExistentialPredicate(ref); buriedErr != nil {
		return nil, api.NewError(api.ErrCodeUnsupportedQuery, buriedErr.Error())
	}

	return ref, nil
}

// planReferenceToPhysical is the shared planning tail of the no-FDB harness
// entry points: it runs the Cascades planner over an already-translated
// reference and extracts + validates the winning physical plan. The SELECT
// path (planPhysicalForTest) and the DML path (planPhysicalDMLForTest) differ
// only in how they build and translate `ref`, and in planningRules — the DML
// path appends cascades.DMLImplementationRules() so the DELETE/UPDATE physical
// wrappers can be implemented. Everything from planner construction onward is
// identical, so it is written once here.
//
// verifyExtraction and reach carry caller-scoped planner accounting (see
// planPhysicalForTest); both are inert (false / nil) for the corpus dump.
func planReferenceToPhysical(
	ref *expressions.Reference,
	md *recordlayer.RecordMetaData,
	stats properties.StatisticsProvider,
	planningRules []cascades.ExpressionRule,
	verifyExtraction bool,
	reach *cascades.ReachabilityCollector,
	popts plannerOptions,
) (plans.RecordQueryPlan, *cascades.ExtractionVerificationReport, error) {
	// The no-FDB harness has no connection, so its callers resolve api.Options
	// themselves: plannerOptionsFrom(nil), a connection's defaults, unless the
	// entry point takes options. It still goes through
	// newCascadesPlanner so the harness and the production paths cannot diverge
	// in how a planner is built.
	planner := newCascadesPlanner(md, harnessPlannerOptions(popts), planningRules, stats)

	// RFC-224: every Reference the extractor selects must resolve to a
	// physical member, and property-retained multi-final groups must be
	// coherent. Off by default because it performs a second selected-path walk.
	if verifyExtraction {
		planner.SetVerifyExtractionUnambiguous(true)
	}
	// nil is the production path: the planner then pays one nil compare per
	// yield and accumulates nothing.
	planner.SetReachabilityCollector(reach)
	if popts.ruleObserver != nil {
		planner.SetRuleCallObserver(popts.ruleObserver)
	}

	bestExpr, _, planErr := planner.PlanWithContext(context.Background(), ref)
	var extractionReport *cascades.ExtractionVerificationReport
	if verifyExtraction {
		report := planner.ExtractionVerification()
		extractionReport = &report
	}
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
	// RFC-164 WS-2: structural plan invariants — an always-on backstop that fails
	// loudly on a malformed extracted plan (e.g. a relink that dropped a child).
	if err := cascades.ValidatePlanInvariants(physPlan); err != nil {
		return nil, nil, fmt.Errorf("plan invariant violated: %w", err)
	}
	return physPlan, extractionReport, nil
}
