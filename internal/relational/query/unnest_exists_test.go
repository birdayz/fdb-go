package query

import (
	"sort"
	"strings"
	"testing"

	"fdb.dev/internal/testinstruments/querycensus"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
)

func rawOrderTagsUnnest(t testing.TB, tr *cascadesTranslator, alias, atAlias string) *logical.LogicalUnnest {
	t.Helper()
	u, _ := rawBoundProtoUnnest(t, tr.md, "Order", "O", []string{"o", "TAGS"}, alias, atAlias, "TAGS")
	return u
}

func rawNullSuppliedOrderTagsUnnest(t testing.TB, tr *cascadesTranslator, alias, atAlias string) *logical.LogicalUnnest {
	t.Helper()
	layout, path := rawProtoPath(t, tr.md, "Order", "TAGS")
	u, _ := rawBoundUnnest(t, []string{"o", "TAGS"}, alias, atAlias, "O", rawNullSuppliedLayout(layout), path...)
	return u
}

// The under-existential unnest. A single-source lateral unnest under
// WHERE-EXISTS used to be forced name-model (t.unnestUnderExistential
// declined the ordinal seed, because the existential rebase read outer-leg
// refs by name and panicked on baked ofOrdinal refs). It now gates ordinal
// like any other single-source unnest: the mixed seed carries executor
// windows, so the EXISTS correlation's outer-leg refs stay LEG-RELATIVE and
// the executor rebases them positionally — no translator prediction.

// TestUnnestUnderExistsGatesOrdinal proves the decline lift: a single-source
// unnest translated with unnestUnderExistential=true seeds the ORDINAL RC
// (baked outer run + direct-QOV element), never the name-model anchored
// record.
func TestUnnestUnderExistsGatesOrdinal(t *testing.T) {
	t.Parallel()
	tr := newGateTranslator(t)
	// FROM Order o, o.tags AS X — single source with a real array column, under
	// an existential.
	j := logical.NewJoin(scan("Order", "o"),
		rawOrderTagsUnnest(t, tr, "X", ""),
		logical.JoinInner, "")
	tctx := translateCtx{unnestUnderExistential: true}
	expr := tr.translateUnnestJoin(tctx, j, j.Right.(*logical.LogicalUnnest)).expr //nolint:errcheck // fixture
	if expr == nil {
		t.Fatalf("translation failed: %v", tr.translateErr)
	}
	sel, ok := expr.(*expressions.SelectExpression)
	if !ok {
		t.Fatalf("unnest expr = %T, want a SelectExpression", expr)
	}
	rc, ok := sel.GetResultValue().(*values.RecordConstructorValue)
	if !ok {
		t.Fatalf("unnest seed = %T, want an RC", sel.GetResultValue())
	}
	// Every OUTER field is a baked frontier-pinned ofOrdinal (the ordinal seed).
	outerType := tr.ordinalLegType(tctx, scan("Order", "o"))
	for i := 0; i < len(outerType.Fields); i++ {
		fv, isFV := values.AsFieldValue(rc.Fields[i].Value)
		if !isFV || !fv.Path().IsFrontierPinned() {
			t.Fatalf("outer field %d = %T, want a baked frontier-pinned ofOrdinal", i, rc.Fields[i].Value)
		}
	}
}

// TestSeedWindowAuthority pins the structural invariant: BOTH the
// mixed no-AT seed and the fully-baked AS+AT seed yield executor windows
// (values.OrdinalSeedLegWindows non-nil), so the translator NEVER pre-rebases an
// ordinal EXISTS correlation — the executor's positional rebase is the ONE
// authority. The mixed seed's bare-QOV element gets its OWN synthesized 1-field
// window (the emergent fix that dissolved the shadow / outer-only / collision
// declines). This is the planner side of the cross-agreement invariant with the
// executor's unnestMixedSeedSpans.
func TestSeedWindowAuthority(t *testing.T) {
	t.Parallel()
	tr := newGateTranslator(t)
	outerCorr := values.NamedCorrelationIdentifier("o")
	innerCorr := values.NamedCorrelationIdentifier("X")
	outer := scan("Order", "o")

	// Mixed no-AT seed: now yields windows — the baked outer prefix PLUS a
	// synthesized 1-field element window at the last slot (keyed by the AS alias).
	mixed := tr.unnestOrdinalSeed(translateCtx{}, outer, outerCorr, innerCorr,
		rawOrderTagsUnnest(t, tr, "X", ""), values.NotNullString)
	mixedRC, ok := mixed.(*values.RecordConstructorValue)
	if !ok {
		t.Fatalf("mixed seed = %T, want an RC", mixed)
	}
	w, mt := values.OrdinalSeedLegWindows(mixedRC)
	if w == nil {
		t.Fatal("mixed no-AT seed yielded NO executor windows — the structural fix requires the synthesized element window (translator must not pre-rebase)")
	}
	n := len(mixedRC.Fields)
	elemWin, hasElem := w[values.NamedCorrelationIdentifier("X")]
	if !hasElem || elemWin.Offset != n-1 || len(elemWin.Typ.Fields) != 1 {
		t.Fatalf("mixed seed element window = %+v (present=%v), want a 1-field window at slot %d keyed by the AS alias X", elemWin, hasElem, n-1)
	}
	if mt == nil || len(mt.Fields) != n {
		t.Fatalf("mixed seed merged type = %v, want %d fields", mt, n)
	}

	// Fully-baked AS+AT seed: NON-nil windows (pristine path, unchanged).
	atSeed := tr.unnestOrdinalSeed(translateCtx{}, outer, outerCorr, innerCorr,
		rawOrderTagsUnnest(t, tr, "X", "O"), values.NotNullString)
	atRC, ok := atSeed.(*values.RecordConstructorValue)
	if !ok {
		t.Fatalf("AT seed = %T, want an RC", atSeed)
	}
	if w, _ := values.OrdinalSeedLegWindows(atRC); w == nil {
		t.Fatal("fully-baked AS+AT seed yielded NO executor windows — it must be non-nil (pristine path)")
	}
}

