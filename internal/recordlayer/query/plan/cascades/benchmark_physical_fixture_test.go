package cascades

import (
	"fmt"
	"slices"
	"strings"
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

func (f benchmarkPhysicalFixture) verify(tb testing.TB, rules []ExpressionRule) {
	tb.Helper()
	ref := f.build()
	if err := f.checkSeed(ref); err != nil {
		tb.Fatalf("logical input: %v", err)
	}
	plan := mustPlanPhysical(tb, fullBenchmarkPlanner(rules, f.ctx), ref)
	if err := f.checkPlan(plan); err != nil {
		tb.Fatalf("selected physical plan %s: %v", plan.Explain(), err)
	}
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

type benchGuardRow struct {
	name string
	want string // substring of the expected error; empty means the checker must accept
	run  func(testing.TB) error
}

func runBenchGuardRows(t *testing.T, rows []benchGuardRow) {
	t.Helper()
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			err := row.run(t)
			switch {
			case row.want == "" && err != nil:
				t.Fatalf("control rejected: %v", err)
			case row.want != "" && err == nil:
				t.Fatalf("accepted a mutant; want error containing %q", row.want)
			case row.want != "" && !strings.Contains(err.Error(), row.want):
				t.Fatalf("error = %q; want it to contain %q", err, row.want)
			}
		})
	}
}

func guardQ(tb testing.TB, e expressions.RelationalExpression, err error) expressions.Quantifier {
	tb.Helper()
	return expressions.ForEachQuantifier(expressions.InitialOf(mustConstruct(tb, e, err)))
}

func guardScanQ(tb testing.TB, table string, row values.Type) expressions.Quantifier {
	tb.Helper()
	return expressions.ForEachQuantifier(expressions.InitialOf(mustFullUnorderedScan(tb, []string{table}, row)))
}

func guardAlso(tb testing.TB, ref *expressions.Reference, e expressions.RelationalExpression) {
	tb.Helper()
	ref.Insert(e)
	if len(ref.AllMembers()) != 2 {
		tb.Fatalf("reference has %d members after inserting an alternative, want 2", len(ref.AllMembers()))
	}
}

func guardCmp(op predicates.ComparisonType, lit any) predicates.Comparison {
	return predicates.NewLiteralComparison(op, lit)
}

// guardRange merges comparisons into one scan range, as the planner does.
func guardRange(cs ...predicates.Comparison) *predicates.ComparisonRange {
	r := predicates.EmptyComparisonRange()
	for i := range cs {
		r = r.Merge(&cs[i]).Range
	}
	return r
}

func guardRealPlan(tb testing.TB, workload benchmarkPhysicalWorkload) plans.RecordQueryPlan {
	tb.Helper()
	f := newBenchmarkPhysicalFixture(tb, workload)
	return mustPlanPhysical(tb, fullBenchmarkPlanner(DefaultExpressionRules(), f.ctx), f.build())
}

// guardFull builds Filter → Distinct → Scan with one knob per checker arm.
type guardFull struct {
	preds                       []predicates.QueryPredicate
	noFilter                    bool
	distincts                   int
	table                       string
	row                         values.Type
	filterEdge, distinctEdge    func(*expressions.Reference) expressions.Quantifier
	extraRootMember, extraChild bool
}

func newGuardFull() guardFull {
	return guardFull{
		preds:     []predicates.QueryPredicate{predicates.NewConstantPredicate(predicates.TriTrue)},
		distincts: 1, table: "Order", row: benchRowType("ID"),
	}
}

func (g guardFull) build(tb testing.TB) *expressions.Reference {
	tb.Helper()
	edge := func(f func(*expressions.Reference) expressions.Quantifier, ref *expressions.Reference) expressions.Quantifier {
		if f == nil {
			return expressions.ForEachQuantifier(ref)
		}
		return f(ref)
	}
	ref := expressions.InitialOf(mustFullUnorderedScan(tb, []string{g.table}, g.row))
	for i := 0; i < g.distincts; i++ {
		d, err := expressions.NewLogicalDistinctExpression(edge(g.distinctEdge, ref))
		ref = expressions.InitialOf(mustConstruct(tb, d, err))
	}
	if g.extraChild {
		guardAlso(tb, ref, mustFullUnorderedScan(tb, []string{"Other"}, g.row))
	}
	if g.noFilter {
		return ref
	}
	f, err := expressions.NewLogicalFilterExpression(g.preds, edge(g.filterEdge, ref))
	root := expressions.InitialOf(mustConstruct(tb, f, err))
	if g.extraRootMember {
		guardAlso(tb, root, mustFullUnorderedScan(tb, []string{"Other"}, g.row))
	}
	return root
}

func guardFullSeedRow(name, want string, mod func(*guardFull)) benchGuardRow {
	return benchGuardRow{name: name, want: want, run: func(tb testing.TB) error {
		g := newGuardFull()
		if mod != nil {
			mod(&g)
		}
		return checkBenchmarkFullPlanSeed(g.build(tb))
	}}
}

func guardFullPlanRow(name, want string, build func(testing.TB) plans.RecordQueryPlan) benchGuardRow {
	return benchGuardRow{name: name, want: want, run: func(tb testing.TB) error {
		return checkBenchmarkFullPlanResult(build(tb))
	}}
}

func guardOrderScan(tb testing.TB, table string, reverse bool, ranges ...*predicates.ComparisonRange) *plans.RecordQueryScanPlan {
	tb.Helper()
	s, err := plans.NewRecordQueryScanPlan([]string{table}, benchRowType("ID"), reverse)
	scan := mustConstruct(tb, s, err)
	if len(ranges) > 0 {
		scan = scan.WithScanComparisons(ranges)
	}
	return scan
}

func guardDistinctOver(tb testing.TB, inner plans.RecordQueryPlan) plans.RecordQueryPlan {
	tb.Helper()
	d, err := plans.NewRecordQueryDistinctPlan(inner)
	return mustConstruct(tb, d, err)
}

