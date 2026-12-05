package cascades

import (
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/matching"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
)

// Micro-benchmarks for the cascades planner primitives. These aren't
// a performance gate — they exist so Value / predicate / planner
// regressions show up in `just bench` comparisons.
//
// Every benchmark here VALIDATES the work it times. A benchmark that
// discards the result records an excellent number for a regression that
// turns the operation into an instant failure — planning that errors out,
// a rule that stops matching, an exploration that never converges all look
// like speedups. The validation is deliberately split by where it can sit
// without distorting the measurement:
//
//   - Loop-invariant, deterministic operations (Value.Evaluate,
//     predicate Eval, matcher BindMatches over a fixed input) are validated
//     ONCE before b.ResetTimer(). The same input yields the same result on
//     every iteration, so one check proves the whole loop while the timed
//     region keeps doing exactly the measured work and nothing else. This
//     matters at the nanosecond scale these run at, where an in-loop
//     nil-compare would be a measurable fraction of the sample. (The two
//     Simplify benchmarks additionally hoist their per-iteration tree
//     construction into a `build` closure so the pre-loop check builds the
//     same tree the loop does; that adds one call per iteration to both the
//     before and after of any comparison, matching the shape the other
//     planner benchmarks in this file already use.)
//   - Per-iteration work (planner runs, memoization, GetBest) is validated
//     INSIDE the loop, because each iteration builds a fresh Reference and a
//     fresh single-use Planner, so no pre-loop check can speak for them. The
//     added cost is a handful of comparisons against microsecond-scale work,
//     and it is paid identically by every revision being compared, so it
//     cannot manufacture or mask a delta. b.StopTimer/StartTimer is
//     deliberately NOT used for this: the pair costs far more than the
//     comparisons it would exclude and perturbs b.N estimation.

// benchRow is the minimal values.OrdinalRow the Value/predicate benchmarks
// evaluate against. Production flows an ordinal-model row (structurally
// executor.PositionalRow); a name-keyed map[string]any is NOT a recognized
// eval context, so a FieldValue over one returns *UnboundEvalContextError
// immediately. Benchmarking that tail measures the error construction, not
// evaluation — which is precisely why these benchmarks assert their result.
//
// SCOPE, so nobody reads more into these numbers than they carry: this is a
// bare []any, NOT executor.PositionalRow. It satisfies the same interface but
// has a trivial Get, so these benchmarks measure Value/predicate evaluation
// and its interface dispatch — not the production row implementation's own
// lookup cost. That is the right boundary for a micro-benchmark of the Value
// tree (and cascades cannot import executor anyway; the interface exists here
// precisely to break that cycle). End-to-end row cost belongs to the executor
// and SQL-layer benchmarks.
type benchRow []any

func (r benchRow) Get(ordinal int) (any, bool) {
	if ordinal < 0 || ordinal >= len(r) {
		return nil, false
	}
	return r[ordinal], true
}

// benchExactFields constructs one immutable QOV-rooted field set whose
// declared ordinal order matches benchRow. Benchmark fixtures used to mint
// childless/Unknown FieldValues, so a constructor failure made the timed loop
// measure an error fast-path. Keeping the exact root outside the timed loop
// preserves the benchmark boundary while making that regression impossible.
func benchExactFields(tb testing.TB, names ...string) (values.Value, []values.Value) {
	tb.Helper()
	fields := make([]values.Field, len(names))
	for i, name := range names {
		fields[i] = values.Field{Name: name, Ordinal: i, FieldType: values.NullableLong}
	}
	root, err := values.NewQuantifiedObjectValue(
		values.NamedCorrelationIdentifier("BENCH"),
		&values.RecordType{Fields: fields},
	)
	root = mustConstruct(tb, root, err)
	resolved := make([]values.Value, len(names))
	for i := range names {
		resolved[i], err = values.ResolveFieldOrdinals(root, []int{i})
		resolved[i] = mustConstruct(tb, resolved[i], err)
	}
	return root, resolved
}

func benchRowType(names ...string) *values.RecordType {
	fields := make([]values.Field, len(names))
	for i, name := range names {
		fields[i] = values.Field{Name: name, Ordinal: i, FieldType: values.NullableLong}
	}
	return &values.RecordType{Fields: fields}
}

func benchResolved(tb testing.TB, root values.Value, ordinal int) values.Value {
	tb.Helper()
	resolved, err := values.ResolveFieldOrdinals(root, []int{ordinal})
	return mustConstruct(tb, resolved, err)
}

func benchFlowed(tb testing.TB, q expressions.Quantifier) values.Value {
	tb.Helper()
	root, err := q.RequireFlowedObjectValue()
	return mustConstruct(tb, root, err)
}

