package cascades

import (
	"fmt"
	"slices"
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
)

type benchmarkPhysicalWorkload int

const (
	benchmarkFullPlan benchmarkPhysicalWorkload = iota
	benchmarkIndexBounds
	benchmarkSortedAggregation
	benchmarkIndexAggregation
)

type benchmarkPhysicalFixture struct {
	ctx       PlanContext
	build     func() *expressions.Reference
	checkSeed func(*expressions.Reference) error
	checkPlan func(plans.RecordQueryPlan) error
}

func newBenchmarkPhysicalFixture(tb testing.TB, workload benchmarkPhysicalWorkload) benchmarkPhysicalFixture {
	switch workload {
	case benchmarkFullPlan:
		return benchmarkPhysicalFixture{
			build:     func() *expressions.Reference { return benchFullPlan(tb) },
			checkSeed: checkBenchmarkFullPlanSeed,
			checkPlan: checkBenchmarkFullPlanResult,
		}
	case benchmarkIndexBounds:
		row := benchRowType("A", "B")
		return benchmarkPhysicalFixture{
			ctx:       benchIndexContext(benchABIndex, row, "A", "B"),
			build:     func() *expressions.Reference { return benchPlanWithIndexCandidates(tb, row) },
			checkSeed: checkBenchmarkIndexBoundsSeed,
			checkPlan: checkBenchmarkIndexBoundsResult,
		}
	case benchmarkSortedAggregation, benchmarkIndexAggregation:
		row := benchRowType("REGION", "ID")
		var ctx PlanContext
		if workload == benchmarkSortedAggregation {
			ctx = benchIndexContext("T$region", row, "REGION")
		} else {
			// The index orders by region and covers the nullable COUNT(ID) operand.
			ctx = benchIndexContext(benchRegionIDIndex, row, "REGION", "ID")
		}
		return benchmarkPhysicalFixture{
			ctx: ctx,
			build: func() *expressions.Reference {
				return benchPlanAggregation(tb, row, workload == benchmarkSortedAggregation)
			},
			checkSeed: func(ref *expressions.Reference) error {
				return checkBenchmarkAggregationSeed(ref, workload == benchmarkSortedAggregation)
			},
			checkPlan: func(plan plans.RecordQueryPlan) error {
				return checkBenchmarkAggregationResult(plan, workload == benchmarkIndexAggregation)
			},
		}
	default:
		tb.Fatalf("unknown physical benchmark workload %d", workload)
		return benchmarkPhysicalFixture{}
	}
}

func (f benchmarkPhysicalFixture) verify(tb testing.TB, rules []ExpressionRule) plans.RecordQueryPlan {
	tb.Helper()
	ref := f.build()
	if err := f.checkSeed(ref); err != nil {
		tb.Fatalf("logical input: %v", err)
	}
	plan := mustPlanPhysical(tb, fullBenchmarkPlanner(rules, f.ctx), ref)
	if err := f.checkPlan(plan); err != nil {
		tb.Fatalf("selected physical plan %s: %v", plan.Explain(), err)
	}
	return plan
}

// Only the original singleton, not an alternative in its reference, counts as the seed.
func benchmarkSeedMember(ref *expressions.Reference) expressions.RelationalExpression {
	if members := ref.AllMembers(); len(members) == 1 {
		return members[0]
	}
	return nil
}

func benchmarkSeedChild(q expressions.Quantifier) expressions.RelationalExpression {
	if q.Kind() != expressions.QuantifierForEach || q.IsNullOnEmpty() || q.IsStrictSingle() {
		return nil
	}
	return benchmarkSeedMember(q.GetRangesOver())
}

func benchmarkFieldIs(v values.Value, owner expressions.Quantifier, ordinal int, column string) bool {
	return benchmarkFieldOf(v, owner.GetAlias(), ordinal, column)
}