func TestBenchmarkFullPlanGuardsReject(t *testing.T) {
	t.Parallel()
	const (
		root   = "want Filter(TRUE) at root"
		lit    = "want literal TRUE filter"
		spine  = "want Filter child Distinct → Scan(Order)"
		atRoot = "want Distinct at root"
		scan   = "want unbounded forward primary scan of Order under Distinct"
	)
	tru := predicates.NewConstantPredicate(predicates.TriTrue)
	other := func(ref *expressions.Reference) expressions.Quantifier {
		return expressions.NamedForEachStrictSingleQuantifier(values.UniqueCorrelationIdentifier(), ref)
	}
	rows := []benchGuardRow{
		{name: "seed control", run: func(tb testing.TB) error { return checkBenchmarkFullPlanSeed(newGuardFull().build(tb)) }},
		{name: "seed real fixture", run: func(tb testing.TB) error { return checkBenchmarkFullPlanSeed(benchFullPlan(tb)) }},
		guardFullSeedRow("seed no filter", root, func(g *guardFull) { g.noFilter = true }),
		guardFullSeedRow("seed two predicates", root, func(g *guardFull) { g.preds = []predicates.QueryPredicate{tru, tru} }),
		guardFullSeedRow("seed several members at the root", root, func(g *guardFull) { g.extraRootMember = true }),
		guardFullSeedRow("seed FALSE filter", lit, func(g *guardFull) {
			g.preds = []predicates.QueryPredicate{predicates.NewConstantPredicate(predicates.TriFalse)}
		}),
		guardFullSeedRow("seed non-constant filter", lit, func(g *guardFull) {
			g.preds = []predicates.QueryPredicate{predicates.NewComparisonPredicate(values.LiteralValue(int64(5)), guardCmp(predicates.ComparisonEquals, int64(5)))}
		}),
		guardFullSeedRow("seed no distinct", spine, func(g *guardFull) { g.distincts = 0 }),
		guardFullSeedRow("seed two distincts", spine, func(g *guardFull) { g.distincts = 2 }),
		guardFullSeedRow("seed several members under filter", spine, func(g *guardFull) { g.extraChild = true }),
		guardFullSeedRow("seed null-on-empty filter edge", spine, func(g *guardFull) {
			g.filterEdge = expressions.ForEachNullOnEmptyQuantifier
		}),
		guardFullSeedRow("seed strict-single filter edge", spine, func(g *guardFull) { g.filterEdge = other }),
		guardFullSeedRow("seed existential filter edge", spine, func(g *guardFull) {
			g.filterEdge = expressions.ExistentialQuantifier
		}),
		guardFullSeedRow("seed null-on-empty scan edge", spine, func(g *guardFull) {
			g.distinctEdge = expressions.ForEachNullOnEmptyQuantifier
		}),
		guardFullSeedRow("seed other table", spine, func(g *guardFull) { g.table = "Other" }),
		guardFullSeedRow("seed two columns", spine, func(g *guardFull) { g.row = benchRowType("ID", "X") }),
		guardFullSeedRow("seed renamed column", spine, func(g *guardFull) { g.row = benchRowType("X") }),
		guardFullSeedRow("seed string column", spine, func(g *guardFull) {
			g.row = &values.RecordType{Fields: []values.Field{{Name: "ID", Ordinal: 0, FieldType: values.NullableString}}}
		}),
		guardFullSeedRow("seed scalar row", spine, func(g *guardFull) { g.row = values.NullableLong }),

		guardFullPlanRow("plan control", "", func(tb testing.TB) plans.RecordQueryPlan {
			return guardDistinctOver(tb, guardOrderScan(tb, "Order", false))
		}),
		guardFullPlanRow("plan real fixture", "", func(tb testing.TB) plans.RecordQueryPlan { return guardRealPlan(tb, benchmarkFullPlan) }),
		guardFullPlanRow("plan scan without distinct", atRoot, func(tb testing.TB) plans.RecordQueryPlan {
			return guardOrderScan(tb, "Order", false)
		}),
		guardFullPlanRow("plan distinct over distinct", scan, func(tb testing.TB) plans.RecordQueryPlan {
			return guardDistinctOver(tb, guardDistinctOver(tb, guardOrderScan(tb, "Order", false)))
		}),
		guardFullPlanRow("plan other table", scan, func(tb testing.TB) plans.RecordQueryPlan {
			return guardDistinctOver(tb, guardOrderScan(tb, "Other", false))
		}),
		guardFullPlanRow("plan reversed scan", scan, func(tb testing.TB) plans.RecordQueryPlan {
			return guardDistinctOver(tb, guardOrderScan(tb, "Order", true))
		}),
		guardFullPlanRow("plan bounded scan", scan, func(tb testing.TB) plans.RecordQueryPlan {
			return guardDistinctOver(tb, guardOrderScan(tb, "Order", false, guardRange(guardCmp(predicates.ComparisonEquals, int64(1)))))
		}),
	}
	runBenchGuardRows(t, rows)
}

// guardAB builds Select(A, B) → Sort(B) → Filter(A = 1, B > 10) → Scan(T) with
// one knob per seed-checker arm.
type guardAB struct {
	table                        string
	row                          values.Type
	noProjection, projPredicate  bool
	projection                   string // "", "swap", "rename", "three", "foreign"
	noSort, noFilter             bool
	sortOrd                      int
	sortReverse, sortTwoKeys     bool
	sortNulls                    *bool
	eq, bound                    predicates.Comparison
	eqOrd, boundOrd              int
	foreignPreds, onlyOne, extra bool
	constantFirst, fieldOperand  bool
}

func newGuardAB() guardAB {
	return guardAB{
		table: "T", row: benchRowType("A", "B"), sortOrd: 1, boundOrd: 1,
		eq: guardCmp(predicates.ComparisonEquals, int64(1)), bound: guardCmp(predicates.ComparisonGreaterThan, int64(10)),
	}
}