// TestUnnestExistsOrdinalRebasePinsTheFullPath pins the contract between the
// translator's buried-EXISTS rebase and the positional executor. The rebased
// root is a machinery-owned slot in the merged seed, so it must be frontier
// pinned; a nested member remains an ordinary semantic suffix. Using the
// general field resolver here produces the same ordinals and exact leaf type,
// but silently drops the pin and makes unnestExistsRefSurvivesUnbaked reject
// the otherwise valid predicate.
func TestUnnestExistsOrdinalRebasePinsTheFullPath(t *testing.T) {
	t.Parallel()
	nestedType := &values.RecordType{RecordName: "NESTED", Fields: []values.Field{
		{Name: "LEAF", Ordinal: 0, FieldType: values.NotNullLong},
	}}
	outerType := &values.RecordType{RecordName: "MA", Fields: []values.Field{
		{Name: "N", Ordinal: 0, FieldType: nestedType},
	}}
	mergedType := &values.RecordType{RecordName: "MERGED", Fields: []values.Field{
		{Name: "N", Ordinal: 0, FieldType: nestedType},
		{Name: "EL", Ordinal: 1, FieldType: nestedType},
	}}
	mergedCorr := values.NamedCorrelationIdentifier("X")

	assertPath := func(t *testing.T, value values.Value, correlation string, pinned bool, want ...int) values.FieldValue {
		t.Helper()
		field := exactTestFieldView(t, value)
		if field.Path().IsFrontierPinned() != pinned {
			t.Fatalf("path %v frontier-pinned = %v, want %v", field.Path().Ordinals(), field.Path().IsFrontierPinned(), pinned)
		}
		got := field.Path().Ordinals()
		if len(got) != len(want) {
			t.Fatalf("path = %v, want %v", got, want)
		}
		for i := range want {
			if got[i] != want[i] {
				t.Fatalf("path = %v, want %v", got, want)
			}
		}
		owner, ok := values.AsQuantifiedObjectValue(field.ChildValue())
		if !ok || owner.Correlation() != values.NamedCorrelationIdentifier(correlation) {
			t.Fatalf("owner = %v, want exact QOV(%s)", field.ChildValue(), correlation)
		}
		return field
	}

	t.Run("outer leg", func(t *testing.T) {
		t.Parallel()
		ordinary := exactTestField(t, exactTestQOV(t, "MA", outerType), 0, 0)
		assertPath(t, ordinary, "MA", false, 0, 0)
		predicate := predicates.NewComparisonPredicate(ordinary, predicates.Comparison{
			Type: predicates.ComparisonEquals, Operand: values.LiteralValue(int64(7)),
		})
		out, ok := rebaseUnnestOuterLegPredicateOrdinal(
			predicate, outerType, mergedType, map[string]struct{}{"MA": {}}, mergedCorr)
		if !ok {
			t.Fatal("exact nested outer-leg rebase declined")
		}
		comparison, ok := out.(*predicates.ComparisonPredicate)
		if !ok {
			t.Fatalf("rebased predicate = %T, want comparison", out)
		}
		field := assertPath(t, comparison.Operand, "X", true, 0, 0)
		if !field.ResultType().Equals(values.NotNullLong) {
			t.Fatalf("rebased leaf type = %v, want LONG", field.ResultType())
		}
		// Values are immutable: the semantic source-relative read itself must not
		// acquire a physical pin as a side effect of rebasing its predicate.
		assertPath(t, ordinary, "MA", false, 0, 0)

		wrongNested := &values.RecordType{RecordName: "NESTED", Fields: []values.Field{
			{Name: "LEAF", Ordinal: 0, FieldType: values.NotNullString},
		}}
		wrongMerged := &values.RecordType{RecordName: "MERGED", Fields: []values.Field{
			{Name: "N", Ordinal: 0, FieldType: wrongNested},
			{Name: "EL", Ordinal: 1, FieldType: nestedType},
		}}
		if _, ok := rebaseUnnestOuterLegPredicateOrdinal(
			predicate, outerType, wrongMerged, map[string]struct{}{"MA": {}}, mergedCorr); ok {
			t.Fatal("outer-leg rebase admitted a merged slot with a different exact leaf type")
		}
	})

	t.Run("element", func(t *testing.T) {
		t.Parallel()
		ordinary := exactTestField(t, exactTestQOV(t, "X", mergedType), 1, 0)
		assertPath(t, ordinary, "X", false, 1, 0)
		predicate := predicates.NewComparisonPredicate(ordinary, predicates.Comparison{
			Type: predicates.ComparisonEquals, Operand: values.LiteralValue(int64(7)),
		})
		out := bakeUnnestElementRefOrdinal(
			predicate, map[string]int{"EL": 1}, mergedCorr, mergedType)
		comparison, ok := out.(*predicates.ComparisonPredicate)
		if !ok {
			t.Fatalf("baked predicate = %T, want comparison", out)
		}
		assertPath(t, comparison.Operand, "X", true, 1, 0)
		assertPath(t, ordinary, "X", false, 1, 0)

		// A same-named member owned by the existential's inner table is not an
		// unnest element. It stays source-relative and unpinned.
		foreignType := &values.RecordType{RecordName: "INNER", Fields: []values.Field{
			{Name: "EL", Ordinal: 0, FieldType: nestedType},
		}}
		foreign := exactTestField(t, exactTestQOV(t, "INNER", foreignType), 0, 0)
		foreignPredicate := predicates.NewComparisonPredicate(foreign, predicates.Comparison{
			Type: predicates.ComparisonEquals, Operand: values.LiteralValue(int64(7)),
		})
		foreignOut := bakeUnnestElementRefOrdinal(
			foreignPredicate, map[string]int{"EL": 1}, mergedCorr, mergedType)
		foreignComparison := foreignOut.(*predicates.ComparisonPredicate)
		assertPath(t, foreignComparison.Operand, "INNER", false, 0, 0)
	})
}

func TestUnnestExistsRangePredicateRebase(t *testing.T) {
	t.Parallel()
	outerType := &values.RecordType{Fields: []values.Field{{Name: "ID", Ordinal: 0, FieldType: values.NotNullLong}}}
	mergedType := &values.RecordType{Fields: []values.Field{
		{Name: "ID", Ordinal: 0, FieldType: values.NotNullLong},
		{Name: "EL", Ordinal: 1, FieldType: values.NotNullLong},
	}}
	mergedCorr := values.NamedCorrelationIdentifier("BOX")
	outerLegs := map[string]struct{}{"OUTER": {}}
	for _, owner := range []string{"OUTER", "BOX", "INNER"} {
		for _, position := range []string{"anchor", "operand"} {
			t.Run(owner+"/"+position, func(t *testing.T) {
				t.Parallel()
				field := exactTestField(t, exactTestQOV(t, owner, outerType), 0)
				var expectedField values.Value = field
				if owner != "INNER" {
					slot := 0
					if owner == "BOX" {
						slot = 1
						field = exactTestField(t, exactTestQOV(t, owner, mergedType), slot)
					}
					var err error
					expectedField, err = values.ResolveOrdinalSeedAccess(exactTestQOV(t, "BOX", mergedType), slot, nil)
					if err != nil {
						t.Fatal(err)
					}
				}
				foreign := exactTestField(t, exactTestQOV(t, "INNER", outerType), 0)
				makePredicate := func(referenced values.Value) predicates.QueryPredicate {
					anchor, operand := referenced, values.LiteralValue(int64(7))
					if position == "operand" {
						anchor, operand = foreign, referenced
					}
					first := predicates.NewRangeConstraintsBuilder()
					for _, comparison := range []predicates.Comparison{
						{Type: predicates.ComparisonEquals, Operand: operand},
						{Type: predicates.ComparisonGreaterThan, Operand: values.LiteralValue(int64(-1))},
						{Type: predicates.ComparisonLessThan, ParameterName: "upper_bound"},
					} {
						if !first.AddComparisonMaybe(comparison) {
							t.Fatal("comparison cannot form a range")
						}
					}
					second := predicates.NewRangeConstraintsBuilder()
					if !second.AddComparisonMaybe(predicates.Comparison{Type: predicates.ComparisonEquals, Operand: values.LiteralValue(int64(99))}) {
						t.Fatal("equality cannot form a range")
					}
					ranged := predicates.NewPredicateWithValueAndRanges(anchor, []*predicates.RangeConstraints{first.Build(), second.Build()})
					return predicates.WithAtomicity(predicates.NewNot(ranged), true)
				}
				before := makePredicate(field)
				if got := unnestExistsRefSurvivesUnbaked(before, outerLegs, mergedCorr); got != (owner != "INNER") {
					t.Errorf("unbaked range detection=%v, owner=%s", got, owner)
				}
				out, ok := rebaseUnnestOuterLegPredicateOrdinal(before, outerType, mergedType, outerLegs, mergedCorr)
				if !ok {
					t.Fatal("valid range rebase declined")
				}
				out = bakeUnnestElementRefOrdinal(out, map[string]int{"EL": 1}, mergedCorr, mergedType)
				if !predicates.PredicateEquals(out, makePredicate(expectedField)) || !predicates.IsAtomic(out) {
					t.Fatalf("range rewrite changed structure or retained a stale binding: %v", out)
				}
				if unnestExistsRefSurvivesUnbaked(out, outerLegs, mergedCorr) {
					t.Fatal("rewritten range retained an unbaked reference")
				}
				if owner == "INNER" && out != before {
					t.Fatal("foreign-only range lost pointer stability")
				}
				if !predicates.PredicateEquals(before, makePredicate(field)) || exactTestFieldView(t, field).Path().IsFrontierPinned() {
					t.Fatal("range rewrite mutated its input")
				}
			})
		}
	}
}