func benchmarkFieldOf(v values.Value, alias values.CorrelationIdentifier, ordinal int, column string) bool {
	field, ok := values.AsFieldValue(v)
	if !ok || field.Path().Len() != 1 || !values.NullableLong.Equals(field.Type()) {
		return false
	}
	root, ok := values.AsQuantifiedObjectValue(field.ChildValue())
	if !ok || root.Correlation() != alias {
		return false
	}
	accessor, ok := field.Path().Accessor(0)
	if !ok || accessor.Ordinal() != ordinal {
		return false
	}
	name, named := accessor.DisplayName()
	return named && name == column
}

func benchmarkScanSeedIs(expr expressions.RelationalExpression, table string, columns ...string) bool {
	scan, ok := expr.(*expressions.FullUnorderedScanExpression)
	if !ok || !slices.Equal(scan.GetRecordTypes(), []string{table}) {
		return false
	}
	row, ok := scan.GetFlowedType().(*values.RecordType)
	if !ok || len(row.Fields) != len(columns) {
		return false
	}
	for i, col := range columns {
		field := row.Fields[i]
		if field.Name != col || field.Ordinal != i || !values.NullableLong.Equals(field.FieldType) {
			return false
		}
	}
	return true
}

func checkBenchmarkFullPlanSeed(ref *expressions.Reference) error {
	filter, ok := benchmarkSeedMember(ref).(*expressions.LogicalFilterExpression)
	if !ok || len(filter.GetPredicates()) != 1 {
		return fmt.Errorf("want Filter(TRUE) at root")
	}
	literal, ok := filter.GetPredicates()[0].(*predicates.ConstantPredicate)
	if !ok || literal.Value != predicates.TriTrue {
		return fmt.Errorf("want literal TRUE filter")
	}
	distinct, ok := benchmarkSeedChild(filter.GetInner()).(*expressions.LogicalDistinctExpression)
	if !ok || !benchmarkScanSeedIs(benchmarkSeedChild(distinct.GetInner()), "Order", "ID") {
		return fmt.Errorf("want Filter child Distinct → Scan(Order)")
	}
	return nil
}

func checkBenchmarkFullPlanResult(plan plans.RecordQueryPlan) error {
	// The TRUE filter is elided; Distinct stays over an unbounded forward Order scan.
	distinct, ok := plan.(*plans.RecordQueryDistinctPlan)
	if !ok {
		return fmt.Errorf("want Distinct at root, got %T", plan)
	}
	scan, ok := distinct.GetInner().(*plans.RecordQueryScanPlan)
	if !ok || !slices.Equal(scan.GetRecordTypes(), []string{"Order"}) || scan.IsReverse() || len(scan.GetScanComparisons()) != 0 {
		return fmt.Errorf("want unbounded forward primary scan of Order under Distinct; got %T", distinct.GetInner())
	}
	return nil
}

func benchmarkABProjectionIs(v values.Value, owner expressions.Quantifier) bool {
	projection, ok := v.(*values.RecordConstructorValue)
	return ok && len(projection.Fields) == 2 &&
		projection.Fields[0].Name == "A" && benchmarkFieldIs(projection.Fields[0].Value, owner, 0, "A") &&
		projection.Fields[1].Name == "B" && benchmarkFieldIs(projection.Fields[1].Value, owner, 1, "B")
}

func benchmarkSortKeyIs(sort *expressions.LogicalSortExpression, ordinal int, column string) bool {
	keys := sort.GetSortKeys()
	return len(keys) == 1 && !keys[0].Reverse && keys[0].NullsFirst == nil &&
		benchmarkFieldIs(keys[0].Value, sort.GetInner(), ordinal, column)
}

func benchmarkComparisonIs(c *predicates.Comparison, op predicates.ComparisonType, literal int64) bool {
	if c == nil || c.Type != op || c.ParameterName != "" {
		return false
	}
	constant, ok := c.Operand.(*values.ConstantValue)
	if !ok {
		return false
	}
	value, ok := constant.Value.(int64)
	return ok && value == literal
}