func (g guardAB) build(tb testing.TB) *expressions.Reference {
	tb.Helper()
	scanQ := guardScanQ(tb, g.table, g.row)
	foreignQ := guardScanQ(tb, g.table, g.row)
	q := scanQ
	if !g.noFilter {
		src := benchFlowed(tb, scanQ)
		if g.foreignPreds {
			src = benchFlowed(tb, foreignQ)
		}
		ps := []predicates.QueryPredicate{
			predicates.NewComparisonPredicate(benchResolved(tb, src, g.eqOrd), g.eq),
			predicates.NewComparisonPredicate(benchResolved(tb, src, g.boundOrd), g.bound),
		}
		if g.fieldOperand {
			ps[0] = predicates.NewComparisonPredicate(benchResolved(tb, src, g.eqOrd),
				predicates.Comparison{Type: predicates.ComparisonEquals, Operand: benchResolved(tb, src, 1)})
		}
		if g.constantFirst {
			ps[0] = predicates.NewConstantPredicate(predicates.TriTrue)
		}
		if g.onlyOne {
			ps = ps[:1]
		}
		if g.extra {
			ps = append(ps, predicates.NewComparisonPredicate(benchResolved(tb, src, 0), guardCmp(predicates.ComparisonLessThan, int64(99))))
		}
		f, err := expressions.NewLogicalFilterExpression(ps, scanQ)
		q = guardQ(tb, f, err)
	}
	if !g.noSort {
		key := expressions.SortKey{Value: benchResolved(tb, benchFlowed(tb, q), g.sortOrd), Reverse: g.sortReverse, NullsFirst: g.sortNulls}
		keys := []expressions.SortKey{key}
		if g.sortTwoKeys {
			keys = append(keys, expressions.SortKey{Value: benchResolved(tb, benchFlowed(tb, q), 0)})
		}
		s, err := expressions.NewLogicalSortExpression(keys, q)
		q = guardQ(tb, s, err)
		if g.noProjection {
			return q.GetRangesOver()
		}
	}
	out := benchFlowed(tb, q)
	if g.projection == "foreign" {
		out = benchFlowed(tb, foreignQ)
	}
	a, b := benchResolved(tb, out, 0), benchResolved(tb, out, 1)
	fields := []values.RecordConstructorField{{Name: "A", Value: a}, {Name: "B", Value: b}}
	switch g.projection {
	case "swap":
		fields = []values.RecordConstructorField{{Name: "A", Value: b}, {Name: "B", Value: a}}
	case "rename":
		fields[1].Name = "X"
	case "three":
		fields = append(fields, values.RecordConstructorField{Name: "C", Value: a})
	}
	var preds []predicates.QueryPredicate
	if g.projPredicate {
		preds = []predicates.QueryPredicate{predicates.NewConstantPredicate(predicates.TriTrue)}
	}
	sel, err := expressions.NewSelectExpression(values.NewRecordConstructorValue(fields...), []expressions.Quantifier{q}, preds)
	return expressions.InitialOf(mustConstruct(tb, sel, err))
}

func guardABSeedRow(name, want string, mod func(*guardAB)) benchGuardRow {
	return benchGuardRow{name: name, want: want, run: func(tb testing.TB) error {
		g := newGuardAB()
		if mod != nil {
			mod(&g)
		}
		return checkBenchmarkIndexBoundsSeed(g.build(tb))
	}}
}

func TestBenchmarkIndexBoundsSeedGuardsReject(t *testing.T) {
	t.Parallel()
	const (
		proj  = "want a projection of A and B at root"
		own   = "projection must read its own edge's A#0 and B#1"
		sort  = "want projection child Sort(B#1 ASC)"
		fil   = "want Sort child Filter"
		preds = "want Filter(A#0 = int64(1), B#1 > int64(10))"
		scan  = "want Filter child Scan(T) over (A, B)"
	)
	yes := true
	rows := []benchGuardRow{
		guardABSeedRow("control", "", nil),
		{name: "real fixture", run: func(tb testing.TB) error {
			return checkBenchmarkIndexBoundsSeed(benchPlanWithIndexCandidates(tb, benchRowType("A", "B")))
		}},
		guardABSeedRow("no projection", proj, func(g *guardAB) { g.noProjection = true }),
		guardABSeedRow("projection with a predicate", proj, func(g *guardAB) { g.projPredicate = true }),
		guardABSeedRow("swapped projection", own, func(g *guardAB) { g.projection = "swap" }),
		guardABSeedRow("renamed projection", own, func(g *guardAB) { g.projection = "rename" }),
		guardABSeedRow("three-field projection", own, func(g *guardAB) { g.projection = "three" }),
		guardABSeedRow("projection from another edge", own, func(g *guardAB) { g.projection = "foreign" }),
		guardABSeedRow("no sort", sort, func(g *guardAB) { g.noSort = true }),
		guardABSeedRow("sort on A", sort, func(g *guardAB) { g.sortOrd = 0 }),
		guardABSeedRow("descending sort", sort, func(g *guardAB) { g.sortReverse = true }),
		guardABSeedRow("explicit nulls placement", sort, func(g *guardAB) { g.sortNulls = &yes }),
		guardABSeedRow("two sort keys", sort, func(g *guardAB) { g.sortTwoKeys = true }),
		guardABSeedRow("no filter", fil, func(g *guardAB) { g.noFilter = true }),
		guardABSeedRow("A = 2", preds, func(g *guardAB) { g.eq = guardCmp(predicates.ComparisonEquals, int64(2)) }),
		guardABSeedRow("B >= 10", preds, func(g *guardAB) { g.bound = guardCmp(predicates.ComparisonGreaterThanEq, int64(10)) }),
		guardABSeedRow("B > 11", preds, func(g *guardAB) { g.bound = guardCmp(predicates.ComparisonGreaterThan, int64(11)) }),
		guardABSeedRow("string literal", preds, func(g *guardAB) { g.eq = guardCmp(predicates.ComparisonEquals, "1") }),
		guardABSeedRow("float literal", preds, func(g *guardAB) { g.eq = guardCmp(predicates.ComparisonEquals, float64(1)) }),
		guardABSeedRow("bound parameter", preds, func(g *guardAB) { g.eq.ParameterName = "p" }),
		guardABSeedRow("non-constant operand", preds, func(g *guardAB) { g.fieldOperand = true }),
		guardABSeedRow("predicate on B first", preds, func(g *guardAB) { g.eqOrd, g.boundOrd = 1, 0 }),
		guardABSeedRow("predicate from another edge", preds, func(g *guardAB) { g.foreignPreds = true }),
		guardABSeedRow("constant instead of comparison", preds, func(g *guardAB) { g.constantFirst = true }),
		guardABSeedRow("one predicate", preds, func(g *guardAB) { g.onlyOne = true }),
		guardABSeedRow("three predicates", preds, func(g *guardAB) { g.extra = true }),
		guardABSeedRow("other table", scan, func(g *guardAB) { g.table = "U" }),
		guardABSeedRow("three columns", scan, func(g *guardAB) { g.row = benchRowType("A", "B", "C") }),
		guardABSeedRow("string key column", own, func(g *guardAB) {
			g.row = &values.RecordType{Fields: []values.Field{
				{Name: "A", Ordinal: 0, FieldType: values.NullableString}, {Name: "B", Ordinal: 1, FieldType: values.NullableLong},
			}}
		}),
		guardABSeedRow("renamed key column", own, func(g *guardAB) { g.row = benchRowType("A", "C") }),
	}
	runBenchGuardRows(t, rows)
}