// TestMultiAliasOuterGatesOrdinal pins the coupled fix that lets a
// multi-alias OUTER box gate under EXISTS. A merge-opaque FULL OUTER box has
// clusterArity 1 but binds TWO aliases; naively rebasing such an outer under
// EXISTS resolves a column by flat first-match and cannot disambiguate the
// two legs' same-named columns. The fix couples two conditions on the SAME
// boxGatesFresh predicate: a fresh-gating OUTER box (1) BUILDS a positional
// row (the box-outer translateRef clears its enclosure) AND (2) has its seed
// admitted (unnestExistsSeedSafe), so the ordinal seed FIRES and the per-leg
// windows disambiguate the dup-named legs by their [Start,Width) windows.
// Both conditions flip TOGETHER through the one boxGatesFresh predicate; the
// sqldriver FDB full-outer-unnest-exists scenario proves the rows are
// correct-leg-bound (a qualified ref to the null-supplied leg resolves to
// THAT leg) and that the multi-source INNER cluster (`FROM A, B, A.arr AS
// x`) still stays name-model (boxGatesFresh excludes it via JoinInner).
func TestMultiAliasOuterGatesOrdinal(t *testing.T) {
	t.Parallel()
	tr := newGateTranslator(t)
	// FROM (Order o FULL OUTER JOIN Customer c), o.TAGS AS X — a 2-alias outer.
	outer := logical.NewJoin(scan("Order", "o"), scan("Customer", "c"), logical.JoinFull, "")
	storedLayout, path := rawProtoPath(t, tr.md, "Order", "TAGS")
	// FULL null-supplies every visible column of this owner, independently of
	// the stored protobuf field's original nullability.
	ownerLayout := rawNullSuppliedLayout(storedLayout)
	unnest, _ := rawBoundUnnest(t, []string{"o", "TAGS"}, "X", "", "O", ownerLayout, path...)
	j := logical.NewJoin(outer, unnest, logical.JoinInner, "")
	tctx := translateCtx{unnestUnderExistential: true}
	expr := tr.translateUnnestJoin(tctx, j, j.Right.(*logical.LogicalUnnest)).expr //nolint:errcheck // fixture
	if expr == nil {
		t.Fatalf("translation failed: %v", tr.translateErr)
	}
	sel, ok := expr.(*expressions.SelectExpression)
	if !ok {
		t.Fatalf("unnest expr = %T, want a SelectExpression", expr)
	}
	rc, ok := sel.GetResultValue().(*values.RecordConstructorValue)
	if !ok {
		t.Fatalf("unnest seed = %T, want an RC", sel.GetResultValue())
	}
	// The ordinal seed must carry per-leg windows so the box's two legs
	// disambiguate positionally. A nil window set would mean the seed fell
	// back to flat name-resolution — the very ambiguity this fix closes.
	if w, _ := values.OrdinalSeedLegWindows(rc); w == nil {
		t.Fatal("ordinal seed yielded NO executor windows — the dup-named box legs cannot disambiguate without them")
	}
}

// TestMultiSourceInnerClusterDeclines is the negative control: a
// MULTI-SOURCE INNER cluster (`FROM A, B, A.arr AS x`) is NOT a fresh-gating
// outer box (boxGatesFresh excludes JoinInner), so its binary seed DECLINES
// under EXISTS. Admitting it would gate the cluster ordinal while its seed
// still declines the flattened multi-source outer — wrong rows. There is no
// name-model fallback anymore, so the decline is a LOUD nil, never a silent
// name-model seed.
func TestMultiSourceInnerClusterDeclines(t *testing.T) {
	t.Parallel()
	tr := newGateTranslator(t)
	// FROM (Order o INNER JOIN Customer c), o.TAGS AS X — a 2-alias INNER outer.
	outer := logical.NewJoin(scan("Order", "o"), scan("Customer", "c"), logical.JoinInner, "")
	j := logical.NewJoin(outer, rawOrderTagsUnnest(t, tr, "X", ""), logical.JoinInner, "")
	tctx := translateCtx{unnestUnderExistential: true}
	if expr := tr.translateUnnestJoin(tctx, j, j.Right.(*logical.LogicalUnnest)).expr; expr != nil { //nolint:errcheck // fixture
		t.Fatalf("multi-source INNER cluster under EXISTS must DECLINE (correct-or-loud; the name-model fallback is deleted), got %T", expr)
	}
}

// TestBoxGatePredicates directly pins the two gating predicates as REAL
// regression sentinels. The AnchoredJoin/rows observables alone are MASKED:
// an INNER cluster's seed declines via clusterArity>=2 regardless of
// boxGatesFresh, and a LEFT/RIGHT box's seed likewise declines via
// clusterArity — so deleting the JoinInner exclusion, or widening the build
// condition back to plain boxGatesFresh, would leave those tests green while
// re-introducing the "positional box under a name-model builder" wrong-rows
// defect. These direct assertions turn such a change RED:
//   - boxGatesFresh gates every OUTER box (LEFT/RIGHT/FULL) fresh, never INNER.
//   - boxOuterBuildsPositional (the build condition) is true ONLY for a FULL
//     box (clusterArity==1). A LEFT/RIGHT box gates fresh yet must NOT build
//     positional (clusterArity>=2 → its seed stays name-model); an INNER cluster
//     neither gates fresh nor builds.
func TestBoxGatePredicates(t *testing.T) {
	t.Parallel()
	tr := newGateTranslator(t)
	tctx := translateCtx{unnestUnderExistential: true}
	mk := func(kind logical.JoinKind) logical.LogicalOperator {
		return logical.NewJoin(scan("Order", "o"), scan("Customer", "c"), kind, "")
	}
	for _, tc := range []struct {
		name        string
		op          logical.LogicalOperator
		gatesFresh  bool
		buildsPosnl bool
	}{
		{"FULL", mk(logical.JoinFull), true, true},
		{"LEFT", mk(logical.JoinLeft), true, false},
		{"RIGHT", mk(logical.JoinRight), true, false},
		{"INNER", mk(logical.JoinInner), false, false},
	} {
		if got := tr.boxGatesFresh(tctx, tc.op); got != tc.gatesFresh {
			t.Errorf("boxGatesFresh(%s) = %v, want %v", tc.name, got, tc.gatesFresh)
		}
		if got := tr.boxOuterBuildsPositional(tctx, tc.op); got != tc.buildsPosnl {
			t.Errorf("boxOuterBuildsPositional(%s) = %v, want %v", tc.name, got, tc.buildsPosnl)
		}
	}

	// A FULL box with a CLUSTERED (INNER-join) LEG ORDINALIZES: its buried
	// columns ARE concatenated and a buried EXISTS ref resolves by window
	// (verified end-to-end). So it ADMITS (gates + builds positional). A
	// regular WHERE conjunct on a buried leg is separately declined by the
	// outer-conjunct narrowing.
	clusteredFull := logical.NewJoin(
		logical.NewJoin(scan("Order", "o"), scan("Customer", "c"), logical.JoinInner, ""),
		scan("TypedRecord", "d"), logical.JoinFull, "",
	)
	if !tr.boxGatesFresh(tctx, clusteredFull) {
		t.Error("boxGatesFresh(clustered-INNER-leg FULL) = false, want true — an INNER-cluster buried leg's leaves are windowed")
	}
	if !tr.boxOuterBuildsPositional(tctx, clusteredFull) {
		t.Error("boxOuterBuildsPositional(clustered-INNER-leg FULL) = false, want true — the buried INNER cluster is admitted")
	}

	// A nested OUTER box buried INSIDE an admitted INNER cluster
	// (`((Order LEFT Customer) JOIN TypedRecord) FULL OUTER scan`) is ALSO admitted
	// — the peel is intentionally shallow, and the machinery recurses to
	// null-supply the nested LEFT box through the positional build (verified). This
	// pins that legExposesBuriedOuterBox is NOT recursive — a future "tightening"
	// into a recursive exclusion would wrongly decline this working shape.
	nestedOuterInInner := logical.NewJoin(
		logical.NewJoin(
			logical.NewJoin(scan("Order", "o"), scan("Customer", "c"), logical.JoinLeft, ""),
			scan("TypedRecord", "d"), logical.JoinInner, "",
		),
		scan("Order", "o2"), logical.JoinFull, "",
	)
	if !tr.boxGatesFresh(tctx, nestedOuterInInner) {
		t.Error("boxGatesFresh(nested-OUTER-in-INNER FULL) = false, want true — an outer box buried inside an INNER cluster ordinalizes correctly (shallow peel)")
	}

	// EXCLUDED buried-OUTER-box legs: a DIRECT outer box (nested-FULL), and any
	// PROJECT-wrapped join — buried bounds are recorded through gatedLegBox,
	// which peels FILTERS only, so a projected inner cluster would build
	// positional without its buried windows. The wrapper-peel remembers it
	// peeled a projection: a projected join is excluded regardless of kind. A
	// FILTER over a join is transparent (the builder places one directly above
	// an inner cluster under an OUTER join when it folds that cluster's
	// ON-clause EXISTS in place; the leg is windowed exactly as the bare
	// cluster) — admitted, and a filtered OUTER box is still its own slice.
	leftBox := func() logical.LogicalOperator {
		return logical.NewJoin(scan("Order", "o"), scan("Customer", "c"), logical.JoinLeft, "")
	}
	innerCluster := func() logical.LogicalOperator {
		return logical.NewJoin(scan("Order", "o"), scan("Customer", "c"), logical.JoinInner, "")
	}
	for _, tc := range []struct {
		name string
		leg  logical.LogicalOperator
	}{
		{"nested-FULL (direct outer)", logical.NewJoin(scan("Order", "o"), scan("Customer", "c"), logical.JoinFull, "")},
		{"Filter(LEFT-box)", logical.NewFilter(leftBox(), "1 = 1")},
		{"Project(LEFT-box)", logical.NewProject(leftBox(), []string{"order_id"}, []string{""})},
		{"Project(INNER-cluster)", logical.NewProject(innerCluster(), []string{"order_id"}, []string{""})},
		// A PROJECTED join buried INSIDE an admitted INNER cluster —
		// `(Project(A JOIN B) JOIN C) FULL OUTER D`. The top leg is a direct INNER
		// cluster (admitted by kind), but its projected sub-join gets no buried
		// windows → excluded by the recursive hasWrappedBuriedJoin walk. A
		// shallow (non-recursive) INNER admit would wrongly let this build positional.
		{"projected-join-in-INNER", logical.NewJoin(logical.NewProject(innerCluster(), []string{"order_id"}, []string{""}), scan("TypedRecord", "e"), logical.JoinInner, "")},
	} {
		box := logical.NewJoin(tc.leg, scan("TypedRecord", "d"), logical.JoinFull, "")
		if tr.boxGatesFresh(tctx, box) {
			t.Errorf("boxGatesFresh(%s FULL OUTER scan) = true, want false — a projected join / direct outer box is not windowed here", tc.name)
		}
		if tr.boxOuterBuildsPositional(tctx, box) {
			t.Errorf("boxOuterBuildsPositional(%s FULL OUTER scan) = true, want false", tc.name)
		}
	}
	for _, tc := range []struct {
		name string
		leg  logical.LogicalOperator
	}{
		{"Filter(INNER-cluster)", logical.NewFilter(innerCluster(), "1 = 1")},
		{"filtered-join-in-INNER", logical.NewJoin(logical.NewFilter(innerCluster(), "1 = 1"), scan("TypedRecord", "e"), logical.JoinInner, "")},
	} {
		box := logical.NewJoin(tc.leg, scan("TypedRecord", "d"), logical.JoinFull, "")
		if !tr.boxGatesFresh(tctx, box) {
			t.Errorf("boxGatesFresh(%s FULL OUTER scan) = false, want true — a filtered inner cluster is windowed through gatedLegBox", tc.name)
		}
		if !tr.boxOuterBuildsPositional(tctx, box) {
			t.Errorf("boxOuterBuildsPositional(%s FULL OUTER scan) = false, want true", tc.name)
		}
	}
}

