package cascades

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// checkStackedSortsInput pins the unrewritten
// Distinct → Sort(K1) → Sort(K2) → Sort(K3) → Scan spine, expecting hard-coded
// ordinals and names rather than anything the fixture builder supplies. Every
// group on the spine holds exactly one member, so no flat Sort(K1)-over-Scan
// alternative exists yet. It returns the groups under the Distinct: K1, K2, K3
// and the scan.
func checkStackedSortsInput(root *expressions.Reference) ([]*expressions.Reference, error) {
	only := func(ref *expressions.Reference, what string) (expressions.RelationalExpression, error) {
		members := ref.AllMembers()
		if len(members) != 1 {
			return nil, fmt.Errorf("%s group has %d members, want exactly 1", what, len(members))
		}
		return members[0], nil
	}
	top, err := only(root, "root")
	if err != nil {
		return nil, err
	}
	distinct, ok := top.(*expressions.LogicalDistinctExpression)
	if !ok {
		return nil, fmt.Errorf("root member is %T, want *LogicalDistinctExpression", top)
	}
	if distinct.GetInner().Kind() != expressions.QuantifierForEach {
		return nil, errors.New("distinct does not read a ForEach quantifier")
	}
	ref := distinct.GetInner().GetRangesOver()
	spine := make([]*expressions.Reference, 0, 4)
	for ordinal, name := range []string{"K1", "K2", "K3"} {
		spine = append(spine, ref)
		member, err := only(ref, name+" sort")
		if err != nil {
			return nil, err
		}
		sort, ok := member.(*expressions.LogicalSortExpression)
		if !ok {
			return nil, fmt.Errorf("%s group member is %T, want *LogicalSortExpression", name, member)
		}
		keys := sort.GetSortKeys()
		if len(keys) != 1 {
			return nil, fmt.Errorf("%s sort has %d keys, want 1", name, len(keys))
		}
		field, ok := values.AsFieldValue(keys[0].Value)
		if !ok || field.Path() == nil || !slices.Equal(field.Path().Ordinals(), []int{ordinal}) {
			return nil, fmt.Errorf("%s sort key is not a resolved field at ordinal [%d]", name, ordinal)
		}
		if !aggColumnMatches(keys[0].Value, []string{name}) {
			return nil, fmt.Errorf("%s sort key does not name column %s", name, name)
		}
		inner := sort.GetInner()
		if inner.Kind() != expressions.QuantifierForEach {
			return nil, fmt.Errorf("%s sort does not read a ForEach quantifier", name)
		}
		correlated := values.GetCorrelatedToOfValue(keys[0].Value)
		if _, own := correlated[inner.GetAlias()]; !own || len(correlated) != 1 {
			return nil, fmt.Errorf("%s sort key is correlated to %d aliases, want only its own quantifier", name, len(correlated))
		}
		ref = inner.GetRangesOver()
	}
	spine = append(spine, ref)
	member, err := only(ref, "scan")
	if err != nil {
		return nil, err
	}
	if _, ok := member.(*expressions.FullUnorderedScanExpression); !ok {
		return nil, fmt.Errorf("spine ends in %T, want *FullUnorderedScanExpression", member)
	}
	return spine, nil
}

// checkStackedSortsMerged looks for the flat Sort(K1) over Scan alternative
// directly under the Distinct. It checks exploration only: the merged key is
// not shown to be executable (issue #1176).
func checkStackedSortsMerged(root *expressions.Reference) error {
	for _, member := range root.AllMembers() {
		distinct, ok := member.(*expressions.LogicalDistinctExpression)
		if !ok {
			continue
		}
		for _, alt := range distinct.GetInner().GetRangesOver().AllMembers() {
			sort, ok := alt.(*expressions.LogicalSortExpression)
			if !ok || len(sort.GetSortKeys()) != 1 || !aggColumnMatches(sort.GetSortKeys()[0].Value, []string{"K1"}) {
				continue
			}
			for _, below := range sort.GetInner().GetRangesOver().AllMembers() {
				if _, scan := below.(*expressions.FullUnorderedScanExpression); scan {
					return nil
				}
			}
		}
	}
	return errors.New("no Sort(K1) directly over Scan alternative under the Distinct")
}