func guardEntryField(tb testing.TB, name string, alias values.CorrelationIdentifier, src values.TupleSource, path []int, typ values.Type) values.RecordConstructorField {
	tb.Helper()
	v, err := values.NewIndexEntryObjectValue(alias, src, path, typ)
	return values.RecordConstructorField{Name: name, Value: mustConstruct(tb, v, err)}
}

func guardCover(tb testing.TB, idx *plans.RecordQueryIndexPlan) *plans.RecordQueryCoveringIndexPlan {
	tb.Helper()
	c, err := plans.NewRecordQueryCoveringIndexPlan(idx)
	return mustConstruct(tb, c, err)
}

// guardIndexClone rebuilds idx under another name, record type or direction,
// keeping its columns and entry reader.
func guardIndexClone(tb testing.TB, idx *plans.RecordQueryIndexPlan, name string, types []string, reverse bool) *plans.RecordQueryIndexPlan {
	tb.Helper()
	c, err := plans.NewRecordQueryIndexPlan(name, idx.GetScanComparisons(), types, idx.GetFlowedType(), reverse)
	return mustConstruct(tb, c, err).
		WithIndexMetadata(idx.GetColumnNames(), idx.GetPKColumnNames(), idx.IsUnique()).
		WithEntryReader(idx.GetEntryReader())
}

func guardReader(fields ...values.RecordConstructorField) *values.RecordConstructorValue {
	return values.NewRecordConstructorValue(fields...)
}