func benchmarkPredicateIs(p predicates.QueryPredicate, owner expressions.Quantifier, ordinal int, column string, op predicates.ComparisonType, literal int64) bool {
	comparison, ok := p.(*predicates.ComparisonPredicate)
	return ok && benchmarkFieldIs(comparison.Operand, owner, ordinal, column) &&
		benchmarkComparisonIs(&comparison.Comparison, op, literal)
}

func checkBenchmarkIndexBoundsSeed(ref *expressions.Reference) error {
	projection, ok := benchmarkSeedMember(ref).(*expressions.SelectExpression)
	if !ok || len(projection.GetQuantifiers()) != 1 || len(projection.GetPredicates()) != 0 {
		return fmt.Errorf("want a projection of A and B at root")
	}
	q := projection.GetQuantifiers()[0]
	if !benchmarkABProjectionIs(projection.GetResultValue(), q) {
		return fmt.Errorf("projection must read its own edge's A#0 and B#1")
	}
	sort, ok := benchmarkSeedChild(q).(*expressions.LogicalSortExpression)
	if !ok || !benchmarkSortKeyIs(sort, 1, "B") {
		return fmt.Errorf("want projection child Sort(B#1 ASC) owned by its input edge")
	}
	filter, ok := benchmarkSeedChild(sort.GetInner()).(*expressions.LogicalFilterExpression)
	if !ok {
		return fmt.Errorf("want Sort child Filter")
	}
	q = filter.GetInner()
	ps := filter.GetPredicates()
	if len(ps) != 2 || !benchmarkPredicateIs(ps[0], q, 0, "A", predicates.ComparisonEquals, 1) ||
		!benchmarkPredicateIs(ps[1], q, 1, "B", predicates.ComparisonGreaterThan, 10) {
		return fmt.Errorf("want Filter(A#0 = int64(1), B#1 > int64(10)) owned by its input edge")
	}
	if !benchmarkScanSeedIs(benchmarkSeedChild(q), "T", "A", "B") {
		return fmt.Errorf("want Filter child Scan(T) over (A, B)")
	}
	return nil
}

func benchmarkIndexIs(idx *plans.RecordQueryIndexPlan, index string, columns ...string) bool {
	return idx != nil && idx.GetIndexName() == index && !idx.IsReverse() &&
		slices.Equal(idx.GetRecordTypes(), []string{"T"}) && slices.Equal(idx.GetColumnNames(), columns)
}

// Check the selected covering leaf and the readers that actually populate its
// rows. A bare index plan can carry the same entry reader, yet fetch base rows.
func benchmarkCoveringIndex(plan plans.RecordQueryPlan, index string, columns ...string) (*plans.RecordQueryIndexPlan, error) {
	cover, ok := plan.(*plans.RecordQueryCoveringIndexPlan)
	if !ok {
		return nil, fmt.Errorf("want covering scan of %s without a fetch, got %T", index, plan)
	}
	idx := cover.GetIndexPlan()
	if !benchmarkIndexIs(idx, index, columns...) || !slices.Equal(cover.GetCoveringColumns(), columns) {
		return nil, fmt.Errorf("want forward covering scan of %s with keys %v", index, columns)
	}
	reader := idx.GetEntryReader()
	if reader == nil || len(reader.Fields) != len(columns) {
		return nil, fmt.Errorf("covering scan must read %v from the index entry", columns)
	}
	for i, col := range columns {
		field := reader.Fields[i]
		entry, ok := field.Value.(*values.IndexEntryObjectValue)
		if !ok || field.Name != col || entry.IndexEntryAlias != values.CurrentCorrelation() ||
			entry.Source != values.TupleSourceKey || !slices.Equal(entry.OrdinalPath, []int{i}) ||
			!values.NullableLong.Equals(entry.Type()) {
			return nil, fmt.Errorf("want covering field %s from entry key ordinal %d", col, i)
		}
	}
	return idx, nil
}