func BenchmarkConstantValue_Evaluate(b *testing.B) {
	v := &values.ConstantValue{Value: int64(42), Typ: values.NullableLong}
	if got, err := v.Evaluate(nil); err != nil || got != int64(42) {
		b.Fatalf("Evaluate = %v, err %v; want 42, nil", got, err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = v.Evaluate(nil)
	}
}

func BenchmarkFieldValue_Evaluate(b *testing.B) {
	_, fields := benchExactFields(b, "age")
	v := fields[0]
	row := benchRow{int64(30)}
	if got, err := v.Evaluate(row); err != nil || got != int64(30) {
		b.Fatalf("Evaluate = %v, err %v; want 30, nil", got, err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = v.Evaluate(row)
	}
}

func BenchmarkArithmeticValue_Evaluate(b *testing.B) {
	// (a + b) * (c - d)
	_, fields := benchExactFields(b, "a", "b", "c", "d")
	v := &values.ArithmeticValue{
		Op: values.OpMul,
		Left: &values.ArithmeticValue{
			Op:    values.OpAdd,
			Left:  fields[0],
			Right: fields[1],
		},
		Right: &values.ArithmeticValue{
			Op:    values.OpSub,
			Left:  fields[2],
			Right: fields[3],
		},
	}
	row := benchRow{int64(3), int64(4), int64(10), int64(5)}
	// (3+4) * (10-5)
	if got, err := v.Evaluate(row); err != nil || got != int64(35) {
		b.Fatalf("Evaluate = %v, err %v; want 35, nil", got, err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = v.Evaluate(row)
	}
}

func BenchmarkComparisonPredicate_Eval(b *testing.B) {
	_, fields := benchExactFields(b, "age")
	pred := predicates.NewComparisonPredicate(
		fields[0],
		predicates.Comparison{Type: predicates.ComparisonGreaterThanEq, Operand: values.LiteralValue(int64(18))},
	)
	row := benchRow{int64(30)}
	if got, err := pred.Eval(row); err != nil || got != predicates.TriTrue {
		b.Fatalf("Eval = %v, err %v; want TriTrue, nil", got, err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = pred.Eval(row)
	}
}

// Non-constant RHS exercises the second Operand.Evaluate(evalCtx)
// call in ComparisonPredicate.Eval. Pin the cost
// against the constant-RHS baseline so a future pessimisation
// (extra alloc, redundant nil-guard, etc.) shows up in CI bench.
//
// The predicate is `age = cutoff` evaluated against a row carrying
// both fields. Eval reads both LHS and RHS via map lookup before
// EvalAgainst's int64 promotion and comparison.
func BenchmarkComparisonPredicate_Eval_NonConstantRHS(b *testing.B) {
	_, fields := benchExactFields(b, "age", "cutoff")
	pred := predicates.NewComparisonPredicate(
		fields[0],
		predicates.Comparison{Type: predicates.ComparisonEquals, Operand: fields[1]},
	)
	row := benchRow{int64(18), int64(18)}
	if got, err := pred.Eval(row); err != nil || got != predicates.TriTrue {
		b.Fatalf("Eval = %v, err %v; want TriTrue, nil", got, err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = pred.Eval(row)
	}
}

func BenchmarkKleeneAnd_Eval(b *testing.B) {
	// (age >= 18) AND (rank < 5) AND (score > 50)
	_, fields := benchExactFields(b, "age", "rank", "score")
	tree := predicates.NewAnd(
		predicates.NewComparisonPredicate(fields[0],
			predicates.Comparison{Type: predicates.ComparisonGreaterThanEq, Operand: values.LiteralValue(int64(18))}),
		predicates.NewComparisonPredicate(fields[1],
			predicates.Comparison{Type: predicates.ComparisonLessThan, Operand: values.LiteralValue(int64(5))}),
		predicates.NewComparisonPredicate(fields[2],
			predicates.Comparison{Type: predicates.ComparisonGreaterThan, Operand: values.LiteralValue(int64(50))}),
	)
	row := benchRow{int64(30), int64(3), int64(80)}
	if got, err := tree.Eval(row); err != nil || got != predicates.TriTrue {
		b.Fatalf("Eval = %v, err %v; want TriTrue, nil", got, err)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_, _ = tree.Eval(row)
	}
}

func BenchmarkArithmeticMatcher_BindMatches(b *testing.B) {
	// Allocations matter here — each successful Bind copies the
	// PlannerBindings map. ReportAllocs surfaces the alloc count in
	// default `go test -bench` output without requiring -benchmem,
	// which matters for the stated regression-detection goal.
	b.ReportAllocs()
	// Match `ArithmeticValue(Add, ConstantValue, FieldValue)`.
	lhs := matching.NewConstantMatcher()
	rhs := matching.NewFieldMatcher()
	matcher := &matching.ArithmeticMatcher{Op: values.OpAdd, Left: lhs, Right: rhs}
	_, fields := benchExactFields(b, "x")
	expr := &values.ArithmeticValue{
		Op:    values.OpAdd,
		Left:  &values.ConstantValue{Value: int64(5), Typ: values.NullableLong},
		Right: fields[0],
	}
	outer := matching.NewBindings()
	if got := matcher.BindMatches(outer, expr); len(got) == 0 {
		b.Fatal("ArithmeticMatcher did not match — the benchmark would time a rejection, not a bind")
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = matcher.BindMatches(outer, expr)
	}
}

func BenchmarkAllOf_BindMatches(b *testing.B) {
	b.ReportAllocs()
	// AllOf(ConstantMatcher, AnyValue) against a ConstantValue.
	pattern := matching.NewAllOf("ConstantValue", matching.NewConstantMatcher(), matching.NewAnyValue())
	cv := &values.ConstantValue{Value: int64(7), Typ: values.NullableLong}
	outer := matching.NewBindings()
	if got := pattern.BindMatches(outer, cv); len(got) == 0 {
		b.Fatal("AllOf did not match — the benchmark would time a rejection, not a bind")
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = pattern.BindMatches(outer, cv)
	}
}

func fullSimplificationFixture(tb testing.TB) (build func() predicates.QueryPredicate, want predicates.QueryPredicate) {
	tb.Helper()
	_, fields := benchExactFields(tb, "age")
	agePred := predicates.NewComparisonPredicate(
		fields[0],
		predicates.Comparison{Type: predicates.ComparisonGreaterThanEq, Operand: values.LiteralValue(int64(18))},
	)
	inner := func() predicates.QueryPredicate {
		return predicates.NewAnd(
			predicates.NewComparisonPredicate(
				&values.ConstantValue{Value: int64(5), Typ: values.NullableLong},
				predicates.Comparison{Type: predicates.ComparisonEquals, Operand: values.LiteralValue(int64(5))},
			),
			predicates.NewNot(predicates.NewNot(predicates.NewConstantPredicate(predicates.TriTrue))),
		)
	}
	// Absorption removes the duplicate, and constant folding removes the outer
	// TRUE. Neither rule flattens or folds the nested conjunction.
	return func() predicates.QueryPredicate {
		return predicates.NewAnd(inner(), agePred, agePred, predicates.NewConstantPredicate(predicates.TriTrue))
	}, predicates.NewAnd(inner(), agePred)
}

// Fixed-point Simplify driver over ConstantFoldingRules (Java's
// ConstantFoldingRuleSet). The fixture is shared with TestSimplify_FullPipeline.
func BenchmarkSimplify_FullPipeline(b *testing.B) {
	b.ReportAllocs()
	build, want := fullSimplificationFixture(b)
	rules := ConstantFoldingRules()
	assertSimplificationTree(b, mustSimplify(b, build(), rules), want)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = mustSimplify(b, build(), rules)
	}
}

// Absorption workload: p AND (p OR q) OR r — sees the absorption
// rule fire plus dedup + constant-fold.
func BenchmarkSimplify_Absorption(b *testing.B) {
	b.ReportAllocs()
	_, fields := benchExactFields(b, "a", "b")
	p := predicates.NewComparisonPredicate(
		fields[0],
		predicates.Comparison{Type: predicates.ComparisonEquals, Operand: values.LiteralValue(int64(1))},
	)
	q := predicates.NewComparisonPredicate(
		fields[1],
		predicates.Comparison{Type: predicates.ComparisonEquals, Operand: values.LiteralValue(int64(2))},
	)
	rules := ConstantFoldingRules()
	// Absorption must reduce `p AND (p OR q)` to `p`; if it stops firing the
	// benchmark would time the un-absorbed tree and read as a speedup.
	if got := mustSimplify(b, predicates.NewAnd(p, predicates.NewOr(p, q)), rules); got != predicates.QueryPredicate(p) {
		b.Fatalf("Simplify = %T %s; want p (absorption)", got, got.Explain())
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// Fresh per-iteration so we don't memoise.
		pred := predicates.NewAnd(p, predicates.NewOr(p, q))
		_ = mustSimplify(b, pred, rules)
	}
}

// BenchmarkListMatcher_BindMatches measures positional-pairing match
// cost. Three downstreams,
// successful match. ReportAllocs surfaces the per-position append +
// host-bind alloc counts.
func BenchmarkListMatcher_BindMatches(b *testing.B) {
	b.ReportAllocs()
	matcher := matching.NewListMatcher(matching.NewConstantMatcher(), matching.NewFieldMatcher(), matching.NewConstantMatcher())
	_, fields := benchExactFields(b, "x")
	in := []any{
		&values.ConstantValue{Value: int64(1), Typ: values.NullableLong},
		fields[0],
		&values.ConstantValue{Value: int64(2), Typ: values.NullableLong},
	}
	outer := matching.NewBindings()
	if got := matcher.BindMatches(outer, in); len(got) == 0 {
		b.Fatal("ListMatcher did not match — the benchmark would time a rejection, not a bind")
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = matcher.BindMatches(outer, in)
	}
}

// BenchmarkAllElementsMatcher_BindMatches measures the per-element
// cost of the all-same-downstream matcher. 5 elements, all match.
func BenchmarkAllElementsMatcher_BindMatches(b *testing.B) {
	b.ReportAllocs()
	matcher := matching.NewAllElementsMatcher(matching.NewConstantMatcher())
	in := []any{
		&values.ConstantValue{Value: int64(1), Typ: values.NullableLong},
		&values.ConstantValue{Value: int64(2), Typ: values.NullableLong},
		&values.ConstantValue{Value: int64(3), Typ: values.NullableLong},
		&values.ConstantValue{Value: int64(4), Typ: values.NullableLong},
		&values.ConstantValue{Value: int64(5), Typ: values.NullableLong},
	}
	outer := matching.NewBindings()
	if got := matcher.BindMatches(outer, in); len(got) == 0 {
		b.Fatal("AllElementsMatcher did not match — the benchmark would time a rejection, not a bind")
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = matcher.BindMatches(outer, in)
	}
}

// BenchmarkSimplify_DeMorgan exercises the De Morgan path of
// ConstantFoldingRules: NOT(AND(p,q)) → OR(NOT p, NOT q) → OR(p<>, q<>)
// once NotComparisonRewriteRule fires.
func BenchmarkSimplify_DeMorgan(b *testing.B) {
	b.ReportAllocs()
	_, fields := benchExactFields(b, "a", "b")
	a := fields[0]
	bb := fields[1]
	build := func() predicates.QueryPredicate {
		return predicates.NewNot(predicates.NewAnd(
			predicates.NewComparisonPredicate(a, predicates.Comparison{Type: predicates.ComparisonEquals, Operand: values.LiteralValue(int64(1))}),
			predicates.NewComparisonPredicate(bb, predicates.Comparison{Type: predicates.ComparisonEquals, Operand: values.LiteralValue(int64(2))}),
		))
	}
	rules := ConstantFoldingRules()
	// De Morgan must turn the NOT(AND(...)) into an OR. Timing an input the
	// rules no longer rewrite would misreport the normalization cost as cheap.
	if got, ok := mustSimplify(b, build(), rules).(*predicates.OrPredicate); !ok {
		b.Fatalf("Simplify = %T; want *predicates.OrPredicate (De Morgan)", got)
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		// Fresh tree per iter — Simplify mutates via rebuild.
		_ = mustSimplify(b, build(), rules)
	}
}

// Opaque-input baseline: the driver fires through every rule but
// nothing yields. Measures the pure-dispatch overhead the planner
// pays per predicate that can't be folded.
func BenchmarkSimplify_NoOp(b *testing.B) {
	b.ReportAllocs()
	_, fields := benchExactFields(b, "age")
	pred := predicates.NewComparisonPredicate(
		fields[0],
		predicates.Comparison{Type: predicates.ComparisonGreaterThanEq, Operand: values.LiteralValue(int64(18))},
	)
	rules := ConstantFoldingRules()
	// The point of this benchmark is that NOTHING yields: the driver must walk
	// every rule and hand back the identical predicate. If some rule starts
	// rewriting it, this stops being the pure-dispatch baseline it claims to be.
	if got := mustSimplify(b, pred, rules); got != predicates.QueryPredicate(pred) {
		b.Fatalf("Simplify rewrote the opaque predicate to %T %s; the no-op baseline is no longer a no-op", got, got.Explain())
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = mustSimplify(b, pred, rules)
	}
}

// --- B5 / B1 expression-rule benchmarks --------------------------------

// BenchmarkFireExpressionRule_FilterMerge exercises the per-rule hot
// path: matcher binds, OnMatch yields, Reference dedups.
func BenchmarkFireExpressionRule_FilterMerge(b *testing.B) {
	scan := mustFullUnorderedScan(b, []string{"T"}, benchRowType("ID"))
	scanQ := expressions.ForEachQuantifier(expressions.InitialOf(scan))
	pT := predicates.NewConstantPredicate(predicates.TriTrue)
	innerFValue, err := expressions.NewLogicalFilterExpression([]predicates.QueryPredicate{pT}, scanQ)
	innerF := mustConstruct(b, innerFValue, err)
	innerQ := expressions.ForEachQuantifier(expressions.InitialOf(innerF))
	outerFValue, err := expressions.NewLogicalFilterExpression([]predicates.QueryPredicate{pT}, innerQ)
	outerF := mustConstruct(b, outerFValue, err)
	rule := NewFilterMergeRule()
	// A rule that stops matching yields nothing and returns almost instantly —
	// the fastest possible "hot path" and a pure regression. Each iteration
	// builds a fresh Reference, so validate every one.
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ref := expressions.InitialOf(outerF) // fresh ref each iter
		if yielded := mustFireExpressionRule(b, rule, ref); len(yielded) == 0 {
			b.Fatal("FilterMergeRule yielded nothing — the rule no longer fires on nested filters")
		}
	}
}

// BenchmarkExpressionMatcher_BindMatch — the per-call match cost.
func BenchmarkExpressionMatcher_BindMatch(b *testing.B) {
	scan := mustFullUnorderedScan(b, []string{"T"}, benchRowType("ID"))
	scanQ := expressions.ForEachQuantifier(expressions.InitialOf(scan))
	pT := predicates.NewConstantPredicate(predicates.TriTrue)
	fValue, err := expressions.NewLogicalFilterExpression([]predicates.QueryPredicate{pT}, scanQ)
	f := mustConstruct(b, fValue, err)
	matcher := NewExpressionMatcher[*expressions.LogicalFilterExpression]("logical_filter")
	outer := matching.NewBindings()
	if got := matcher.BindMatches(outer, f); len(got) == 0 {
		b.Fatal("ExpressionMatcher did not match the filter — the benchmark would time the type-assert rejection")
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = matcher.BindMatches(outer, f)
	}
}

func benchStackedSorts(tb testing.TB) *expressions.Reference {
	tb.Helper()
	scan := mustFullUnorderedScan(tb, []string{"Order"}, benchRowType("K1", "K2", "K3"))
	q := expressions.ForEachQuantifier(expressions.InitialOf(scan))
	for ordinal := 2; ordinal >= 0; ordinal-- {
		keys := []expressions.SortKey{{Value: benchResolved(tb, benchFlowed(tb, q), ordinal)}}
		sort, err := expressions.NewLogicalSortExpression(keys, q)
		q = expressions.ForEachQuantifier(expressions.InitialOf(mustConstruct(tb, sort, err)))
	}
	distinct, err := expressions.NewLogicalDistinctExpression(q)
	return expressions.InitialOf(mustConstruct(tb, distinct, err))
}

// BenchmarkOptimise_StackedSorts exercises SortMergeRule on:
//
//	Distinct → Sort(k1) → Sort(k2) → Sort(k3) → Scan(Order)
func BenchmarkOptimise_StackedSorts(b *testing.B) {
	rules := DefaultExpressionRules()
	assertBenchmarkStackedSorts(b, rules)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ref := benchStackedSorts(b)
		p := NewPlanner(rules, nil)
		// converged=false means the run hit MaxTasks: the sample would then
		// measure cap-clamped work, not the rewrite chain this claims to pin.
		if tasks, converged := exploreRewriting(p, ref); !converged || tasks == 0 {
			b.Fatalf("exploreRewriting: tasks=%d converged=%v; want tasks>0 and convergence", tasks, converged)
		}
	}
}

func assertBenchmarkStackedSorts(tb testing.TB, rules []ExpressionRule) {
	tb.Helper()
	ref := benchStackedSorts(tb)
	if tasks, converged := exploreRewriting(NewPlanner(rules, nil), ref); !converged || tasks == 0 {
		tb.Fatalf("exploreRewriting: tasks=%d converged=%v; want tasks>0 and convergence", tasks, converged)
	}
	// This is an exploration-only workload: check the merged alternative,
	// not selection or physical implementation of that alternative.
	if !containsPhysical(ref, func(expr expressions.RelationalExpression) bool {
		sort, ok := expr.(*expressions.LogicalSortExpression)
		if !ok || len(sort.GetSortKeys()) != 1 || !aggColumnMatches(sort.GetSortKeys()[0].Value, []string{"K1"}) {
			return false
		}
		_, scan := sort.GetInner().GetRangesOver().Get().(*expressions.FullUnorderedScanExpression)
		return scan
	}) {
		tb.Fatal("rewriting did not produce Sort(K1) directly over Scan")
	}
}

// BenchmarkOptimise_GetBest pins the cost-driven extraction step:
// optimise a tree to convergence, then call Reference.GetBest with
// the cost-based comparator to pull out the cheapest member.
//
// The build is the same RealisticTree shape as
// BenchmarkPlanner_RealisticTree — five operators with a Filter +
// Distinct + Sort cascade — so the per-iteration delta vs that
// benchmark is exactly the GetBest call, not the optimiser run.
func BenchmarkOptimise_GetBest(b *testing.B) {
	build := func() *expressions.Reference {
		scan := mustFullUnorderedScan(b, []string{"Order"}, benchRowType("ID"))
		scanQ := expressions.ForEachQuantifier(expressions.InitialOf(scan))
		innerDValue, err := expressions.NewLogicalDistinctExpression(scanQ)
		innerD := mustConstruct(b, innerDValue, err)
		innerDQ := expressions.ForEachQuantifier(expressions.InitialOf(innerD))
		outerDValue, err := expressions.NewLogicalDistinctExpression(innerDQ)
		outerD := mustConstruct(b, outerDValue, err)
		outerDQ := expressions.ForEachQuantifier(expressions.InitialOf(outerD))
		pT := predicates.NewConstantPredicate(predicates.TriTrue)
		innerFValue, err := expressions.NewLogicalFilterExpression([]predicates.QueryPredicate{pT}, outerDQ)
		innerF := mustConstruct(b, innerFValue, err)
		innerFQ := expressions.ForEachQuantifier(expressions.InitialOf(innerF))
		outerFValue, err := expressions.NewLogicalFilterExpression([]predicates.QueryPredicate{pT}, innerFQ)
		outerF := mustConstruct(b, outerFValue, err)
		outerFQ := expressions.ForEachQuantifier(expressions.InitialOf(outerF))
		topDValue, err := expressions.NewLogicalDistinctExpression(outerFQ)
		topD := mustConstruct(b, topDValue, err)
		return expressions.InitialOf(topD)
	}
	rules := DefaultExpressionRules()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ref := build()
		p := NewPlanner(rules, nil)
		if tasks, converged := exploreRewriting(p, ref); !converged || tasks == 0 {
			b.Fatalf("exploreRewriting: tasks=%d converged=%v; want tasks>0 and convergence", tasks, converged)
		}
		if best := ref.GetBest(properties.CostLess); best == nil {
			b.Fatal("GetBest returned nil — an empty Reference makes the extraction free")
		}
	}
}

// BenchmarkPlanner_RealisticTree exercises the task-stack Planner's
// REWRITING exploration on a ~6-node query tree representative of a
// small SELECT (Distinct/Filter/Distinct/Distinct/Scan cascade).
func BenchmarkPlanner_RealisticTree(b *testing.B) {
	build := func() *expressions.Reference {
		scan := mustFullUnorderedScan(b, []string{"Order"}, benchRowType("ID"))
		scanQ := expressions.ForEachQuantifier(expressions.InitialOf(scan))
		innerDValue, err := expressions.NewLogicalDistinctExpression(scanQ)
		innerD := mustConstruct(b, innerDValue, err)
		innerDQ := expressions.ForEachQuantifier(expressions.InitialOf(innerD))
		outerDValue, err := expressions.NewLogicalDistinctExpression(innerDQ)
		outerD := mustConstruct(b, outerDValue, err)
		outerDQ := expressions.ForEachQuantifier(expressions.InitialOf(outerD))
		pT := predicates.NewConstantPredicate(predicates.TriTrue)
		innerFValue, err := expressions.NewLogicalFilterExpression([]predicates.QueryPredicate{pT}, outerDQ)
		innerF := mustConstruct(b, innerFValue, err)
		innerFQ := expressions.ForEachQuantifier(expressions.InitialOf(innerF))
		outerFValue, err := expressions.NewLogicalFilterExpression([]predicates.QueryPredicate{pT}, innerFQ)
		outerF := mustConstruct(b, outerFValue, err)
		outerFQ := expressions.ForEachQuantifier(expressions.InitialOf(outerF))
		topDValue, err := expressions.NewLogicalDistinctExpression(outerFQ)
		topD := mustConstruct(b, topDValue, err)
		return expressions.InitialOf(topD)
	}
	rules := DefaultExpressionRules()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ref := build()
		p := NewPlanner(rules, nil)
		if tasks, converged := exploreRewriting(p, ref); !converged || tasks == 0 {
			b.Fatalf("exploreRewriting: tasks=%d converged=%v; want tasks>0 and convergence", tasks, converged)
		}
	}
}