func TestBenchmarkIndexBoundsResultGuardsReject(t *testing.T) {
	t.Parallel()
	const (
		mapRow   = "want Map reading both input columns A#0 and B#1"
		noFetch  = "want covering scan of T$a_b without a fetch"
		identity = "want forward covering scan of T$a_b with keys [A B]"
		reader   = "covering scan must read [A B] from the index entry"
		entry    = "want covering field"
		shape    = "want two bounds: equality on A and inequality on B"
		eq       = "want A = int64(1)"
		ineq     = "want only B > int64(10)"
	)
	realMap := func(tb testing.TB) (*plans.RecordQueryMapPlan, *plans.RecordQueryIndexPlan) {
		tb.Helper()
		m, ok := guardRealPlan(tb, benchmarkIndexBounds).(*plans.RecordQueryMapPlan)
		if !ok {
			tb.Fatalf("real index-bounds plan is not a Map")
		}
		return m, m.GetInner().(*plans.RecordQueryCoveringIndexPlan).GetIndexPlan()
	}
	mapOver := func(tb testing.TB, inner plans.RecordQueryPlan) plans.RecordQueryPlan {
		tb.Helper()
		m, _ := realMap(tb)
		q := plans.QuantifierOverPlan(inner).WithAlias(m.GetInnerQuantifier().GetAlias())
		re, err := m.WithQuantifiers([]expressions.Quantifier{q})
		return mustConstruct(tb, re, err).(plans.RecordQueryPlan)
	}
	mapProjecting := func(tb testing.TB, project func(m *plans.RecordQueryMapPlan, a, b values.Value) values.Value) plans.RecordQueryPlan {
		tb.Helper()
		m, _ := realMap(tb)
		fs := m.GetResultValue().(*values.RecordConstructorValue).Fields
		out, err := plans.NewRecordQueryMapPlanFromQuantifier(m.GetInnerQuantifier(), project(m, fs[0].Value, fs[1].Value))
		return mustConstruct(tb, out, err)
	}
	withIndex := func(mod func(tb testing.TB, idx *plans.RecordQueryIndexPlan) *plans.RecordQueryIndexPlan) func(testing.TB) plans.RecordQueryPlan {
		return func(tb testing.TB) plans.RecordQueryPlan {
			_, idx := realMap(tb)
			return mapOver(tb, guardCover(tb, mod(tb, idx)))
		}
	}
	withRanges := func(rs ...*predicates.ComparisonRange) func(testing.TB) plans.RecordQueryPlan {
		return withIndex(func(_ testing.TB, idx *plans.RecordQueryIndexPlan) *plans.RecordQueryIndexPlan {
			return idx.WithScanComparisons(rs)
		})
	}
	withReader := func(fields func(tb testing.TB, real []values.RecordConstructorField) []values.RecordConstructorField) func(testing.TB) plans.RecordQueryPlan {
		return withIndex(func(tb testing.TB, idx *plans.RecordQueryIndexPlan) *plans.RecordQueryIndexPlan {
			return idx.WithEntryReader(guardReader(fields(tb, idx.GetEntryReader().Fields)...))
		})
	}
	cur, key := values.CurrentCorrelation(), values.TupleSourceKey
	entryRow := func(name string, alias values.CorrelationIdentifier, src values.TupleSource, path []int, typ values.Type) func(testing.TB, []values.RecordConstructorField) []values.RecordConstructorField {
		return func(tb testing.TB, real []values.RecordConstructorField) []values.RecordConstructorField {
			return []values.RecordConstructorField{guardEntryField(tb, name, alias, src, path, typ), real[1]}
		}
	}
	row := func(name, want string, build func(testing.TB) plans.RecordQueryPlan) benchGuardRow {
		return benchGuardRow{name: name, want: want, run: func(tb testing.TB) error {
			return checkBenchmarkIndexBoundsResult(build(tb))
		}}
	}
	eq1, gt10 := guardCmp(predicates.ComparisonEquals, int64(1)), guardCmp(predicates.ComparisonGreaterThan, int64(10))
	rows := []benchGuardRow{
		row("real plan", "", func(tb testing.TB) plans.RecordQueryPlan { return guardRealPlan(tb, benchmarkIndexBounds) }),
		row("rebuilt control", "", withIndex(func(_ testing.TB, idx *plans.RecordQueryIndexPlan) *plans.RecordQueryIndexPlan { return idx })),
		row("covering plan without Map", mapRow, func(tb testing.TB) plans.RecordQueryPlan {
			m, _ := realMap(tb)
			return m.GetInner()
		}),
		row("swapped projection", mapRow, func(tb testing.TB) plans.RecordQueryPlan {
			return mapProjecting(tb, func(_ *plans.RecordQueryMapPlan, a, b values.Value) values.Value {
				return guardReader(values.RecordConstructorField{Name: "A", Value: b}, values.RecordConstructorField{Name: "B", Value: a})
			})
		}),
		row("renamed projection", mapRow, func(tb testing.TB) plans.RecordQueryPlan {
			return mapProjecting(tb, func(_ *plans.RecordQueryMapPlan, a, b values.Value) values.Value {
				return guardReader(values.RecordConstructorField{Name: "A", Value: a}, values.RecordConstructorField{Name: "X", Value: b})
			})
		}),
		row("one-field projection", mapRow, func(tb testing.TB) plans.RecordQueryPlan {
			return mapProjecting(tb, func(_ *plans.RecordQueryMapPlan, a, _ values.Value) values.Value {
				return guardReader(values.RecordConstructorField{Name: "A", Value: a})
			})
		}),
		row("projection from another edge", mapRow, func(tb testing.TB) plans.RecordQueryPlan {
			return mapProjecting(tb, func(m *plans.RecordQueryMapPlan, _, _ values.Value) values.Value {
				other := benchFlowed(tb, plans.QuantifierOverPlan(m.GetInner()))
				return guardReader(values.RecordConstructorField{Name: "A", Value: benchResolved(tb, other, 0)},
					values.RecordConstructorField{Name: "B", Value: benchResolved(tb, other, 1)})
			})
		}),
		row("non-record projection", mapRow, func(tb testing.TB) plans.RecordQueryPlan {
			return mapProjecting(tb, func(_ *plans.RecordQueryMapPlan, a, _ values.Value) values.Value { return a })
		}),
		row("bare index plan", noFetch, func(tb testing.TB) plans.RecordQueryPlan {
			_, idx := realMap(tb)
			return mapOver(tb, idx)
		}),
		row("other index name", identity, withIndex(func(tb testing.TB, idx *plans.RecordQueryIndexPlan) *plans.RecordQueryIndexPlan {
			return guardIndexClone(tb, idx, "T$other", idx.GetRecordTypes(), false)
		})),
		row("reversed index", identity, withIndex(func(tb testing.TB, idx *plans.RecordQueryIndexPlan) *plans.RecordQueryIndexPlan {
			return guardIndexClone(tb, idx, idx.GetIndexName(), idx.GetRecordTypes(), true)
		})),
		row("other record type", identity, withIndex(func(tb testing.TB, idx *plans.RecordQueryIndexPlan) *plans.RecordQueryIndexPlan {
			return guardIndexClone(tb, idx, idx.GetIndexName(), []string{"U"}, false)
		})),
		row("narrowed key columns", identity, withIndex(func(_ testing.TB, idx *plans.RecordQueryIndexPlan) *plans.RecordQueryIndexPlan {
			return idx.WithIndexMetadata([]string{"A"}, idx.GetPKColumnNames(), idx.IsUnique())
		})),
		row("extra covered value column", identity, withIndex(func(_ testing.TB, idx *plans.RecordQueryIndexPlan) *plans.RecordQueryIndexPlan {
			return idx.WithValueColumnNames([]string{"X"})
		})),
		row("no entry reader", reader, withIndex(func(_ testing.TB, idx *plans.RecordQueryIndexPlan) *plans.RecordQueryIndexPlan {
			return idx.WithEntryReader(nil)
		})),
		row("one-field entry reader", reader, withReader(func(_ testing.TB, real []values.RecordConstructorField) []values.RecordConstructorField {
			return real[:1]
		})),
		row("entry field not from the entry", entry, withReader(func(tb testing.TB, real []values.RecordConstructorField) []values.RecordConstructorField {
			return []values.RecordConstructorField{{Name: "A", Value: values.LiteralValue(int64(1))}, real[1]}
		})),
		row("entry field renamed", entry, withReader(entryRow("X", cur, key, []int{0}, values.NullableLong))),
		row("entry from another alias", entry, withReader(func(tb testing.TB, real []values.RecordConstructorField) []values.RecordConstructorField {
			return entryRow("A", values.UniqueCorrelationIdentifier(), key, []int{0}, values.NullableLong)(tb, real)
		})),
		row("entry from the value tuple", entry, withReader(entryRow("A", cur, values.TupleSourceValue, []int{0}, values.NullableLong))),
		row("entry at the wrong ordinal", entry, withReader(entryRow("A", cur, key, []int{1}, values.NullableLong))),
		row("entry of the wrong type", entry, withReader(entryRow("A", cur, key, []int{0}, values.NullableString))),
		row("no bounds", shape, withRanges()),
		row("one bound", shape, withRanges(guardRange(eq1))),
		row("three bounds", shape, withRanges(guardRange(eq1), guardRange(gt10), guardRange(gt10))),
		row("nil first bound", shape, withRanges(nil, guardRange(gt10))),
		row("empty first bound", shape, withRanges(guardRange(), guardRange(gt10))),
		row("inequality first", shape, withRanges(guardRange(gt10), guardRange(gt10))),
		row("nil second bound", shape, withRanges(guardRange(eq1), nil)),
		row("equality second", shape, withRanges(guardRange(eq1), guardRange(eq1))),
		row("A = 2", eq, withRanges(guardRange(guardCmp(predicates.ComparisonEquals, int64(2))), guardRange(gt10))),
		row("A = string", eq, withRanges(guardRange(guardCmp(predicates.ComparisonEquals, "1")), guardRange(gt10))),
		row("A bound by parameter", eq, withRanges(guardRange(predicates.Comparison{
			Type: predicates.ComparisonEquals, Operand: values.LiteralValue(int64(1)), ParameterName: "p",
		}), guardRange(gt10))),
		row("A compared to a column", eq, withRanges(guardRange(predicates.Comparison{
			Type: predicates.ComparisonEquals, Operand: guardEntryField(t, "A", cur, key, []int{0}, values.NullableLong).Value,
		}), guardRange(gt10))),
		row("B >= 10", ineq, withRanges(guardRange(eq1), guardRange(guardCmp(predicates.ComparisonGreaterThanEq, int64(10))))),
		row("B > 11", ineq, withRanges(guardRange(eq1), guardRange(guardCmp(predicates.ComparisonGreaterThan, int64(11))))),
		row("B < 10", ineq, withRanges(guardRange(eq1), guardRange(guardCmp(predicates.ComparisonLessThan, int64(10))))),
		row("B > 10 and B < 20", ineq, withRanges(guardRange(eq1), guardRange(gt10, guardCmp(predicates.ComparisonLessThan, int64(20))))),
		{name: "covering plan with no index", want: identity, run: func(testing.TB) error {
			_, err := benchmarkCoveringIndex(&plans.RecordQueryCoveringIndexPlan{}, "T$a_b", "A", "B")
			return err
		}},
	}
	runBenchGuardRows(t, rows)
}

