package embedded

import (
	"database/sql/driver"

	cascades "fdb.dev/internal/recordlayer/query/plan/cascades"
	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
	"fdb.dev/internal/recordlayer/query/plan/plans"
	"fdb.dev/internal/relational/metadata"
	"fdb.dev/internal/relational/planner"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/relational/resultset"
	"fdb.dev/pkg/recordlayer"
)

// The planner's entry points the plan harnesses, the cross-engine diffs and the
// SQL driver call. The planner (internal/relational/planner) is private to this
// package; callers reach it through these forwarders.

// BuildSchemaTemplateFromDDL forwards to planner.BuildSchemaTemplateFromDDL.
func BuildSchemaTemplateFromDDL(schemaDDL string) (*metadata.RecordLayerSchemaTemplate, error) {
	return planner.BuildSchemaTemplateFromDDL(schemaDDL)
}

// BuildSchemaTemplateFromDDLNamed forwards to planner.BuildSchemaTemplateFromDDLNamed.
func BuildSchemaTemplateFromDDLNamed(schemaDDL, name string) (*metadata.RecordLayerSchemaTemplate, error) {
	return planner.BuildSchemaTemplateFromDDLNamed(schemaDDL, name)
}

// DMLReturnsRows forwards to planner.DMLReturnsRows.
func DMLReturnsRows(sql string) bool {
	return planner.DMLReturnsRows(sql)
}

// NewRelationalPlanCache forwards to planner.NewRelationalPlanCache.
func NewRelationalPlanCache(opts *api.Options) *RelationalPlanCache {
	return planner.NewRelationalPlanCache(opts)
}

// PlanPhysicalDMLForTest forwards to planner.PlanPhysicalDMLForTest.
func PlanPhysicalDMLForTest(sql, schemaDDL string, stats properties.StatisticsProvider) (plans.RecordQueryPlan, error) {
	return planner.PlanPhysicalDMLForTest(sql, schemaDDL, stats)
}

// PlanPhysicalDMLForTestWithArgs forwards to planner.PlanPhysicalDMLForTestWithArgs.
func PlanPhysicalDMLForTestWithArgs(
	sql, schemaDDL string,
	args []driver.NamedValue,
	opts *api.Options,
	stats properties.StatisticsProvider,
	reach *cascades.ReachabilityCollector,
) (plans.RecordQueryPlan, error) {
	return planner.PlanPhysicalDMLForTestWithArgs(sql, schemaDDL, args, opts, stats, reach)
}

// PlanPhysicalDMLForTestWithOptions forwards to planner.PlanPhysicalDMLForTestWithOptions.
func PlanPhysicalDMLForTestWithOptions(sql, schemaDDL string, stats properties.StatisticsProvider, opts *api.Options) (plans.RecordQueryPlan, error) {
	return planner.PlanPhysicalDMLForTestWithOptions(sql, schemaDDL, stats, opts)
}

// PlanPhysicalForTest forwards to planner.PlanPhysicalForTest.
func PlanPhysicalForTest(sql, schemaDDL string, stats properties.StatisticsProvider) (plans.RecordQueryPlan, error) {
	return planner.PlanPhysicalForTest(sql, schemaDDL, stats)
}

// PlanPhysicalForTestTraced forwards to planner.PlanPhysicalForTestTraced.
func PlanPhysicalForTestTraced(sql, schemaDDL string, stats properties.StatisticsProvider, trace *cascades.PlannerTrace) (plans.RecordQueryPlan, error) {
	return planner.PlanPhysicalForTestTraced(sql, schemaDDL, stats, trace)
}

// SetLegacyWalkForTesting forwards to planner.SetLegacyWalkForTesting.
func SetLegacyWalkForTesting(on bool) { planner.SetLegacyWalkForTesting(on) }

// PlanPhysicalForTestWithArgs forwards to planner.PlanPhysicalForTestWithArgs.
func PlanPhysicalForTestWithArgs(
	sql, schemaDDL string,
	args []driver.NamedValue,
	opts *api.Options,
	stats properties.StatisticsProvider,
	reach *cascades.ReachabilityCollector,
) (plans.RecordQueryPlan, error) {
	return planner.PlanPhysicalForTestWithArgs(sql, schemaDDL, args, opts, stats, reach)
}