func benchFullPlan(tb testing.TB) *expressions.Reference {
	tb.Helper()
	scan := mustFullUnorderedScan(tb, []string{"Order"}, benchRowType("ID"))
	scanQ := expressions.ForEachQuantifier(expressions.InitialOf(scan))
	innerD, err := expressions.NewLogicalDistinctExpression(scanQ)
	innerDQ := expressions.ForEachQuantifier(expressions.InitialOf(mustConstruct(tb, innerD, err)))
	pT := predicates.NewConstantPredicate(predicates.TriTrue)
	filter, err := expressions.NewLogicalFilterExpression([]predicates.QueryPredicate{pT}, innerDQ)
	return expressions.InitialOf(mustConstruct(tb, filter, err))
}

// BenchmarkPlanner_FullPlan measures rewriting, physical planning, and
// extraction of Filter → Distinct → Scan(Order).
func BenchmarkPlanner_FullPlan(b *testing.B) {
	rules := DefaultExpressionRules()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ref := benchFullPlan(b)
		mustPlanPhysical(b, fullBenchmarkPlanner(rules, nil), ref)
	}
}

// BenchmarkBestRefCost pins the cost-only extraction call in
// isolation (no optimiser). Useful baseline for B6's task-stack
// planner perf budget.
func BenchmarkBestRefCost(b *testing.B) {
	scan := mustFullUnorderedScan(b, []string{"Order"}, benchRowType("ID"))
	scanQ := expressions.ForEachQuantifier(expressions.InitialOf(scan))
	pT := predicates.NewConstantPredicate(predicates.TriTrue)
	fValue, err := expressions.NewLogicalFilterExpression([]predicates.QueryPredicate{pT}, scanQ)
	f := mustConstruct(b, fValue, err)
	dValue, err := expressions.NewLogicalDistinctExpression(expressions.ForEachQuantifier(expressions.InitialOf(f)))
	d := mustConstruct(b, dValue, err)
	ref := expressions.InitialOf(d)
	// Insert a few alternatives so GetBest does real work.
	sortValue, err := expressions.NewLogicalSortExpression(nil, expressions.ForEachQuantifier(expressions.InitialOf(f)))
	ref.Insert(mustConstruct(b, sortValue, err))
	distinctValue, err := expressions.NewLogicalDistinctExpression(scanQ)
	ref.Insert(mustConstruct(b, distinctValue, err))
	// GetBest over an empty Reference returns nil immediately; the loop below
	// re-reads one fixed Reference, so a single pre-loop check covers it.
	if best := ref.GetBest(properties.CostLess); best == nil {
		b.Fatal("GetBest returned nil — the Reference holds no members to compare")
	}
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = ref.GetBest(properties.CostLess)
	}
}