// TestClusteredBoxSeedsOrdinal is the white-box pin that the clustered-INNER
// FULL box's SEED actually fires ORDINAL. The end-to-end rows alone are
// OVER-DETERMINED (the name-model path yields the same rows too, via
// qualified keys), and TestBoxGatePredicates proves only that the GATE
// opens, not that unnestOrdinalSeed produced an ordinal RC. A revert at the
// seed-gate call site (not touching boxGatesFresh) would leave both green —
// this closes that silent gap, mirroring TestMultiAliasOuterGatesOrdinal for
// the clustered shape.
func TestClusteredBoxSeedsOrdinal(t *testing.T) {
	t.Parallel()
	tr := newGateTranslator(t)
	tctx := translateCtx{unnestUnderExistential: true}
	// FROM ((Order o INNER JOIN Customer c) FULL OUTER JOIN TypedRecord d),
	// o.TAGS AS X — the clustered-INNER FULL box, NO outer conjunct.
	outer := logical.NewJoin(
		logical.NewJoin(scan("Order", "o"), scan("Customer", "c"), logical.JoinInner, ""),
		scan("TypedRecord", "d"), logical.JoinFull, "",
	)
	j := logical.NewJoin(outer, rawNullSuppliedOrderTagsUnnest(t, tr, "X", ""), logical.JoinInner, "")
	expr := tr.translateUnnestJoin(tctx, j, j.Right.(*logical.LogicalUnnest)).expr //nolint:errcheck // fixture
	if expr == nil {
		t.Fatalf("translation failed: %v", tr.translateErr)
	}
	sel, ok := expr.(*expressions.SelectExpression)
	if !ok {
		t.Fatalf("unnest expr = %T, want a SelectExpression", expr)
	}
	rc, ok := sel.GetResultValue().(*values.RecordConstructorValue)
	if !ok {
		t.Fatalf("unnest seed = %T, want an RC", sel.GetResultValue())
	}
	if w, _ := values.OrdinalSeedLegWindows(rc); w == nil {
		t.Fatal("clustered-INNER ordinal seed yielded NO executor windows — the buried leaves cannot resolve without them")
	}
}

// TestShadowAliasGatesOrdinal pins the emergent shadow-column fix.
// When the unnest AS alias equals an outer column name (`o.TAGS AS PRICE` over
// Order, which has a PRICE column), the mixed seed still GATES ORDINAL — it is NOT
// declined. The element gets its own synthesized 1-field window (keyed by the AS
// alias PRICE) DISTINCT from the outer PRICE column's window, so the element ref
// binds POSITIONALLY (executor hoist), never name-resolving over the duplicate
// "PRICE" columns. This is the structural fix that replaced the old shadow decline
// (previously this seeded ANCHORED). The two windows carry the same NAME but
// distinct correlations (outer table alias vs the element correlation), so there
// is no collision.
func TestShadowAliasGatesOrdinal(t *testing.T) {
	t.Parallel()
	tr := newGateTranslator(t)
	// FROM Order o, o.TAGS AS PRICE — the AS alias shadows Order's PRICE column.
	j := logical.NewJoin(scan("Order", "o"),
		rawOrderTagsUnnest(t, tr, "PRICE", ""),
		logical.JoinInner, "")
	tctx := translateCtx{unnestUnderExistential: true}
	expr := tr.translateUnnestJoin(tctx, j, j.Right.(*logical.LogicalUnnest)).expr //nolint:errcheck // fixture
	if expr == nil {
		t.Fatalf("translation failed: %v", tr.translateErr)
	}
	sel, ok := expr.(*expressions.SelectExpression)
	if !ok {
		t.Fatalf("unnest expr = %T, want a SelectExpression", expr)
	}
	rc, ok := sel.GetResultValue().(*values.RecordConstructorValue)
	if !ok {
		t.Fatalf("unnest seed = %T, want an RC", sel.GetResultValue())
	}
	// The element gets its OWN 1-field window at the last slot (offset n-1),
	// distinct from the outer PRICE column's window — so the element binds
	// positionally, never name-resolving over the duplicate "PRICE" columns.
	w, _ := values.OrdinalSeedLegWindows(rc)
	if w == nil {
		t.Fatal("shadowing mixed seed yielded NO windows — it must, so the element binds positionally")
	}
	hasElemWin := false
	for _, win := range w {
		if win.Offset == len(rc.Fields)-1 && len(win.Typ.Fields) == 1 {
			hasElemWin = true
		}
	}
	if !hasElemWin {
		t.Fatalf("no synthesized 1-field element window at slot %d — the element would name-resolve over the shadowed name", len(rc.Fields)-1)
	}
}