// assertBenchmarkStackedSorts is the one-off preflight for the stacked-sorts
// workload: pin the input, explore through the production task loop, then
// require the merged alternative.
func assertBenchmarkStackedSorts(tb testing.TB, rules []ExpressionRule) {
	tb.Helper()
	ref := benchStackedSorts(tb)
	if _, err := checkStackedSortsInput(ref); err != nil {
		tb.Fatalf("stacked-sorts input: %v", err)
	}
	if err := checkStackedSortsMerged(ref); err == nil {
		tb.Fatal("flat Sort(K1) over Scan alternative exists before exploration")
	}
	mustExploreBenchmarkStackedSorts(tb, rules, ref)
	if err := checkStackedSortsMerged(ref); err != nil {
		tb.Fatalf("rewriting did not merge the stacked sorts: %v", err)
	}
}

func mustExploreBenchmarkStackedSorts(tb testing.TB, rules []ExpressionRule, ref *expressions.Reference) {
	tb.Helper()
	if tasks, err := exploreRewritingChecked(NewPlanner(rules, nil), ref); err != nil || tasks == 0 {
		tb.Fatalf("exploreRewritingChecked: tasks=%d err=%v; want tasks>0 and no error", tasks, err)
	}
}

func TestBenchmarkStackedSortsGuards(t *testing.T) {
	t.Parallel()
	if _, err := checkStackedSortsInput(benchStackedSorts(t)); err != nil {
		t.Fatalf("benchmark fixture rejected: %v", err)
	}
	for _, tc := range []struct {
		name  string
		build func(testing.TB) *expressions.Reference
	}{
		{"single sort", func(tb testing.TB) *expressions.Reference { return benchSortStack(tb, 0) }},
		{"two sorts", func(tb testing.TB) *expressions.Reference { return benchSortStack(tb, 0, 1) }},
		{"four sorts", func(tb testing.TB) *expressions.Reference { return benchSortStack(tb, 0, 1, 2, 2) }},
		{"reordered keys", func(tb testing.TB) *expressions.Reference { return benchSortStack(tb, 1, 0, 2) }},
		{"foreign key owner", func(tb testing.TB) *expressions.Reference {
			ref := benchSortStack(tb, 1, 2)
			distinct := ref.AllMembers()[0].(*expressions.LogicalDistinctExpression)
			// Sort(K1) keyed on an unrelated quantifier instead of its own input.
			foreign := expressions.ForEachQuantifier(expressions.InitialOf(
				mustFullUnorderedScan(tb, []string{"Order"}, benchRowType("K1", "K2", "K3"))))
			keys := []expressions.SortKey{{Value: benchResolved(tb, benchFlowed(tb, foreign), 0)}}
			sort, err := expressions.NewLogicalSortExpression(keys, distinct.GetInner())
			outer := mustConstruct(tb, sort, err)
			wrapped, err := expressions.NewLogicalDistinctExpression(expressions.ForEachQuantifier(expressions.InitialOf(outer)))
			return expressions.InitialOf(mustConstruct(tb, wrapped, err))
		}},
		{"flat alternative present", func(tb testing.TB) *expressions.Reference {
			ref := benchStackedSorts(tb)
			spine, err := checkStackedSortsInput(ref)
			if err != nil {
				tb.Fatal(err)
			}
			q := expressions.ForEachQuantifier(spine[3])
			keys := []expressions.SortKey{{Value: benchResolved(tb, benchFlowed(tb, q), 0)}}
			flat, err := expressions.NewLogicalSortExpression(keys, q)
			if !spine[0].Insert(mustConstruct(tb, flat, err)) {
				tb.Fatal("flat alternative was not inserted")
			}
			return ref
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if _, err := checkStackedSortsInput(tc.build(t)); err == nil {
				t.Fatal("checkStackedSortsInput accepted a fixture that is not the stacked-sort spine")
			}
		})
	}
	t.Run("merged alternative needs the rewrite", func(t *testing.T) {
		t.Parallel()
		ref := benchStackedSorts(t)
		if err := checkStackedSortsMerged(ref); err == nil {
			t.Fatal("merged alternative reported on the unrewritten spine")
		}
		if _, err := exploreRewritingChecked(NewPlanner([]ExpressionRule{}, nil), ref); err != nil {
			t.Fatal(err)
		}
		if err := checkStackedSortsMerged(ref); err == nil {
			t.Fatal("merged alternative reported with no rewrite rules")
		}
	})
}