func BenchmarkMemo_MemoizeExpression_LeafHit(b *testing.B) {
	m := NewMemo(nil)
	scan := mustFullUnorderedScan(b, []string{"T"}, benchRowType("ID"))
	want := m.MemoizeExpression(scan)

	// "Hit" is the whole claim: the equivalent leaf must resolve to the
	// ALREADY-memoized Reference. If dedup regresses this becomes a miss —
	// a different code path with a different cost, under a name that lies.
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s := mustFullUnorderedScan(b, []string{"T"}, benchRowType("ID"))
		if r := m.MemoizeExpression(s); r != want {
			b.Fatal("MemoizeExpression missed — the leaf was not deduped onto the existing Reference")
		}
	}
}

func BenchmarkMemo_MemoizeExpression_NonLeafHit(b *testing.B) {
	m := NewMemo(nil)
	scan := mustFullUnorderedScan(b, []string{"T"}, benchRowType("ID"))
	scanRef := m.MemoizeExpression(scan)
	pred := []predicates.QueryPredicate{predicates.NewConstantPredicate(predicates.TriTrue)}
	filterValue, err := expressions.NewLogicalFilterExpression(pred, expressions.ForEachQuantifier(scanRef))
	filter := mustConstruct(b, filterValue, err)
	want := m.MemoizeExpression(filter)

	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		fValue, err := expressions.NewLogicalFilterExpression(pred, expressions.ForEachQuantifier(scanRef))
		f := mustConstruct(b, fValue, err)
		if r := m.MemoizeExpression(f); r != want {
			b.Fatal("MemoizeExpression missed — the non-leaf was not deduped onto the existing Reference")
		}
	}
}