// TestOrdinalSlotInLegWindow pins the per-leg-window rebase primitive — one of
// two coordinating mechanisms the multi-alias-under-EXISTS fix needs; the
// other is the executor's below-FOD hoist rule. A qualified outer-leg ref
// into a MULTI-ALIAS outer (rt.Legs populated) resolves to the NAMED leg's
// slot, not the flat first-match, so two aliases' same-named columns
// disambiguate. A single-alias outer (no rt.Legs) keeps the flat lookup.
func TestOrdinalSlotInLegWindow(t *testing.T) {
	t.Parallel()
	// Merged prefix of two legs A[0,2) and B[2,2), BOTH with dup-named ID + X —
	// built directly (NewRecordType would reject the duplicate field names).
	rt := &values.RecordType{
		Fields: []values.Field{
			{Name: "ID", FieldType: values.NotNullLong, Ordinal: 0},
			{Name: "X", FieldType: values.NotNullLong, Ordinal: 1},
			{Name: "ID", FieldType: values.NotNullLong, Ordinal: 2},
			{Name: "X", FieldType: values.NotNullLong, Ordinal: 3},
			{Name: "ID", FieldType: values.NotNullLong, Ordinal: 4},
			{Name: "X", FieldType: values.NotNullLong, Ordinal: 5},
		},
		// The legs STATE their identities: the resolver asks an identity question, so
		// a fixture that supplied only text would be testing a code path that no
		// longer exists.
		Legs: []values.RecordTypeLeg{
			values.NewRecordTypeLeg(values.LegKindFlatRun, values.NamedCorrelationIdentifier("A"), "A", 0, 2),
			values.NewRecordTypeLeg(values.LegKindFlatRun, values.NamedCorrelationIdentifier("B"), "B", 2, 2),
			// A PLANNER-MINTED leg: lowercase identity, UPPER text. The two namespaces
			// are disjoint by construction and this leg is where that matters.
			values.NewRecordTypeLeg(values.LegKindFlatRun, values.NamedCorrelationIdentifier("q$5"), "Q$5", 4, 2),
		},
	}
	cases := []struct {
		leg, field string
		want       int
		wantOK     bool
	}{
		{"A", "ID", 0, true},
		{"B", "ID", 2, true}, // the fix: NOT the flat first-match 0
		{"A", "X", 1, true},
		{"B", "X", 3, true},
		{"B", "ZZZ", 0, false}, // qualified ref to a column absent from B's window
		{"C", "ID", 0, false},  // qualifier NOT among the legs: LOUD decline, NOT flat first-match 0
		// A case-variant of a leg's identity is a DIFFERENT leg. The alias namespaces
		// are deliberately case-disjoint, and this resolver decides which slot a
		// qualified read probes, so a fold here reads another leg's same-named column.
		{"b", "ID", 0, false},
		// The FORGERY shape, which is the one a text comparison cannot decline. Leg
		// "q$5" below has a MINTED (lowercase) identity and carries the UPPER fold as
		// its Name — the real shape, since the text channel is upper and
		// UniqueCorrelationIdentifier mints lowercase. A quoted user alias "Q$5" is a
		// different leg, but it equals that leg's NAME exactly, so any comparison
		// against Name accepts it and the read lands in the minted leg's window.
		//
		// This is the case that makes the identity conversion load-bearing rather than
		// cosmetic: the plain-text and upper-folded forms both MATCH here, and only
		// values.SameLeg against the leg's own identifier declines.
		{"Q$5", "ID", 0, false},
		{"q$5", "ID", 4, true}, // the minted leg's OWN identity still resolves
	}
	for _, c := range cases {
		got, ok := ordinalSlotInLegWindow(rt, values.NamedCorrelationIdentifier(c.leg), c.field, true)
		if ok != c.wantOK || (ok && got != c.want) {
			t.Errorf("ordinalSlotInLegWindow(%s.%s) = (%d,%v), want (%d,%v)", c.leg, c.field, got, ok, c.want, c.wantOK)
		}
	}
	// SINGLE-alias outer (no rt.Legs): flat whole-row name lookup, backward-compatible.
	single := &values.RecordType{Fields: []values.Field{
		{Name: "ID", FieldType: values.NotNullLong, Ordinal: 0},
		{Name: "V", FieldType: values.NotNullLong, Ordinal: 1},
	}}
	if got, ok := ordinalSlotInLegWindow(single, values.NamedCorrelationIdentifier("T"), "V", false); !ok || got != 1 {
		t.Errorf("single-leg ordinalSlotInLegWindow(T.V) = (%d,%v), want (1,true)", got, ok)
	}
	// MALFORMED window (negative Start): decline, never index at a negative slot.
	bad := &values.RecordType{
		Fields: []values.Field{{Name: "ID", FieldType: values.NotNullLong, Ordinal: 0}},
		Legs:   []values.RecordTypeLeg{{Name: "A", Start: -1, Width: 2}},
	}
	if _, ok := ordinalSlotInLegWindow(bad, values.NamedCorrelationIdentifier("A"), "ID", true); ok {
		t.Error("negative-Start leg window must decline, not panic or resolve")
	}
	// THE FAIL-CLOSED HARDENING, both sides. A MULTI-alias prefix that arrives
	// WITHOUT leg windows must DECLINE — the flat fallback would first-match a
	// dup-named column across aliases (a qualified B.ID resolving to A's slot 0).
	// REACHABILITY NOTE: on the chained/box paths Legs DO propagate
	// (buriedLegBounds handles unnest-right joins and boxes), so no currently
	// reachable shape hits this decline; it is a defensive fail-closed law
	// guarding other paths and future propagation gaps, not a live-path fix.
	// (A distinct bug can produce a similar-looking symptom — WHERE B.ID=20
	// returning {A.ID:20, B.ID:null} — via the lazy scan-pushable fork leaving
	// a foreign-correlation name read; that is a different mechanism from the
	// window-less decline pinned here.)
	// The SAME window-less type resolves flat when the caller is single-alias —
	// the legitimate pristine-prefix path must NOT break.
	noLegs := &values.RecordType{Fields: []values.Field{
		{Name: "ID", FieldType: values.NotNullLong, Ordinal: 0},
		{Name: "SUB", FieldType: values.NotNullLong, Ordinal: 1},
		{Name: "ID", FieldType: values.NotNullLong, Ordinal: 2},
		{Name: "SUB", FieldType: values.NotNullLong, Ordinal: 3},
	}}
	if _, ok := ordinalSlotInLegWindow(noLegs, values.NamedCorrelationIdentifier("B"), "ID", true); ok {
		t.Error("multi-alias prefix WITHOUT windows must decline loudly, never flat-match")
	}
	// A single-alias caller over a DUP-NAMED type declines too, and the fixture
	// above is exactly that shape. The flat fallback resolves by name against the
	// whole type, so two ID columns leave it no honest answer: a first match is
	// indistinguishable from a correct one, and there is no window to bound the
	// search to the alias's own columns. Declining is the only reading.
	if _, ok := ordinalSlotInLegWindow(noLegs, values.NamedCorrelationIdentifier("A"), "ID", false); ok {
		t.Error("single-alias over a DUP-NAMED window-less type must decline — no window bounds the search, so a first match would be a guess")
	}
	// The pristine-prefix path this case exists to protect is the SINGLE-ALIAS
	// one, and a single alias is one table's row: it cannot declare two columns
	// of one name. That is the fixture the guarantee is stated over, and it must
	// keep resolving flat.
	pristine := &values.RecordType{Fields: []values.Field{
		{Name: "ID", FieldType: values.NotNullLong, Ordinal: 0},
		{Name: "SUB", FieldType: values.NotNullLong, Ordinal: 1},
	}}
	if got, ok := ordinalSlotInLegWindow(pristine, values.NamedCorrelationIdentifier("A"), "ID", false); !ok || got != 0 {
		t.Errorf("single-alias window-less flat path = (%d,%v), want (0,true) — the hardening must not break it", got, ok)
	}
}