func TestExploreRewritingCheckedFailures(t *testing.T) {
	t.Parallel()
	t.Run("converges", func(t *testing.T) {
		t.Parallel()
		tasks, err := exploreRewritingChecked(NewPlanner(DefaultExpressionRules(), nil), benchStackedSorts(t))
		if err != nil || tasks == 0 {
			t.Fatalf("tasks=%d err=%v, want tasks>0 and nil", tasks, err)
		}
	})
	t.Run("rule failure", func(t *testing.T) {
		t.Parallel()
		rule := &failAfterYieldExpressionRule{
			matcher: NewExpressionMatcher[*expressions.FullUnorderedScanExpression]("checked-rewriting-failure"),
		}
		_, err := exploreRewritingChecked(NewPlanner([]ExpressionRule{rule}, nil), expressions.InitialOf(fixtureScan("checked-rewriting-root")))
		if !errors.Is(err, errRuleProbe) {
			t.Fatalf("err = %v, want %v", err, errRuleProbe)
		}
	})
	t.Run("memo admission error", func(t *testing.T) {
		t.Parallel()
		ref := benchStackedSorts(t)
		p := NewPlanner(DefaultExpressionRules(), nil)
		p.memo = NewMemo(ref)
		p.memo.admissionErr = errRuleProbe
		if _, err := exploreRewritingChecked(p, ref); !errors.Is(err, errRuleProbe) {
			t.Fatalf("err = %v, want %v", err, errRuleProbe)
		}
	})
	t.Run("task cap", func(t *testing.T) {
		t.Parallel()
		p := NewPlanner(DefaultExpressionRules(), nil)
		p.MaxTasks = 1
		tasks, err := exploreRewritingChecked(p, benchStackedSorts(t))
		if !errors.Is(err, ErrPlannerCapHit) {
			t.Fatalf("tasks=%d err=%v, want ErrPlannerCapHit", tasks, err)
		}
	})
}

// checkFullSimplificationInput pins the benchmark's pre-simplification tree:
// And(And(5 = 5, NOT NOT TRUE), age >= 18, age >= 18, TRUE). It spells the
// shape out independently of fullSimplificationFixture, so an input that is
// already simplified cannot pass.
func checkFullSimplificationInput(pred predicates.QueryPredicate) error {
	and, ok := pred.(*predicates.AndPredicate)
	if !ok || len(and.SubPredicates) != 4 {
		return fmt.Errorf("input is %T, want a 4-child AndPredicate", pred)
	}
	nested, ok := and.SubPredicates[0].(*predicates.AndPredicate)
	if !ok || len(nested.SubPredicates) != 2 {
		return fmt.Errorf("first child is %T, want a nested 2-child AndPredicate", and.SubPredicates[0])
	}
	literalFive := func(v values.Value) bool {
		c, ok := v.(*values.ConstantValue)
		return ok && c.Value == int64(5)
	}
	eq, ok := nested.SubPredicates[0].(*predicates.ComparisonPredicate)
	if !ok || eq.Comparison.Type != predicates.ComparisonEquals || !literalFive(eq.Operand) || !literalFive(eq.Comparison.Operand) {
		return errors.New("nested conjunction does not start with 5 = 5")
	}
	outerNot, ok := nested.SubPredicates[1].(*predicates.NotPredicate)
	if !ok {
		return errors.New("nested conjunction does not end with NOT NOT TRUE")
	}
	innerNot, ok := outerNot.Child.(*predicates.NotPredicate)
	if !ok {
		return errors.New("nested conjunction does not end with NOT NOT TRUE")
	}
	if c, ok := innerNot.Child.(*predicates.ConstantPredicate); !ok || c.Value != predicates.TriTrue {
		return errors.New("nested conjunction does not end with NOT NOT TRUE")
	}
	for i := 1; i <= 2; i++ {
		age, ok := and.SubPredicates[i].(*predicates.ComparisonPredicate)
		if !ok || age.Comparison.Type != predicates.ComparisonGreaterThanEq {
			return fmt.Errorf("child %d is not an age >= comparison", i)
		}
		if c, ok := age.Comparison.Operand.(*values.ConstantValue); !ok || c.Value != int64(18) {
			return fmt.Errorf("child %d does not compare against 18", i)
		}
		field, ok := values.AsFieldValue(age.Operand)
		if !ok || field.Path() == nil || !slices.Equal(field.Path().Ordinals(), []int{0}) {
			return fmt.Errorf("child %d does not read field ordinal 0", i)
		}
	}
	if !predicates.PredicateEquals(and.SubPredicates[1], and.SubPredicates[2]) {
		return errors.New("the two age predicates differ")
	}
	if c, ok := and.SubPredicates[3].(*predicates.ConstantPredicate); !ok || c.Value != predicates.TriTrue {
		return errors.New("last child is not the outer TRUE")
	}
	return nil
}