func BenchmarkPlanner_ExploreWithMemo(b *testing.B) {
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		scan := mustFullUnorderedScan(b, []string{"T"}, benchRowType("ID"))
		scanRef := expressions.InitialOf(scan)
		sortValue, err := expressions.NewLogicalSortExpression(nil, expressions.ForEachQuantifier(scanRef))
		sort := mustConstruct(b, sortValue, err)
		sortRef := expressions.InitialOf(sort)
		pred := predicates.NewConstantPredicate(predicates.TriTrue)
		filterValue, err := expressions.NewLogicalFilterExpression(
			[]predicates.QueryPredicate{pred},
			expressions.ForEachQuantifier(sortRef),
		)
		filter := mustConstruct(b, filterValue, err)
		rootRef := expressions.InitialOf(filter)
		p := NewPlanner(DefaultExpressionRules(), nil)
		if tasks, converged := exploreRewriting(p, rootRef); !converged || tasks == 0 {
			b.Fatalf("exploreRewriting: tasks=%d converged=%v; want tasks>0 and convergence", tasks, converged)
		}
	}
}

func benchIndexContext(indexName string, rowType values.Type, columns ...string) PlanContext {
	aliases := make([]values.CorrelationIdentifier, len(columns))
	for i := range aliases {
		aliases[i] = values.UniqueCorrelationIdentifier()
	}
	cand := newKnownDistinctValueIndexCandidate(indexName, []string{"T"}, columns, aliases, rowType, false, nil)
	return &indexTestPlanContext{candidates: []MatchCandidate{cand}}
}