func checkBenchmarkIndexBoundsResult(plan plans.RecordQueryPlan) error {
	projection, ok := plan.(*plans.RecordQueryMapPlan)
	if !ok || !benchmarkABProjectionIs(projection.GetResultValue(), projection.GetInnerQuantifier()) {
		return fmt.Errorf("want Map reading both input columns A#0 and B#1")
	}
	idx, err := benchmarkCoveringIndex(projection.GetInner(), "T$a_b", "A", "B")
	if err != nil {
		return err
	}
	rs := idx.GetScanComparisons()
	if len(rs) != 2 || rs[0] == nil || !rs[0].IsEquality() || rs[1] == nil || !rs[1].IsInequality() {
		return fmt.Errorf("want two bounds: equality on A and inequality on B")
	}
	if !benchmarkComparisonIs(rs[0].GetEqualityComparison(), predicates.ComparisonEquals, 1) {
		return fmt.Errorf("want A = int64(1)")
	}
	inequalities := rs[1].GetInequalityComparisons()
	if len(inequalities) != 1 || !benchmarkComparisonIs(inequalities[0], predicates.ComparisonGreaterThan, 10) {
		return fmt.Errorf("want only B > int64(10)")
	}
	return nil
}

func benchmarkAggregationIs(keys []values.Value, specs []expressions.AggregateSpec, alias values.CorrelationIdentifier) bool {
	return len(keys) == 1 && benchmarkFieldOf(keys[0], alias, 0, "REGION") &&
		len(specs) == 1 && specs[0].Function == expressions.AggCount && specs[0].OperandName == "ID" &&
		benchmarkFieldOf(specs[0].Operand, alias, 1, "ID")
}

func checkBenchmarkAggregationSeed(ref *expressions.Reference, sorted bool) error {
	gb, ok := benchmarkSeedMember(ref).(*expressions.GroupByExpression)
	if !ok || !benchmarkAggregationIs(gb.GetGroupingKeys(), gb.GetAggregates(), gb.GetInner().GetAlias()) {
		return fmt.Errorf("want GroupBy(REGION#0, COUNT(ID#1)) owned by its input edge")
	}
	child := benchmarkSeedChild(gb.GetInner())
	if sorted {
		sort, ok := child.(*expressions.LogicalSortExpression)
		if !ok || !benchmarkSortKeyIs(sort, 0, "REGION") {
			return fmt.Errorf("want GroupBy child Sort(REGION#0 ASC) owned by its input edge")
		}
		child = benchmarkSeedChild(sort.GetInner())
	}
	if !benchmarkScanSeedIs(child, "T", "REGION", "ID") {
		return fmt.Errorf("want Scan(T) over (REGION, ID) directly under %s", map[bool]string{true: "Sort", false: "GroupBy"}[sorted])
	}
	return nil
}

func checkBenchmarkAggregationResult(plan plans.RecordQueryPlan, fromIndex bool) error {
	agg, ok := plan.(*plans.RecordQueryStreamingAggregationPlan)
	if !ok || !benchmarkAggregationIs(agg.GetGroupingKeys(), agg.GetAggregates(), values.CurrentCorrelation()) {
		return fmt.Errorf("want streaming COUNT(ID#1) grouped by REGION#0, reading the current row")
	}
	var idx *plans.RecordQueryIndexPlan
	if fromIndex {
		var err error
		idx, err = benchmarkCoveringIndex(agg.GetInner(), "T$region_id", "REGION", "ID")
		if err != nil {
			return err
		}
	} else {
		// The REGION index provides order but not ID; the selected bare scan fetches rows.
		idx, ok = agg.GetInner().(*plans.RecordQueryIndexPlan)
		if !ok || !benchmarkIndexIs(idx, "T$region", "REGION") {
			return fmt.Errorf("want ordered non-covering scan of T$region, got %T", agg.GetInner())
		}
	}
	ranges := idx.GetScanComparisons()
	if len(ranges) != len(idx.GetColumnNames()) {
		return fmt.Errorf("want a full-range scan")
	}
	for _, r := range ranges {
		if r == nil || !r.IsEmpty() {
			return fmt.Errorf("want a full-range scan")
		}
	}
	return nil
}