// fullSimplificationWant builds the expected result without any code shared
// with fullSimplificationFixture: the nested conjunction survives and the
// duplicate age predicate and the outer TRUE are gone.
func fullSimplificationWant(tb testing.TB) predicates.QueryPredicate {
	tb.Helper()
	_, fields := benchExactFields(tb, "age")
	return predicates.NewAnd(
		predicates.NewAnd(
			predicates.NewComparisonPredicate(
				&values.ConstantValue{Value: int64(5), Typ: values.NullableLong},
				predicates.Comparison{Type: predicates.ComparisonEquals, Operand: values.LiteralValue(int64(5))},
			),
			predicates.NewNot(predicates.NewNot(predicates.NewConstantPredicate(predicates.TriTrue))),
		),
		predicates.NewComparisonPredicate(
			fields[0],
			predicates.Comparison{Type: predicates.ComparisonGreaterThanEq, Operand: values.LiteralValue(int64(18))},
		),
	)
}

// assertFullSimplificationFixture requires input to be the pinned
// pre-simplification tree before checking Simplify's output against the
// independently built result.
func assertFullSimplificationFixture(tb testing.TB, input predicates.QueryPredicate, rules []CascadesRule) {
	tb.Helper()
	if err := checkFullSimplificationInput(input); err != nil {
		tb.Fatalf("simplification input: %v", err)
	}
	assertSimplificationTree(tb, mustSimplify(tb, input, rules), fullSimplificationWant(tb))
}

func TestFullSimplificationInputGuard(t *testing.T) {
	t.Parallel()
	build := fullSimplificationFixture(t)
	if err := checkFullSimplificationInput(build()); err != nil {
		t.Fatalf("benchmark fixture rejected: %v", err)
	}
	want := fullSimplificationWant(t).(*predicates.AndPredicate)
	nested, age := want.SubPredicates[0], want.SubPredicates[1]
	trueP := func() predicates.QueryPredicate { return predicates.NewConstantPredicate(predicates.TriTrue) }
	for name, input := range map[string]predicates.QueryPredicate{
		"already simplified":      predicates.NewAnd(nested, age),
		"duplicate age removed":   predicates.NewAnd(nested, age, trueP()),
		"outer TRUE removed":      predicates.NewAnd(nested, age, age),
		"nested conjunction flat": predicates.NewAnd(nested.Children()[0], nested.Children()[1], age, age, trueP()),
		"nested conjunction gone": predicates.NewAnd(age, age, trueP()),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			if err := checkFullSimplificationInput(input); err == nil {
				t.Fatal("checkFullSimplificationInput accepted a different input")
			}
		})
	}
}