func fullBenchmarkPlanner(rules []ExpressionRule, ctx PlanContext) *Planner {
	return NewPlanner(rules, ctx).
		WithPlanningExpressionRules(BatchAExpressionRules()).
		WithImplementationRules(DefaultImplementationRules())
}

func benchPlanWithIndexCandidates(tb testing.TB, rowType values.Type) *expressions.Reference {
	tb.Helper()
	scan := mustFullUnorderedScan(tb, []string{"T"}, rowType)
	q := expressions.ForEachQuantifier(expressions.InitialOf(scan))
	row := benchFlowed(tb, q)
	filter, err := expressions.NewLogicalFilterExpression(
		[]predicates.QueryPredicate{
			predicates.NewComparisonPredicate(
				benchResolved(tb, row, 0),
				predicates.NewLiteralComparison(predicates.ComparisonEquals, int64(1)),
			),
			predicates.NewComparisonPredicate(
				benchResolved(tb, row, 1),
				predicates.NewLiteralComparison(predicates.ComparisonGreaterThan, int64(10)),
			),
		},
		q,
	)
	filterQ := expressions.ForEachQuantifier(expressions.InitialOf(mustConstruct(tb, filter, err)))
	sort, err := expressions.NewLogicalSortExpression(
		[]expressions.SortKey{{Value: benchResolved(tb, benchFlowed(tb, filterQ), 1)}},
		filterQ,
	)
	return expressions.InitialOf(mustConstruct(tb, sort, err))
}