// TestThreeWayBoxCrossAgreement pins the 3-way cross-agreement a multi-alias
// box requires between three independent computations of the same slot:
// ordinalSlotInLegWindow (over ordinalLegType's box .Legs — the planner's
// leg-window walk) and OrdinalSeedLegWindows (over the baked box mixed
// seed — the seed-window builder) must resolve EVERY box-leaf column to the
// SAME absolute slot. A separate executor fixture pins the seed-window
// builder against the executor's own span computation; this test closes the
// planner-walk <-> seed-window leg, so all three agree. A drift here is a
// silent wrong-alias slot on a dup-named column. The box outer is built
// directly rather than dispatched through translateUnnestJoin — a white-box
// layout pin, not a dispatch change.
//
// THE PRIOR PARENTHETICAL HERE WAS FALSE and is corrected rather than deleted,
// because it contradicted its own sibling in this file and two investigations
// planned work off it. It read "bypassing unnestExistsSeedSafe, which still
// declines it end-to-end". A FULL OUTER box is exactly the shape that gate
// ADMITS: boxGatesFresh gates every OUTER box fresh (pinned directly by
// TestBoxGatePredicates), and unnestExistsSeedSafe's terminal disjunct is
// `len(outerBoundAliases(left)) == 1 || t.boxGatesFresh(left)`, so this
// two-alias box passes on the second arm. TestMultiAliasOuterGatesOrdinal
// dispatches this SAME box shape under EXISTS and proves the ordinal seed
// fires. The direct build here is for white-box access to ordinalLegType, not
// a way around a decline — and the assertion below pins that, so the false
// reading cannot come back as prose.
func TestThreeWayBoxCrossAgreement(t *testing.T) {
	t.Parallel()
	tr := newGateTranslator(t)
	box := logical.NewJoin(scan("Order", "o"), scan("Customer", "c"), logical.JoinFull, "")
	// The gate ADMITS this box under EXISTS. Asserted, not asserted-about: a
	// comment claiming the opposite survived here for two investigations.
	tctx := translateCtx{unnestUnderExistential: true}
	if !tr.unnestExistsSeedSafe(tctx, box, false) {
		t.Fatal("unnestExistsSeedSafe DECLINED a multi-alias FULL OUTER box under EXISTS — " +
			"it must ADMIT it via boxGatesFresh, and TestMultiAliasOuterGatesOrdinal " +
			"depends on the same verdict through the dispatched path")
	}
	tctx = translateCtx{}
	boxType := tr.ordinalLegType(tctx, box)
	if boxType == nil || len(boxType.Legs) < 2 {
		t.Fatalf("box ordinalLegType has no per-leg boundaries: %+v", boxType)
	}
	// The box mixed seed: the baked box concat over one box QOV + a bare-QOV element
	// (o.TAGS AS X).
	//
	// The box QOV's correlation comes from the production AUTHORITY,
	// unnestOuterCorrelation — the one function translateUnnestJoin, the chained
	// path and the admission gate all mint through — rather than hand-spelled or
	// re-derived here. It used to be hand-minted as lowercase "c", which
	// sourceAlias cannot produce (it upper-folds at every arm), and the fixture's
	// own comment claimed that was the sourceBinding while sourceBinding of this
	// leaf is "C". That single invented spelling was cited as proof that this
	// builder's rightmost-leaf test could not be an identity comparison: the box
	// identity and the leaf identity looked like different things, when the
	// sourceBinding convention is exactly that they are the same thing. Calling the
	// authority removes the invention and cannot drift from the producers.
	innerCorr := values.UniqueCorrelationIdentifier()
	u := rawNullSuppliedOrderTagsUnnest(t, tr, "X", "")
	boxCorr := unnestOuterCorrelation(box)
	seedVal := tr.unnestOrdinalSeed(tctx, box, boxCorr, innerCorr, u, values.NotNullString)
	seed, ok := seedVal.(*values.RecordConstructorValue)
	if !ok {
		t.Fatalf("box mixed seed = %T, want an RC (translateErr=%v)", seedVal, tr.translateErr)
	}
	windows, _ := values.OrdinalSeedLegWindows(seed)
	if windows == nil {
		t.Fatal("OrdinalSeedLegWindows declined the box mixed seed")
	}
	// For every box leaf + column: the leg-window walk's slot == the
	// seed-window builder's slot.
	for _, leg := range boxType.Legs {
		w, present := windows[leg.Alias]
		if !present {
			t.Fatalf("box leaf %s absent from the seed windows %v", leg.Name, windows)
		}
		for _, f := range w.Typ.Fields {
			legWalkSlot, ok1 := ordinalSlotInLegWindow(boxType, leg.Alias, f.Name, true)
			ci, okc := w.Typ.FieldIndexUnique(f.Name)
			seedWinSlot := w.Offset + ci
			if !ok1 || !okc || legWalkSlot != seedWinSlot {
				t.Fatalf("3-way DRIFT: leaf %s col %s — leg-window walk slot %d (ok=%v) vs seed-window slot %d", leg.Name, f.Name, legWalkSlot, ok1, seedWinSlot)
			}
		}
	}
}

// TestOuterConjunctNarrowing pins the outer-conjunct regression narrowing at
// the TRANSLATOR level — the end-to-end rows are OVER-DETERMINED (both the
// ordinal and the name-model path yield the same rows), so only a white-box
// AnchoredJoin / detection assertion discriminates whether the ordinal path
// fired. Two independently-breakable halves:
//   - DETECTION (nonExistsConjunctRefsOuterLeg): a box-leg or flow-leg conjunct
//     TRIPS; an element-only conjunct does NOT (else a multi-alias box with an
//     element-only WHERE would SILENTLY fall to name-model, losing the ordinal
//     optimization with the answer unchanged — the masked over-decline).
//   - CONSUMPTION (the unnestBoxLegConjunct flag in
//     unnestExistsSeedSafe): flag SET → the FULL box seeds name-model
//     (AnchoredJoin); flag CLEAR → ordinal (the anti-over-decline positive pin).
func TestOuterConjunctNarrowing(t *testing.T) {
	t.Parallel()

	// DETECTION sentinel. FOA/FOB are the box legs; X is the unnest element.
	boxAliases := map[string]struct{}{"FOA": {}, "FOB": {}}
	for _, tc := range []struct {
		name string
		pred predicates.QueryPredicate
		want bool
	}{
		{"box-leg", corrEq(t, "FOA", "K", "FOC", "CK"), true},
		{"flow-leg", corrEq(t, "FOB", "K", "FOC", "CK"), true},
		{"element-only", corrEq(t, "X", "EL", "X", "EL2"), false},
		{"and-elements", predicates.NewAnd(corrEq(t, "X", "EL", "X", "EL2"), corrEq(t, "X", "A", "X", "B")), false},
		{"and-mixed", predicates.NewAnd(corrEq(t, "X", "EL", "X", "EL2"), corrEq(t, "FOA", "K", "FOC", "CK")), true},
		{"nil", nil, false},
	} {
		if got := nonExistsConjunctRefsOuterLeg(tc.pred, boxAliases); got != tc.want {
			t.Errorf("nonExistsConjunctRefsOuterLeg(%s) = %v, want %v", tc.name, got, tc.want)
		}
	}

	// CONSUMPTION: the flag flips the FULL box from ordinal to a LOUD decline
	// (there is no name-model fallback left), in BOTH the EXISTS and
	// non-EXISTS paths (the flag is checked in unnestExistsSeedSafe BEFORE
	// the under-existential gate). FROM (Order o FULL OUTER Customer c),
	// o.TAGS AS X.
	translate := func(underExists, flag bool) expressions.RelationalExpression {
		tr := newGateTranslator(t)
		tctx := translateCtx{unnestUnderExistential: underExists}
		if flag {
			tctx.unnestBoxLegConjunct = boxConjUnbakeable
		} else {
			tctx.unnestBoxLegConjunct = boxConjNone
		}
		outer := logical.NewJoin(scan("Order", "o"), scan("Customer", "c"), logical.JoinFull, "")
		j := logical.NewJoin(outer, rawNullSuppliedOrderTagsUnnest(t, tr, "X", ""), logical.JoinInner, "")
		return tr.translateUnnestJoin(tctx, j, j.Right.(*logical.LogicalUnnest)).expr //nolint:errcheck // fixture
	}
	for _, underExists := range []bool{true, false} {
		// flag CLEAR (element-only conjunct, or none): the box ORDINALIZES — the
		// anti-over-decline pin the {7,8} e2e structurally cannot provide.
		expr := translate(underExists, false)
		if expr == nil {
			t.Errorf("underExists=%v flag clear: FULL box declined — the narrowing over-declined (element-only / no conjunct must still ordinalize)", underExists)
		} else if sel, ok := expr.(*expressions.SelectExpression); !ok {
			t.Errorf("underExists=%v flag clear: unnest expr = %T, want a SelectExpression", underExists, expr)
		} else if _, ok := sel.GetResultValue().(*values.RecordConstructorValue); !ok {
			t.Errorf("underExists=%v flag clear: unnest seed = %T, want the ordinal RC", underExists, sel.GetResultValue())
		}
		// flag SET (a box-leg conjunct): the box DECLINES LOUDLY. This must
		// hold for the NON-EXISTS path too (underExists=false) — the sibling
		// regression (a plain WHERE on a box leg over an ordinal box).
		if expr := translate(underExists, true); expr != nil {
			t.Errorf("underExists=%v flag set: FULL box translated (%T) — the narrowing did not fire (a box-leg conjunct must decline loudly)", underExists, expr)
		}
	}
}