// guardAgg builds GroupBy(REGION, COUNT(ID)) over an optional Sort(REGION) over
// Scan(T), with one knob per seed-checker arm.
type guardAgg struct {
	table                              string
	row                                values.Type
	sorted, sortReverse, sortTwoKeys   bool
	doubleSort                         bool
	sortOrd                            int
	sortNulls                          *bool
	keyOrds                            []int
	nestedKey, literalOperand, foreign bool
	extraRootMember                    bool
	fn                                 expressions.AggregateFunction
	operandOrd, aggs                   int
	operandName                        string
}

func newGuardAgg(sorted bool) guardAgg {
	return guardAgg{
		table: "T", row: benchRowType("REGION", "ID"), sorted: sorted, keyOrds: []int{0},
		fn: expressions.AggCount, operandOrd: 1, operandName: "ID", aggs: 1,
	}
}

func (g guardAgg) build(tb testing.TB) *expressions.Reference {
	tb.Helper()
	scanQ := guardScanQ(tb, g.table, g.row)
	foreignQ := guardScanQ(tb, g.table, g.row)
	q := scanQ
	for n := 0; g.sorted && n < 1+btoi(g.doubleSort); n++ {
		flow := benchFlowed(tb, q)
		keys := []expressions.SortKey{{Value: benchResolved(tb, flow, g.sortOrd), Reverse: g.sortReverse, NullsFirst: g.sortNulls}}
		if g.sortTwoKeys {
			keys = append(keys, expressions.SortKey{Value: benchResolved(tb, flow, 1)})
		}
		s, err := expressions.NewLogicalSortExpression(keys, q)
		q = guardQ(tb, s, err)
	}
	src := benchFlowed(tb, q)
	if g.foreign {
		src = benchFlowed(tb, foreignQ)
	}
	var keys []values.Value
	for _, ord := range g.keyOrds {
		keys = append(keys, benchResolved(tb, src, ord))
	}
	if g.nestedKey {
		nested, err := values.ResolveFieldOrdinals(src, []int{0, 0})
		keys[0] = mustConstruct(tb, nested, err)
	}
	var specs []expressions.AggregateSpec
	for i := 0; i < g.aggs; i++ {
		spec := expressions.AggregateSpec{Function: g.fn, Operand: benchResolved(tb, src, g.operandOrd), OperandName: g.operandName}
		if g.literalOperand {
			spec.Operand = &values.ConstantValue{Value: int64(1), Typ: values.NullableLong}
		}
		if i > 0 {
			spec.Alias = fmt.Sprintf("agg%d", i)
		}
		specs = append(specs, spec)
	}
	gb, err := expressions.NewGroupByExpression(keys, specs, q)
	root := expressions.InitialOf(mustConstruct(tb, gb, err))
	if g.extraRootMember {
		guardAlso(tb, root, mustFullUnorderedScan(tb, []string{"Other"}, g.row))
	}
	return root
}

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

func guardAggSeedRow(name, want string, checkSorted, built bool, mod func(*guardAgg)) benchGuardRow {
	return benchGuardRow{name: name, want: want, run: func(tb testing.TB) error {
		g := newGuardAgg(built)
		if mod != nil {
			mod(&g)
		}
		return checkBenchmarkAggregationSeed(g.build(tb), checkSorted)
	}}
}