// PlanPhysicalForTestWithBoundLiterals forwards to planner.PlanPhysicalForTestWithBoundLiterals.
func PlanPhysicalForTestWithBoundLiterals(
	sql, schemaDDL string,
	args []driver.NamedValue,
	opts *api.Options,
	stats properties.StatisticsProvider,
) (plans.RecordQueryPlan, error) {
	return planner.PlanPhysicalForTestWithBoundLiterals(sql, schemaDDL, args, opts, stats)
}

// PlanPhysicalForTestWithOptions forwards to planner.PlanPhysicalForTestWithOptions.
func PlanPhysicalForTestWithOptions(sql, schemaDDL string, stats properties.StatisticsProvider, opts *api.Options) (plans.RecordQueryPlan, error) {
	return planner.PlanPhysicalForTestWithOptions(sql, schemaDDL, stats, opts)
}

// PlanPhysicalForTestWithReachability forwards to planner.PlanPhysicalForTestWithReachability.
func PlanPhysicalForTestWithReachability(
	sql, schemaDDL string,
	stats properties.StatisticsProvider,
	reach *cascades.ReachabilityCollector,
) (plans.RecordQueryPlan, error) {
	return planner.PlanPhysicalForTestWithReachability(sql, schemaDDL, stats, reach)
}

// PlanQueryForTest forwards to planner.PlanQueryForTest.
func PlanQueryForTest(sql, schemaDDL string, stats properties.StatisticsProvider) (string, error) {
	return planner.PlanQueryForTest(sql, schemaDDL, stats)
}

// PlanRecordQueryAssertingAllIndexesReadable forwards to planner.PlanRecordQueryAssertingAllIndexesReadable.
func PlanRecordQueryAssertingAllIndexesReadable(
	sql string, md *recordlayer.RecordMetaData, stats properties.StatisticsProvider,
) (plans.RecordQueryPlan, error) {
	return planner.PlanRecordQueryAssertingAllIndexesReadable(sql, md, stats)
}

// PlanRecordQueryWithMetadata forwards to planner.PlanRecordQueryWithMetadata.
func PlanRecordQueryWithMetadata(sql string, md *recordlayer.RecordMetaData, stats properties.StatisticsProvider) (plans.RecordQueryPlan, error) {
	return planner.PlanRecordQueryWithMetadata(sql, md, stats)
}

// PlanRecordQueryWithMetadataTemplate forwards to planner.PlanRecordQueryWithMetadataTemplate.
func PlanRecordQueryWithMetadataTemplate(sql string, md *recordlayer.RecordMetaData, templateName string, stats properties.StatisticsProvider) (plans.RecordQueryPlan, error) {
	return planner.PlanRecordQueryWithMetadataTemplate(sql, md, templateName, stats)
}

// PlanRecordQueryWithSubqueries forwards to planner.PlanRecordQueryWithSubqueries.
func PlanRecordQueryWithSubqueries(sql string, md *recordlayer.RecordMetaData, stats properties.StatisticsProvider) (plans.RecordQueryPlan, []PlannedScalarSubquery, error) {
	return planner.PlanRecordQueryWithSubqueries(sql, md, stats)
}

// ResultColumnDefsForPlan forwards to planner.ResultColumnDefsForPlan.
func ResultColumnDefsForPlan(plan plans.RecordQueryPlan) []resultset.ColumnDef {
	return planner.ResultColumnDefsForPlan(plan)
}

// ResultColumnLabelsForQuery forwards to planner.ResultColumnLabelsForQuery.
func ResultColumnLabelsForQuery(sql string, md *recordlayer.RecordMetaData) ([]string, error) {
	return planner.ResultColumnLabelsForQuery(sql, md)
}

// ResultColumnNullabilityForPlan forwards to planner.ResultColumnNullabilityForPlan.
func ResultColumnNullabilityForPlan(plan plans.RecordQueryPlan) []int {
	return planner.ResultColumnNullabilityForPlan(plan)
}

// ResultColumnTypesForPlan forwards to planner.ResultColumnTypesForPlan.
func ResultColumnTypesForPlan(plan plans.RecordQueryPlan) []string {
	return planner.ResultColumnTypesForPlan(plan)
}