// TestOrdinalSlotInLegWindowCensusRecordsTheEvaluatedPair pins that this site's
// census instrument reports the pair its COMPARISON evaluates, not the leg's text
// against the correlation's.
//
// This is the acceptance-instrument defect, pinned at the one site where it had
// consequences. The comparison here is values.SameLeg(lw.Alias, leg) — exact on
// identifiers. The instrument recorded (lw.Name, leg.Name()) — exact on text. For
// a MINTED leg those two disagree: the identity is the lowercase "q$N" the
// quantifier owns, the Name is the UPPER fold the text channel carries, and a read
// qualified by the upper spelling therefore records an exact MATCH while the
// comparison DECLINES. The census reported the site clean over the whole corpus
// while describing a different program.
//
// The forged leg below uses a spelling no other test drives, so the assertion is
// safe under t.Parallel: these counters are package-scoped and monotonic, so a
// sibling can only ADD traffic, never remove this witness. Asserting on the
// WITNESS rather than on a count is what makes that true.
func TestOrdinalSlotInLegWindowCensusRecordsTheEvaluatedPair(t *testing.T) {
	t.Parallel()
	if !querycensus.LegIdentityCensusEnabled() {
		t.Fatal("this package's TestMain enables the leg-identity census for the whole " +
			"corpus; without it this test measures nothing")
	}
	// A MINTED leg: identity "zz$9" (the machine namespace is lowercase), Name the
	// UPPER fold the text channel stores. Exactly the shape finalizeSeedWindows
	// emits, where Name comes from the upper-folded window map KEY and Alias from
	// the window's own correlation.
	rt := &values.RecordType{
		Fields: []values.Field{{Name: "ID", FieldType: values.NotNullLong, Ordinal: 0}},
		Legs: []values.RecordTypeLeg{
			values.NewRecordTypeLeg(values.LegKindFlatRun, values.NamedCorrelationIdentifier("zz$9"), "ZZ$9", 0, 1),
		},
	}
	// The forgery read: qualified by the leg's NAME, which is not its identity.
	if _, ok := ordinalSlotInLegWindow(rt, values.NamedCorrelationIdentifier("ZZ$9"), "ID", true); ok {
		t.Error("a read qualified by a minted leg's upper-folded NAME must DECLINE — " +
			"the identity is the lowercase mint, and matching Name is a text claim " +
			"dressed as an identity check")
	}
	c := querycensus.LegIdentityCensusOf(values.LegSiteOrdinalSlotInLegWindow)
	if c.Channel != querycensus.LegChannelIdentity {
		t.Errorf("census channel = %v, want identity — this site decides with SameLeg, "+
			"so its recorded pair must be the two identifiers", c.Channel)
	}
	if !containsWitness(c.FoldOnlySamples, "zz$9 vs ZZ$9") {
		t.Errorf("fold-only witnesses = %v, want one naming \"zz$9 vs ZZ$9\".\n"+
			"  The instrument is recording the leg's TEXT against the correlation, so it\n"+
			"  scored this pair EXACT while the comparison declined it. A census that\n"+
			"  cannot see the decision it measures cannot license the conversion.",
			c.FoldOnlySamples)
	}
	// And the verdict channel must see it as a CHANGE: the retired predicate here
	// was `lw.Name == strings.ToUpper(leg.Name())`, which matches this pair.
	if !containsWitness(c.RetiredVerdictSamples, "zz$9 vs ZZ$9 (retired=match)") {
		t.Errorf("retired-verdict witnesses = %v, want one naming "+
			"\"zz$9 vs ZZ$9 (retired=match)\" — the retired text predicate MATCHED this "+
			"pair, so the conversion changed this read's answer and the census must say so",
			c.RetiredVerdictSamples)
	}
}

// containsWitness reports whether a census witness set names w.
func containsWitness(set []string, w string) bool {
	for _, s := range set {
		if s == w {
			return true
		}
	}
	return false
}

// TestBoxCorrelationIsItsRightmostLeafIdentity pins the PREMISE the seed-window
// builder's rightmost-leaf test rests on: a clustered box leg's own correlation
// and its rightmost buried leaf's leg identity are the SAME identifier.
//
// values.finalizeSeedWindows asks "is this buried leg the box run's rightmost
// leaf?" and answers it with values.SameLeg on those two identifiers. That is
// exact, so the answer is right only while the two producers agree — and the two
// producers are independent: the box correlation is minted by
// unnestOuterCorrelation at the unnest translation sites, the leaf identity is
// minted from legBinding at buriedLegBounds. Nothing in either function mentions
// the other.
//
// The premise covers ONE of the two producers that mint a box correlation. The
// PRISTINE gated-join seed mints legBinding(box) = sourceBinding + "$BOX"
// instead, and there the predicate DECLINES for every buried leaf including the
// rightmost — deliberately, since legBinding exists precisely to make the box
// level and the leaf level different identifiers. That arm is
// TestBoxBoxBindingDeclinesAndStillFilesTheLeaf below; a premise test that pinned
// only the matching producer would read as if the predicate always matched.
//
// This is the test that would have prevented the wrong conclusion. The agreement
// was doubted on the strength of a fixture that hand-spelled the box correlation
// lowercase, and the resulting cross-agreement red was written up as proof that
// the two identities are "legitimately different" and the comparison could
// therefore never be an identity comparison. They are not different: sourceAlias
// upper-folds at every arm and recurses to a join's RIGHT operand, so the box's
// correlation is the rightmost leaf's alias, upper. Nothing pinned that, so
// nothing contradicted the write-up.
//
// What re-arms if this reds: a producer minting a box correlation that is not its
// rightmost leaf's identity turns finalizeSeedWindows' exact comparison into a
// DECLINE for the leaf that IS the box's, which drops the rightmost-leaf
// sub-window and resolves an alias-qualified box column against the whole concat
// — a dup-named column then reads an earlier buried leg's slot.
func TestBoxCorrelationIsItsRightmostLeafIdentity(t *testing.T) {
	t.Parallel()
	tr := newGateTranslator(t)
	// A two-leaf FULL box and a three-leaf nesting, so the RIGHTMOST-leaf rule is
	// exercised rather than a one-leg coincidence.
	for _, tc := range []struct {
		name string
		box  *logical.LogicalJoin
	}{
		{"two leaves", logical.NewJoin(scan("Order", "o"), scan("Customer", "c"), logical.JoinFull, "")},
		{"nested right", logical.NewJoin(
			scan("Order", "o"),
			logical.NewJoin(scan("Customer", "c"), scan("TypedRecord", "g"), logical.JoinFull, ""),
			logical.JoinFull, "")},
	} {
		// The production AUTHORITY, not a fourth re-derivation: translateUnnestJoin,
		// the chained path and the admission gate all mint through this one function.
		boxCorr := unnestOuterCorrelation(tc.box)
		boxType := tr.ordinalLegType(translateCtx{}, tc.box)
		if boxType == nil || len(boxType.Legs) < 2 {
			t.Fatalf("%s: box ordinalLegType has no per-leg boundaries: %+v", tc.name, boxType)
		}
		// The rightmost leaf is the LAST leg window, and it is the one whose identity
		// must equal the box's.
		rightmost := boxType.Legs[len(boxType.Legs)-1]
		if !values.SameLeg(rightmost.Alias, boxCorr) {
			t.Errorf("%s: rightmost leaf identity %q != box correlation %q.\n"+
				"  finalizeSeedWindows decides the rightmost-leaf case with values.SameLeg on\n"+
				"  exactly this pair, so a disagreement drops the leaf sub-window and an\n"+
				"  alias-qualified box column resolves against the whole concat.",
				tc.name, rightmost.Alias.Name(), boxCorr.Name())
		}
		// And the fold direction that made the invented lowercase spelling look
		// plausible: sourceAlias is the single chokepoint, and it upper-folds. A
		// producer that stopped folding here would make the box correlation and the
		// leaf identity differ by CASE — the forgery shape, not a benign variant.
		if got := sourceAlias(tc.box); got != strings.ToUpper(got) {
			t.Errorf("%s: sourceAlias returned %q, which is not upper-folded — the box\n"+
				"  correlation and the buried leaf identity are minted through separate\n"+
				"  paths and agree only because this one chokepoint folds.", tc.name, got)
		}
		// Every OTHER leaf must NOT be the box: the comparison has to discriminate,
		// or the rightmost-leaf branch would fire for all of them and each buried
		// window would overwrite the box run's.
		for _, leg := range boxType.Legs[:len(boxType.Legs)-1] {
			if values.SameLeg(leg.Alias, boxCorr) {
				t.Errorf("%s: non-rightmost leaf %q compares EQUAL to the box correlation %q "+
					"— the rightmost-leaf test must discriminate", tc.name, leg.Alias.Name(), boxCorr.Name())
			}
		}
	}
}