const benchABIndex = "T$a_b"

func BenchmarkPlanner_PlanWithIndexCandidates(b *testing.B) {
	rowType := benchRowType("A", "B")
	ctx := benchIndexContext(benchABIndex, rowType, "A", "B")
	rules := DefaultExpressionRules()
	plan := mustPlanPhysical(b, fullBenchmarkPlanner(rules, ctx), benchPlanWithIndexCandidates(b, rowType))
	assertBenchmarkIndexBounds(b, plan)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ref := benchPlanWithIndexCandidates(b, rowType)
		mustPlanPhysical(b, fullBenchmarkPlanner(rules, ctx), ref)
	}
}

func benchPlanAggregation(tb testing.TB, rowType values.Type, sorted bool) *expressions.Reference {
	tb.Helper()
	scan := mustFullUnorderedScan(tb, []string{"T"}, rowType)
	q := expressions.ForEachQuantifier(expressions.InitialOf(scan))
	if sorted {
		sort, err := expressions.NewLogicalSortExpression(
			[]expressions.SortKey{{Value: benchResolved(tb, benchFlowed(tb, q), 0)}},
			q,
		)
		q = expressions.ForEachQuantifier(expressions.InitialOf(mustConstruct(tb, sort, err)))
	}
	row := benchFlowed(tb, q)
	gb, err := expressions.NewGroupByExpression(
		[]values.Value{benchResolved(tb, row, 0)},
		[]expressions.AggregateSpec{
			{Function: expressions.AggCount, Operand: benchResolved(tb, row, 1), OperandName: "ID"},
		},
		q,
	)
	return expressions.InitialOf(mustConstruct(tb, gb, err))
}

func BenchmarkPlanner_PlanAggregation(b *testing.B) {
	rowType := benchRowType("REGION", "ID")
	ctx := benchIndexContext("T$region", rowType, "REGION")
	rules := DefaultExpressionRules()
	plan := mustPlanPhysical(b, fullBenchmarkPlanner(rules, ctx), benchPlanAggregation(b, rowType, true))
	assertBenchmarkAggregation(b, plan)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ref := benchPlanAggregation(b, rowType, true)
		mustPlanPhysical(b, fullBenchmarkPlanner(rules, ctx), ref)
	}
}