func TestBenchmarkAggregationSeedGuardsReject(t *testing.T) {
	t.Parallel()
	const (
		group = "want GroupBy(REGION#0, COUNT(ID#1)) owned by its input edge"
		sort  = "want GroupBy child Sort(REGION#0 ASC) owned by its input edge"
		scan  = "want Scan(T) over (REGION, ID) directly under"
	)
	yes := true
	nested := &values.RecordType{Fields: []values.Field{
		{Name: "REGION", Ordinal: 0, FieldType: &values.RecordType{Fields: []values.Field{{Name: "X", Ordinal: 0, FieldType: values.NullableLong}}}},
		{Name: "ID", Ordinal: 1, FieldType: values.NullableLong},
	}}
	rows := []benchGuardRow{
		guardAggSeedRow("sorted control", "", true, true, nil),
		guardAggSeedRow("unsorted control", "", false, false, nil),
		{name: "sorted real fixture", run: func(tb testing.TB) error {
			return checkBenchmarkAggregationSeed(benchPlanAggregation(tb, benchRowType("REGION", "ID"), true), true)
		}},
		{name: "unsorted real fixture", run: func(tb testing.TB) error {
			return checkBenchmarkAggregationSeed(benchPlanAggregation(tb, benchRowType("REGION", "ID"), false), false)
		}},
		{name: "scan at the root", want: group, run: func(tb testing.TB) error {
			return checkBenchmarkAggregationSeed(expressions.InitialOf(mustFullUnorderedScan(tb, []string{"T"}, benchRowType("REGION", "ID"))), false)
		}},
		guardAggSeedRow("several members at the root", group, false, false, func(g *guardAgg) { g.extraRootMember = true }),
		guardAggSeedRow("group by ID", group, false, false, func(g *guardAgg) { g.keyOrds = []int{1} }),
		guardAggSeedRow("two grouping keys", group, false, false, func(g *guardAgg) { g.keyOrds = []int{0, 1} }),
		guardAggSeedRow("nested grouping key", group, false, false, func(g *guardAgg) { g.row, g.nestedKey = nested, true }),
		guardAggSeedRow("grouping key from another edge", group, false, false, func(g *guardAgg) { g.foreign = true }),
		guardAggSeedRow("string grouping column", group, false, false, func(g *guardAgg) {
			g.row = &values.RecordType{Fields: []values.Field{
				{Name: "REGION", Ordinal: 0, FieldType: values.NullableString}, {Name: "ID", Ordinal: 1, FieldType: values.NullableLong},
			}}
		}),
		guardAggSeedRow("anonymous grouping column", group, false, false, func(g *guardAgg) { g.row = benchRowType("", "ID") }),
		guardAggSeedRow("renamed grouping column", group, false, false, func(g *guardAgg) { g.row = benchRowType("R", "ID") }),
		guardAggSeedRow("SUM", group, false, false, func(g *guardAgg) { g.fn = expressions.AggSum }),
		guardAggSeedRow("operand name", group, false, false, func(g *guardAgg) { g.operandName = "X" }),
		guardAggSeedRow("operand on REGION", group, false, false, func(g *guardAgg) { g.operandOrd = 0 }),
		guardAggSeedRow("literal operand", group, false, false, func(g *guardAgg) { g.literalOperand = true }),
		guardAggSeedRow("two aggregates", group, false, false, func(g *guardAgg) { g.aggs = 2 }),
		guardAggSeedRow("sorted seed without sort", sort, true, false, nil),
		guardAggSeedRow("sort on ID", sort, true, true, func(g *guardAgg) { g.sortOrd = 1 }),
		guardAggSeedRow("descending sort", sort, true, true, func(g *guardAgg) { g.sortReverse = true }),
		guardAggSeedRow("explicit nulls placement", sort, true, true, func(g *guardAgg) { g.sortNulls = &yes }),
		guardAggSeedRow("two sort keys", sort, true, true, func(g *guardAgg) { g.sortTwoKeys = true }),
		guardAggSeedRow("sort under the sorted seed's sort", scan, true, true, func(g *guardAgg) { g.doubleSort = true }),
		guardAggSeedRow("unsorted seed with a sort", scan, false, true, nil),
		guardAggSeedRow("other table", scan, false, false, func(g *guardAgg) { g.table = "U" }),
		guardAggSeedRow("three columns", scan, true, true, func(g *guardAgg) { g.row = benchRowType("REGION", "ID", "X") }),
	}
	runBenchGuardRows(t, rows)
}