// TestBoxBoxBindingDeclinesAndStillFilesTheLeaf is the OTHER producer's arm of
// the premise above.
//
// The PRISTINE gated-join seed does not mint a box leg's correlation as its
// rightmost leaf's alias. It mints legBinding(box) = sourceBinding(box) + "$BOX",
// and legBinding's own doc states the suffix exists so that the box level and the
// leaf level are DIFFERENT identifiers — one plan carries both, and a shared name
// collides in the widen invariant. So for this producer values.finalizeSeedWindows'
// rightmost-leaf comparison DECLINES, on every buried leaf including the rightmost.
//
// Two things must hold, and the second is why the decline is harmless:
//
//   - BOTH predicates decline — the identity comparison values.SameLeg and the
//     TEXT comparison it replaced (`leg.Name == alias`, the map key). So the
//     conversion is behaviour-preserving for this producer too; if only the
//     identity one declined, the conversion would have changed a row binding here.
//   - the leaf sub-window is FILED ANYWAY. The decline routes through the `taken`
//     test on the buried leg's own Name, and the box run is keyed by the minted
//     binding, so the two keys never collide: the leaf window is ADDED beside the
//     box run instead of REPLACING it. A read qualified by the buried leaf still
//     resolves against the leaf's slots, not across the concat.
//
// What re-arms if this reds: a legBinding that stops distinguishing the two
// levels would make the REPLACE branch fire here, dropping the box run's own
// window from the map that downstream dotted reads look the box up in.
func TestBoxBoxBindingDeclinesAndStillFilesTheLeaf(t *testing.T) {
	t.Parallel()
	tr := newGateTranslator(t)
	// A clustered box leg (Order ⋈ Customer) beside a plain leg — the pristine
	// gated-join seed needs >= 2 top-level windows, exactly as the layout builder
	// requires.
	box := logical.NewJoin(scan("Order", "o"), scan("Customer", "c"), logical.JoinFull, "")
	plain := scan("TypedRecord", "g")
	legs := []clusterLeg{clusterLegOf(box, false), clusterLegOf(plain, false)}

	// The mint under test: the box leg's BINDING, which is what the seed's QOV
	// correlation is built from at ordinalJoinSeedFields.
	boxKey := legs[0].binding
	if boxKey != "C$BOX" {
		t.Fatalf("box leg binding = %q, want C$BOX — legBinding is the producer this "+
			"arm exists to cover, and a change to it changes which predicate arm fires "+
			"in finalizeSeedWindows", boxKey)
	}
	boxCorr := values.NamedCorrelationIdentifier(boxKey)

	boxType := tr.ordinalLegType(translateCtx{}, box)
	if boxType == nil || len(boxType.Legs) < 2 {
		t.Fatalf("box ordinalLegType has no per-leg boundaries: %+v", boxType)
	}
	rightmost := boxType.Legs[len(boxType.Legs)-1]

	// Predicate 1, the IDENTITY comparison finalizeSeedWindows makes today.
	if values.SameLeg(rightmost.Alias, boxCorr) {
		t.Errorf("rightmost leaf identity %q compared EQUAL to the $BOX box correlation %q.\n"+
			"  legBinding's suffix exists so the box level and the leaf level are\n"+
			"  DIFFERENT identifiers; an equal pair here fires the REPLACE branch and\n"+
			"  drops the box run's own window.", rightmost.Alias.Name(), boxCorr.Name())
	}
	// Predicate 2, the TEXT comparison it replaced: leg.Name against the window's
	// upper-folded map key. Both must decline, or the conversion changed a binding.
	if rightmost.Name == strings.ToUpper(boxKey) {
		t.Errorf("retired text predicate MATCHED (%q vs %q) where the identity comparison\n"+
			"  declines — the conversion would then have changed this read's answer for the\n"+
			"  pristine producer, and that flip is unpinned.", rightmost.Name, strings.ToUpper(boxKey))
	}

	// And now the consequence: build the pristine seed this producer actually emits
	// and check the leaf window survives the decline.
	fields, _, _ := tr.ordinalJoinSeedFields(translateCtx{}, legs)
	if fields == nil {
		t.Fatalf("ordinalJoinSeedFields declined the box+plain cluster (translateErr=%v) "+
			"— without a seed this arm measures nothing", tr.translateErr)
	}
	rc := values.NewRawRecordConstructorValue(fields...)
	windows, _ := values.OrdinalSeedLegWindows(rc)
	if windows == nil {
		t.Fatalf("OrdinalSeedLegWindows declined the pristine box+plain seed")
	}
	boxRun, hasBoxRun := windows[boxCorr]
	if !hasBoxRun {
		t.Fatalf("the box RUN window %q is absent from %v — the decline must ADD the "+
			"leaf window, never replace the run", boxKey, windowKeys(windows))
	}
	leafWin, hasLeaf := windows[rightmost.Alias]
	if !hasLeaf {
		t.Fatalf("the rightmost leaf's sub-window %q is absent from %v.\n"+
			"  The decline is only harmless because the leaf is filed under its OWN name\n"+
			"  while the run is filed under the minted binding, so the `taken` test misses\n"+
			"  and the sub-window is added.", rightmost.Name, windowKeys(windows))
	}
	// It must be the LEAF's window, not an alias for the run's: narrower, and
	// offset by the leaf's start within the concat.
	if len(leafWin.Typ.Fields) >= len(boxRun.Typ.Fields) {
		t.Errorf("leaf window %q spans %d fields and the box run spans %d — the leaf's "+
			"sub-window must be a strict slice of the run, or an alias-qualified read\n"+
			"  FieldIndexes across the concat", rightmost.Name,
			len(leafWin.Typ.Fields), len(boxRun.Typ.Fields))
	}
	if want := boxRun.Offset + rightmost.Start; leafWin.Offset != want {
		t.Errorf("leaf window %q offset = %d, want %d (box run offset %d + leaf start %d)",
			rightmost.Name, leafWin.Offset, want, boxRun.Offset, rightmost.Start)
	}
	// The leaf window's IDENTITY is the leaf's own, carried — not the box's.
	if !values.SameLeg(leafWin.Alias, rightmost.Alias) {
		t.Errorf("leaf window identity %q != the buried leg's own %q — the sub-window "+
			"carries the buried leg's identity, it does not mint one from the key",
			leafWin.Alias.Name(), rightmost.Alias.Name())
	}
}

// windowKeys lists a window map's keys for failure messages.
func windowKeys(windows map[values.CorrelationIdentifier]values.OrdinalSeedLegWindow) []string {
	out := make([]string, 0, len(windows))
	for k := range windows {
		out = append(out, k.Name())
	}
	sort.Strings(out)
	return out
}