const benchRegionIDIndex = "T$region_id"

func BenchmarkPlanner_PlanAggregationFromIndex(b *testing.B) {
	rowType := benchRowType("REGION", "ID")
	// The index orders by region and covers the nullable COUNT(ID) operand.
	ctx := benchIndexContext(benchRegionIDIndex, rowType, "REGION", "ID")
	rules := DefaultExpressionRules()
	plan := mustPlanPhysical(b, fullBenchmarkPlanner(rules, ctx), benchPlanAggregation(b, rowType, false))
	assertBenchmarkIndexAggregation(b, plan)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ref := benchPlanAggregation(b, rowType, false)
		mustPlanPhysical(b, fullBenchmarkPlanner(rules, ctx), ref)
	}
}

// mustPlanPhysical checks each fresh planning pass. A successful call with no
// physical result would make the benchmark measure failed planning as a speedup.
func mustPlanPhysical(tb testing.TB, p *Planner, ref *expressions.Reference) plans.RecordQueryPlan {
	tb.Helper()
	best, tasks, err := p.Plan(ref)
	if err != nil {
		tb.Fatalf("Plan: %v", err)
	}
	if tasks == 0 {
		tb.Fatal("Plan ran zero tasks")
	}
	physical, ok := best.(physicalPlanExpression)
	if !ok || physical.GetRecordQueryPlan() == nil {
		tb.Fatalf("Plan returned %T; want a physical plan", best)
	}
	return physical.GetRecordQueryPlan()
}

func assertBenchmarkIndexBounds(tb testing.TB, plan plans.RecordQueryPlan) {
	tb.Helper()
	idx := extractIndexPlan(plan)
	if idx == nil || idx.GetIndexName() != benchABIndex {
		tb.Fatalf("Plan = %s; want scan of %s", plan.Explain(), benchABIndex)
	}
	ranges := idx.GetScanComparisons()
	if len(ranges) != 2 || !ranges[0].IsEquality() || !ranges[1].IsInequality() {
		tb.Fatalf("Plan = %s; want equality on A and range on B", plan.Explain())
	}
}

func assertBenchmarkAggregation(tb testing.TB, plan plans.RecordQueryPlan) *plans.RecordQueryStreamingAggregationPlan {
	tb.Helper()
	agg, ok := plan.(*plans.RecordQueryStreamingAggregationPlan)
	if !ok {
		tb.Fatalf("Plan = %s; want streaming aggregation", plan.Explain())
	}
	keys, specs := agg.GetGroupingKeys(), agg.GetAggregates()
	if len(keys) != 1 || !aggColumnMatches(keys[0], []string{"REGION"}) || len(specs) != 1 ||
		specs[0].Function != expressions.AggCount || !aggColumnMatches(specs[0].Operand, []string{"ID"}) {
		tb.Fatalf("Plan = %s; want COUNT(ID) grouped by REGION", plan.Explain())
	}
	return agg
}

func assertBenchmarkIndexAggregation(tb testing.TB, plan plans.RecordQueryPlan) {
	tb.Helper()
	agg := assertBenchmarkAggregation(tb, plan)
	covering, ok := agg.GetInner().(*plans.RecordQueryCoveringIndexPlan)
	if !ok || covering.GetIndexName() != benchRegionIDIndex {
		tb.Fatalf("Plan = %s; want aggregation directly over covering scan of %s", plan.Explain(), benchRegionIDIndex)
	}
}

// Run the benchmark fixtures once, without any timing assertions.
func TestBenchmarkPlannerFixtures(t *testing.T) {
	t.Parallel()
	rules := DefaultExpressionRules()
	t.Run("stacked sorts", func(t *testing.T) {
		assertBenchmarkStackedSorts(t, rules)
	})
	t.Run("full plan", func(t *testing.T) {
		mustPlanPhysical(t, fullBenchmarkPlanner(rules, nil), benchFullPlan(t))
	})
	t.Run("index bounds", func(t *testing.T) {
		rowType := benchRowType("A", "B")
		ctx := benchIndexContext(benchABIndex, rowType, "A", "B")
		plan := mustPlanPhysical(t, fullBenchmarkPlanner(rules, ctx), benchPlanWithIndexCandidates(t, rowType))
		assertBenchmarkIndexBounds(t, plan)
	})
	t.Run("aggregation", func(t *testing.T) {
		rowType := benchRowType("REGION", "ID")
		ctx := benchIndexContext("T$region", rowType, "REGION")
		plan := mustPlanPhysical(t, fullBenchmarkPlanner(rules, ctx), benchPlanAggregation(t, rowType, true))
		assertBenchmarkAggregation(t, plan)
	})
	t.Run("index aggregation", func(t *testing.T) {
		rowType := benchRowType("REGION", "ID")
		ctx := benchIndexContext(benchRegionIDIndex, rowType, "REGION", "ID")
		plan := mustPlanPhysical(t, fullBenchmarkPlanner(rules, ctx), benchPlanAggregation(t, rowType, false))
		assertBenchmarkIndexAggregation(t, plan)
	})
}