func TestBenchmarkAggregationResultGuardsReject(t *testing.T) {
	t.Parallel()
	const (
		agg      = "want streaming COUNT(ID#1) grouped by REGION#0, reading the current row"
		bare     = "want ordered non-covering scan of T$region"
		identity = "want forward covering scan of T$region_id with keys [REGION ID]"
		reader   = "covering scan must read [REGION ID] from the index entry"
		noFetch  = "want covering scan of T$region_id without a fetch"
		full     = "want a full-range scan"
	)
	realAgg := func(tb testing.TB, w benchmarkPhysicalWorkload) *plans.RecordQueryStreamingAggregationPlan {
		tb.Helper()
		a, ok := guardRealPlan(tb, w).(*plans.RecordQueryStreamingAggregationPlan)
		if !ok {
			tb.Fatalf("real plan of workload %d is not a streaming aggregation", w)
		}
		return a
	}
	indexOf := func(p plans.RecordQueryPlan) *plans.RecordQueryIndexPlan {
		if c, ok := p.(*plans.RecordQueryCoveringIndexPlan); ok {
			return c.GetIndexPlan()
		}
		return p.(*plans.RecordQueryIndexPlan)
	}
	// Re-root the real aggregation over a mutated copy of its own index scan.
	over := func(w benchmarkPhysicalWorkload, mod func(tb testing.TB, idx *plans.RecordQueryIndexPlan) plans.RecordQueryPlan) func(testing.TB) plans.RecordQueryPlan {
		return func(tb testing.TB) plans.RecordQueryPlan {
			a := realAgg(tb, w)
			re, err := a.WithQuantifiers([]expressions.Quantifier{plans.QuantifierOverPlan(mod(tb, indexOf(a.GetInner())))})
			return mustConstruct(tb, re, err).(plans.RecordQueryPlan)
		}
	}
	planned := func(w benchmarkPhysicalWorkload, mod func(*guardAgg)) func(testing.TB) plans.RecordQueryPlan {
		return func(tb testing.TB) plans.RecordQueryPlan {
			g := newGuardAgg(w == benchmarkSortedAggregation)
			mod(&g)
			return mustPlanPhysical(tb, fullBenchmarkPlanner(DefaultExpressionRules(), newBenchmarkPhysicalFixture(tb, w).ctx), g.build(tb))
		}
	}
	real := func(w benchmarkPhysicalWorkload) func(testing.TB) plans.RecordQueryPlan {
		return func(tb testing.TB) plans.RecordQueryPlan { return guardRealPlan(tb, w) }
	}
	row := func(name, want string, fromIndex bool, build func(testing.TB) plans.RecordQueryPlan) benchGuardRow {
		return benchGuardRow{name: name, want: want, run: func(tb testing.TB) error {
			return checkBenchmarkAggregationResult(build(tb), fromIndex)
		}}
	}
	same := func(_ testing.TB, idx *plans.RecordQueryIndexPlan) plans.RecordQueryPlan { return idx }
	clone := func(name string, types []string, reverse bool) func(testing.TB, *plans.RecordQueryIndexPlan) plans.RecordQueryPlan {
		return func(tb testing.TB, idx *plans.RecordQueryIndexPlan) plans.RecordQueryPlan {
			return guardIndexClone(tb, idx, name, types, reverse)
		}
	}
	covered := func(mod func(testing.TB, *plans.RecordQueryIndexPlan) *plans.RecordQueryIndexPlan) func(testing.TB, *plans.RecordQueryIndexPlan) plans.RecordQueryPlan {
		return func(tb testing.TB, idx *plans.RecordQueryIndexPlan) plans.RecordQueryPlan {
			return guardCover(tb, mod(tb, idx))
		}
	}
	eq1 := guardRange(guardCmp(predicates.ComparisonEquals, int64(1)))
	sorted, byIndex := benchmarkSortedAggregation, benchmarkIndexAggregation
	rows := []benchGuardRow{
		row("sorted real plan", "", false, real(sorted)),
		row("index real plan", "", true, real(byIndex)),
		row("sorted rebuilt control", "", false, over(sorted, same)),
		row("index rebuilt control", "", true, over(byIndex, covered(func(_ testing.TB, idx *plans.RecordQueryIndexPlan) *plans.RecordQueryIndexPlan { return idx }))),
		row("scan instead of aggregation", agg, false, func(tb testing.TB) plans.RecordQueryPlan { return guardOrderScan(tb, "T", false) }),
		row("index plan without aggregation", agg, true, func(tb testing.TB) plans.RecordQueryPlan { return guardOrderScan(tb, "T", false) }),
		row("grouped by ID", agg, false, planned(sorted, func(g *guardAgg) { g.keyOrds = []int{1} })),
		row("two grouping keys", agg, true, planned(byIndex, func(g *guardAgg) { g.keyOrds = []int{0, 1} })),
		row("SUM", agg, false, planned(sorted, func(g *guardAgg) { g.fn = expressions.AggSum })),
		row("operand name", agg, true, planned(byIndex, func(g *guardAgg) { g.operandName = "X" })),
		row("COUNT(REGION)", agg, false, planned(sorted, func(g *guardAgg) { g.operandOrd = 0 })),
		row("two aggregates", agg, true, planned(byIndex, func(g *guardAgg) { g.aggs = 2 })),
		row("covering scan where bare is required", bare, false, real(byIndex)),
		row("bare scan where covering is required", noFetch, true, real(sorted)),
		row("other index name", bare, false, over(sorted, clone("T$other", []string{"T"}, false))),
		row("reversed index", bare, false, over(sorted, clone("T$region", []string{"T"}, true))),
		row("other record type", bare, false, over(sorted, clone("T$region", []string{"U"}, false))),
		row("wider key columns", bare, false, over(sorted, func(_ testing.TB, idx *plans.RecordQueryIndexPlan) plans.RecordQueryPlan {
			return idx.WithIndexMetadata([]string{"REGION", "ID"}, idx.GetPKColumnNames(), idx.IsUnique())
		})),
		row("bounded bare scan", full, false, over(sorted, func(_ testing.TB, idx *plans.RecordQueryIndexPlan) plans.RecordQueryPlan {
			return idx.WithScanComparisons([]*predicates.ComparisonRange{eq1})
		})),
		row("bare scan with no ranges", full, false, over(sorted, func(_ testing.TB, idx *plans.RecordQueryIndexPlan) plans.RecordQueryPlan {
			return idx.WithScanComparisons(nil)
		})),
		row("bare scan with nil range", full, false, over(sorted, func(_ testing.TB, idx *plans.RecordQueryIndexPlan) plans.RecordQueryPlan {
			return idx.WithScanComparisons([]*predicates.ComparisonRange{nil})
		})),
		row("other covering index name", identity, true, over(byIndex, covered(func(tb testing.TB, idx *plans.RecordQueryIndexPlan) *plans.RecordQueryIndexPlan {
			return guardIndexClone(tb, idx, "T$other", idx.GetRecordTypes(), false)
		}))),
		row("reversed covering index", identity, true, over(byIndex, covered(func(tb testing.TB, idx *plans.RecordQueryIndexPlan) *plans.RecordQueryIndexPlan {
			return guardIndexClone(tb, idx, idx.GetIndexName(), idx.GetRecordTypes(), true)
		}))),
		row("covering scan without entry reader", reader, true, over(byIndex, covered(func(_ testing.TB, idx *plans.RecordQueryIndexPlan) *plans.RecordQueryIndexPlan {
			return idx.WithEntryReader(nil)
		}))),
		row("bounded covering scan", full, true, over(byIndex, covered(func(_ testing.TB, idx *plans.RecordQueryIndexPlan) *plans.RecordQueryIndexPlan {
			return idx.WithScanComparisons([]*predicates.ComparisonRange{eq1, guardRange()})
		}))),
		row("covering scan with a nil range", full, true, over(byIndex, covered(func(_ testing.TB, idx *plans.RecordQueryIndexPlan) *plans.RecordQueryIndexPlan {
			return idx.WithScanComparisons([]*predicates.ComparisonRange{guardRange(), nil})
		}))),
		row("covering scan with too few ranges", full, true, over(byIndex, covered(func(_ testing.TB, idx *plans.RecordQueryIndexPlan) *plans.RecordQueryIndexPlan {
			return idx.WithScanComparisons([]*predicates.ComparisonRange{guardRange()})
		}))),
	}
	runBenchGuardRows(t, rows)
}
