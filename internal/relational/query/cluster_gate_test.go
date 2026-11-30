package query

// Pins for the translation-time cluster-arity scoping gate: the decision of
// whether a join's leg gets an ORDINAL (positional) result value or the
// name-model anchored one. Two layers:
//
//   - clusterArity walk pins: the post-flattening arity computation per
//     logical shape, including the flattening-evasion shape and the poison
//     classes;
//   - gate-decision pins driven through REAL translation
//     (TranslateToCascadesWithError over catalog metadata), proving the
//     enclosure flag classifies nested joins by their post-flattening
//     position — the walk alone cannot see upward.
//
// These pins are pure planner-side and need no FDB.

import (
	"slices"
	"strings"
	"testing"

	"fdb.dev/internal/pb/demopb"
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/pkg/recordlayer"
)

func newGateTranslator(t *testing.T) *cascadesTranslator {
	t.Helper()
	builder := recordlayer.NewRecordMetaDataBuilder().SetRecords(demopb.File_record_layer_demo_proto)
	builder.GetRecordType("Order").SetPrimaryKey(recordlayer.Field("order_id"))
	builder.GetRecordType("Customer").SetPrimaryKey(recordlayer.Field("customer_id"))
	builder.GetRecordType("TypedRecord").SetPrimaryKey(recordlayer.Field("id"))
	md, err := builder.Build()
	if err != nil {
		t.Fatalf("build metadata: %v", err)
	}
	return &cascadesTranslator{
		md:              md,
		cteScope:        logical.CTERegistry{},
		cteExprScope:    make(map[*logical.CTEProducer]expressions.RelationalExpression),
		cteColumnsScope: make(map[*logical.CTEProducer][]values.Field),
	}
}

func scan(table, alias string) *logical.LogicalScan { return logical.NewScan(table, alias) }

func inner(l, r logical.LogicalOperator) *logical.LogicalJoin {
	return logical.NewJoin(l, r, logical.JoinInner, "")
}

func TestStarBodyBoundaryInputOrdinalsSkipShadowedBottomColumn(t *testing.T) {
	t.Parallel()
	tr := newChainedSpineTranslator(t)
	u, _ := rawBoundProtoUnnest(t, tr.md, "T4", "T4", []string{"T4", "SARR"}, "SUB", "", "SARR")
	body := inner(scan("T4", "T4"), u)
	columns, ok := tr.derivedBodyStarOrdinalLeg(translateCtx{}, body)
	if !ok {
		t.Fatal("colliding star body was not admitted")
	}
	if got, want := len(columns), 3; got != want {
		t.Fatalf("boundary width = %d, want %d", got, want)
	}
	if got := []string{columns[0].Name, columns[1].Name, columns[2].Name}; !slices.Equal(got, []string{"ID", "SARR", "SUB"}) {
		t.Fatalf("boundary columns = %v, want [ID SARR SUB]", got)
	}
	ordinals, mapped := tr.starBodyBoundaryInputOrdinals(translateCtx{}, body, columns)
	if !mapped {
		t.Fatal("shadow-deduplicated boundary did not map to the raw ordinal row")
	}
	if !slices.Equal(ordinals, []int{0, 1, 3}) {
		t.Fatalf("input ordinals = %v, want [0 1 3]; slot 2 is the shadowed bottom SUB", ordinals)
	}
}

func TestClusterArity_Shapes(t *testing.T) {
	t.Parallel()
	tr := newGateTranslator(t)

	cases := []struct {
		name string
		op   logical.LogicalOperator
		want int
	}{
		{"scan", scan("Order", "o"), 1},
		{"two_way", inner(scan("Order", "o"), scan("Customer", "c")), 2},
		{"three_way_left_deep", inner(inner(scan("Order", "o"), scan("Customer", "c")), scan("TypedRecord", "t")), 3},
		{"three_way_right_deep", inner(scan("Order", "o"), inner(scan("Customer", "c"), scan("TypedRecord", "t"))), 3},
		// LEFT OUTER: the dissolved select merges as preserved + the
		// null-on-empty quantifier — arity = preserved + 1. FULL OUTER stays
		// the genuinely opaque box (never rewritten/merged).
		{"left_outer_preserved_plus_one", logical.NewJoin(scan("Order", "o"), scan("Customer", "c"), logical.JoinLeft, ""), 2},
		{"left_outer_box_in_cluster", inner(logical.NewJoin(scan("Order", "o"), scan("Customer", "c"), logical.JoinLeft, ""), scan("TypedRecord", "t")), 3},
		{"full_outer_opaque", logical.NewJoin(scan("Order", "o"), scan("Customer", "c"), logical.JoinFull, ""), 1},
		{"full_outer_box_plus_scan", inner(logical.NewJoin(scan("Order", "o"), scan("Customer", "c"), logical.JoinFull, ""), scan("TypedRecord", "t")), 2},
		{"filter_transparent", inner(logical.NewFilter(scan("Order", "o"), "x > 1"), scan("Customer", "c")), 2},
		{"project_transparent", inner(logical.NewProject(scan("Order", "o"), []string{"order_id"}, []string{""}), scan("Customer", "c")), 2},
		{"aggregate_opaque", inner(logical.NewAggregate(inner(scan("Order", "o"), scan("Customer", "c")), []logical.GroupKey{{Display: "x", Bare: "x"}}, nil, nil, false), scan("TypedRecord", "t")), 2},
		{"distinct_opaque", logical.NewDistinct(scan("Order", "o")), 1},
		{"sort_opaque", inner(logical.NewSort(inner(scan("Order", "o"), scan("Customer", "c")), nil), scan("TypedRecord", "t")), 2},
		{"union_opaque", logical.NewUnion([]logical.LogicalOperator{scan("Order", "o"), scan("Customer", "c")}, false), 1},
		{"filter_with_exists_rider_transparent", logical.LogicalOperator(&logical.LogicalFilter{
			Input:            scan("Order", "o"),
			ExistsSubqueries: []logical.ExistsSubquery{{Alias: values.NamedCorrelationIdentifier("e")}},
		}), 1}, // the existential rides the merge; no ForEach added
		{"project_with_scalar_rider_transparent", logical.LogicalOperator(&logical.LogicalProject{
			Input:            scan("Order", "o"),
			Projections:      []string{"order_id"},
			ScalarSubqueries: []logical.ScalarSubquery{{Alias: values.NamedCorrelationIdentifier("s")}},
		}), 1}, // uncorrelated scalar = root-context binding, transparent
	}
	for _, tc := range cases {
		if got := tr.clusterArity(translateCtx{}, tc.op); got != tc.want {
			t.Errorf("clusterArity(%s) = %d, want %d", tc.name, got, tc.want)
		}
	}
}

// TestClusterArity_FlatteningEvasion pins the flattening-evasion shape: `FROM
// (a JOIN b) t1, (c JOIN d) t2` is 2-way at translation but 4-way
// post-flattening (SelectMergeRule merges the derived bodies up). The walk
// must see THROUGH the cteScope-registered bodies.
func TestClusterArity_FlatteningEvasion(t *testing.T) {
	t.Parallel()
	tr := newGateTranslator(t)

	// Derived tables register their body in cteScope (translateCTE); model the
	// scope directly the way translation has it when the outer join is walked.
	tr.cteScope = tr.cteScope.With(testCTEProducer("T1", inner(scan("Order", "o"), scan("Customer", "c"))))
	tr.cteScope = tr.cteScope.With(testCTEProducer("T2", inner(scan("TypedRecord", "t"), scan("Order", "o2"))))

	evasion := inner(scan("t1", "t1"), scan("t2", "t2"))
	if got := tr.clusterArity(translateCtx{}, evasion); got != 4 {
		t.Fatalf("flattening-evasion cluster arity = %d, want 4 (2-way at translation, 4-way post-flattening)", got)
	}
	// The shape GATES: arity >= 2 is the whole rule now. A 2-way seed
	// mis-typed by post-translation flattening is legal composition today —
	// the derived bodies seed their own ordinal RCs and SelectMergeRule
	// composes them via translateValueCorrelations + the fuse arm.
	d := tr.ordinalWedgeGateDecide(translateCtx{}, evasion)
	if !d.Gated || d.Arity != 4 {
		t.Fatalf("flattening shape must gate at arity 4: %+v", d)
	}

	// Control: ONE derived join consumed alone stays a maximal 2-way cluster.
	solo := scan("t1", "t1")
	if got := tr.clusterArity(translateCtx{}, solo); got != 2 {
		t.Fatalf("solo derived-join scan arity = %d, want 2", got)
	}

	// The scope must be restored after the walk (remove-while-deriving).
	if tr.cteScope.Lookup("T1") == nil {
		t.Fatal("clusterArity leaked the cteScope removal")
	}
}

// TestWedgeGate_Translation drives gate decisions through REAL translation,
// pinning the enclosure classification the arity walk cannot see from a join
// looking upward:
//   - a maximal 2-way inner join gates ordinal;
//   - the SAME 2-way join nested under a 3-way inner cluster does NOT (it
//     must remain name-model);
//   - a 2-way inner join under an OUTER-join leg roots a fresh cluster and
//     gates; the outer box itself gates too (a binary opaque box);
//   - a 2-way join inside an aggregate (derived GROUP BY) roots a fresh
//     cluster and gates;
//   - a maximal 2-way join under a WHERE-EXISTS filter GATES (the flatten
//     gate arm — the 2+1 select seeds the baked ordinal RC), and a 2-way
//     join INSIDE the EXISTS subquery roots a fresh cluster and gates too.
func TestWedgeGate_Translation(t *testing.T) {
	t.Parallel()

	// run translates root with a fresh md-backed translator and returns the
	// gate decision recorded for j's seed.
	run := func(t *testing.T, root logical.LogicalOperator, j *logical.LogicalJoin) wedgeGateDecision {
		t.Helper()
		tr := newGateTranslator(t)
		tr.translateRef(translateCtx{}, root)
		d, ok := tr.wedgeGate[j]
		if !ok {
			t.Fatalf("no gate decision recorded for the join (translation never reached its seed)")
		}
		return d
	}

	t.Run("maximal_two_way_gates", func(t *testing.T) {
		t.Parallel()
		j := inner(scan("Order", "o"), scan("Customer", "c"))
		if d := run(t, j, j); !d.Gated || d.Arity != 2 {
			t.Fatalf("maximal 2-way: %+v, want gated arity 2", d)
		}
	})

	t.Run("three_way_gathers_flat", func(t *testing.T) {
		t.Parallel()
		// The 3-way root GATES (arity 3) and translates FLAT — the nested
		// inner join is GATHERED into the root's select, so it never seeds at
		// all (no recorded decision IS the invariant: a gathered join has no
		// translateJoin of its own).
		nested := inner(scan("Order", "o"), scan("Customer", "c"))
		root := inner(nested, scan("TypedRecord", "t"))
		tr := newGateTranslator(t)
		tr.translateRef(translateCtx{}, root)
		if d, ok := tr.wedgeGate[root]; !ok || !d.Gated || d.Arity != 3 {
			t.Fatalf("3-way root: %+v (ok=%v), want gated arity 3 (flat N-way seed)", d, ok)
		}
		if d, ok := tr.wedgeGate[nested]; ok {
			t.Fatalf("gathered nested join must not seed separately, got recorded decision %+v", d)
		}
	})

	t.Run("left_outer_gated_both_legs_fresh", func(t *testing.T) {
		t.Parallel()
		// (a) the LEFT box GATES at the root even with a clustered preserved
		// leg; (b) legs of a GATED parent translate FRESH, so the 2-way inner
		// in the PRESERVED leg gates independently as its own root; (c) the
		// NULL-SUPPLYING leg's inner keeps gating fresh (the null-on-empty
		// subselect is never merged).
		preserved := inner(scan("Customer", "c"), scan("TypedRecord", "t"))
		root := logical.NewJoin(preserved, scan("Order", "o"), logical.JoinLeft, "")
		tr := newGateTranslator(t)
		tr.translateRef(translateCtx{}, root)
		if d, ok := tr.wedgeGate[root]; !ok || !d.Gated {
			t.Fatalf("LEFT-outer box: %+v (ok=%v), want recorded and GATED", d, ok)
		}
		if d, ok := tr.wedgeGate[preserved]; !ok || !d.Gated {
			t.Fatalf("2-way in the PRESERVED leg: %+v (ok=%v), want GATED (fresh leg of a gated parent)", d, ok)
		}

		nullSide := inner(scan("Customer", "c2"), scan("TypedRecord", "t2"))
		root2 := logical.NewJoin(scan("Order", "o2"), nullSide, logical.JoinLeft, "")
		tr2 := newGateTranslator(t)
		tr2.translateRef(translateCtx{}, root2)
		if d, ok := tr2.wedgeGate[nullSide]; !ok || !d.Gated {
			t.Fatalf("2-way in the NULL-SUPPLYING leg: %+v (ok=%v), want gated (fresh cluster — the null-on-empty subselect is never merged)", d, ok)
		}
	})

	t.Run("full_outer_box_gates_scan_legs_only", func(t *testing.T) {
		t.Parallel()
		// FULL OUTER over SCAN legs is the genuinely opaque box: never
		// rewritten, never merged — it gates.
		root := logical.NewJoin(scan("Order", "o"), scan("Customer", "c"), logical.JoinFull, "")
		tr := newGateTranslator(t)
		tr.translateRef(translateCtx{}, root)
		if d, ok := tr.wedgeGate[root]; !ok || !d.Gated {
			t.Fatalf("FULL-outer box over scans: %+v (ok=%v), want gated (genuinely opaque)", d, ok)
		}
	})

	t.Run("full_box_over_gated_join_leg_gates", func(t *testing.T) {
		t.Parallel()
		// `(a JOIN b) FULL JOIN c` -- the FULL box's join leg GATES ITSELF, so
		// the leg is eligible (its output is a typed flat ordinal concat;
		// multi-accessor FieldPaths resolve upper references through it) and
		// the FULL box gates too. Both decisions recorded.
		nested := inner(scan("Customer", "c"), scan("TypedRecord", "t"))
		root := logical.NewJoin(scan("Order", "o"), nested, logical.JoinFull, "")
		tr := newGateTranslator(t)
		tr.translateRef(translateCtx{}, root)
		if d, ok := tr.wedgeGate[root]; !ok || !d.Gated {
			t.Fatalf("FULL box with a GATED join leg: %+v (ok=%v), want gated", d, ok)
		}
		if d, ok := tr.wedgeGate[nested]; !ok || !d.Gated {
			t.Fatalf("2-way under a FULL leg roots a fresh cluster: %+v (ok=%v), want gated", d, ok)
		}
	})

	t.Run("enclosed_outer_box_stays_name_model", func(t *testing.T) {
		t.Parallel()
		// An outer box that is a LEG
		// of an enclosing name-model join must NOT gate — the parent's merge
		// binds leg rows by name, so a positional box row under it reads the
		// wrong source (`d LEFT JOIN e ON … JOIN c ON …` returned d.id as
		// e.id, the FDB runtime pins). The INNER arm has carried this
		// enclosure guard from the start; the outer arms shipped without it.
		// A LEFT/RIGHT box leg is ordinal-ELIGIBLE, so a plain
		// inner parent GATES and the box translates FRESH — the enclosure
		// guard survives VERBATIM but needs a GENUINELY
		// name-model parent to fire: a white-box scan alias spelling the
		// box's MINTED binding (E$BOX) collides in the gate's dup arm —
		// poison — so the box under that parent stays enclosed and
		// name-model. (Unreachable from SQL: $ is mint-namespace only.)
		for _, kind := range []logical.JoinKind{logical.JoinLeft, logical.JoinRight} {
			box := logical.NewJoin(scan("Order", "d"), scan("Customer", "e"), kind, "")
			root := inner(box, scan("TypedRecord", "E$BOX"))
			tr := newGateTranslator(t)
			tr.translateRef(translateCtx{}, root)
			d, ok := tr.wedgeGate[box]
			if !ok {
				t.Fatalf("kind %v: no gate decision recorded for the enclosed box", kind)
			}
			if d.Gated {
				t.Fatalf("kind %v: enclosed outer box gated (%+v), want name-model (enclosure guard)", kind, d)
			}
			if !strings.Contains(d.Reason, "enclosed") {
				t.Fatalf("kind %v: reason %q, want the enclosure-guard reason", kind, d.Reason)
			}
		}
	})

	t.Run("joined_preserved_gates", func(t *testing.T) {
		t.Parallel()
		// The joined-preserved family — `a JOIN b LEFT JOIN c` — GATES at the
		// box root. The flattened preserved cluster's buried sources are
		// nameable per-leg (binding-keyed windows + positional binders), so
		// the box takes the ordinal seed and its inner(a,b) preserved leg
		// translates as a gated cluster leg.
		ab := inner(scan("Order", "o"), scan("Customer", "c"))
		root := logical.NewJoin(ab, scan("TypedRecord", "t"), logical.JoinLeft, "")
		tr := newGateTranslator(t)
		tr.translateRef(translateCtx{}, root)
		if d, ok := tr.wedgeGate[root]; !ok || !d.Gated {
			t.Fatalf("joined-preserved LEFT box: %+v (ok=%v), want recorded and GATED", d, ok)
		}
	})

	t.Run("mixed_nesting_leg_ineligible", func(t *testing.T) {
		t.Parallel()
		// `(A JOIN B JOIN C) FULL JOIN D` -- the 3-way inner leg GATES ITSELF
		// (arity 3 >= 2), so it is eligible and the FULL box gates over it;
		// the leg type is the 3-leg flat concat.
		threeWay := inner(inner(scan("Order", "o"), scan("Customer", "c")), scan("TypedRecord", "t"))
		root := logical.NewJoin(threeWay, scan("Order", "o2"), logical.JoinFull, "")
		tr := newGateTranslator(t)
		tr.translateRef(translateCtx{}, root)
		if d, ok := tr.wedgeGate[root]; !ok || !d.Gated {
			t.Fatalf("FULL box over a GATED 3-way leg: %+v (ok=%v), want gated", d, ok)
		}

		// The DERIVED-TABLE-wrapped join leg: the derived body join gates
		// itself (LogicalCTE transparency reports ELIGIBLE for a gating body,
		// but still guards NAME-MODEL bodies).
		derivedJoin := logical.NewCTE("d",
			inner(scan("Customer", "c4"), scan("TypedRecord", "t4")),
			logical.NewScan("d", ""), false)
		root3 := logical.NewJoin(scan("Order", "o4"), derivedJoin, logical.JoinFull, "")
		tr3 := newGateTranslator(t)
		tr3.translateRef(translateCtx{}, root3)
		if d, ok := tr3.wedgeGate[root3]; !ok || !d.Gated {
			t.Fatalf("FULL box over a DERIVED-wrapped GATING join leg: %+v (ok=%v), want gated", d, ok)
		}
	})

	t.Run("aggregate_boundary_roots_fresh_cluster", func(t *testing.T) {
		t.Parallel()
		nested := inner(scan("Order", "o"), scan("Customer", "c"))
		agg := logical.NewAggregate(nested, []logical.GroupKey{{Display: "o.order_id", Bare: "order_id", Qualifier: "o", Qualified: true}}, []logical.AggregateCall{{Func: "COUNT", Operand: "*", Star: true}}, []string{"cnt"}, false)
		root := inner(agg, scan("TypedRecord", "t"))
		if d := run(t, root, nested); !d.Gated || d.Arity != 2 {
			t.Fatalf("2-way under aggregate under a join: %+v, want gated arity 2 (aggregate is an opaque boundary)", d)
		}
	})

	t.Run("exists_outer_leg_enclosed_subquery_fresh", func(t *testing.T) {
		t.Parallel()
		// Outer leg: derived 2-way join. Subquery: its own 2-way join.
		outerJoin := inner(scan("Order", "o"), scan("Customer", "c"))
		subJoin := inner(scan("TypedRecord", "t"), scan("Order", "o2"))
		f := &logical.LogicalFilter{
			Input:            outerJoin,
			ExistsSubqueries: []logical.ExistsSubquery{{Alias: values.NamedCorrelationIdentifier("e"), Plan: subJoin}},
		}
		tr := newGateTranslator(t)
		tr.translateRef(translateCtx{}, f)
		// The SUBQUERY join roots a fresh cluster and gates, unchanged.
		if d, ok := tr.wedgeGate[subJoin]; !ok || !d.Gated {
			t.Fatalf("2-way join inside an EXISTS subquery: %+v (ok=%v), want gated (fresh cluster)", d, ok)
		}
		// The flatten CONSULTS the gate: a maximal 2-way INNER join under
		// WHERE-EXISTS GATES — the flat 2+1 select seeds the baked ordinal RC
		// (flatten_gate_test.go's pins assert the seed itself; this pin holds
		// the recorded decision).
		if d, ok := tr.wedgeGate[outerJoin]; !ok || !d.Gated || d.Arity != 2 {
			t.Fatalf("flattened 2-way join under EXISTS must gate at arity 2: %+v (ok=%v)", d, ok)
		}
	})

	t.Run("derived_join_leg_under_exists_filter_enclosed", func(t *testing.T) {
		t.Parallel()
		// Non-join outer input carrying EXISTS: a derived table whose body is
		// a 2-way join. The generic buildExistentialSelect path encloses the
		// leg, so the body join must NOT gate.
		bodyJoin := inner(scan("Order", "o"), scan("Customer", "c"))
		sub := scan("TypedRecord", "t")
		cte := logical.NewCTE("d", bodyJoin, &logical.LogicalFilter{
			Input:            scan("d", "d"),
			ExistsSubqueries: []logical.ExistsSubquery{{Alias: values.NamedCorrelationIdentifier("e"), Plan: sub}},
		}, false)
		tr := newGateTranslator(t)
		tr.translateRef(translateCtx{}, cte)
		if d, ok := tr.wedgeGate[bodyJoin]; !ok || d.Gated {
			t.Fatalf("derived join leg of a WHERE-EXISTS select: %+v (ok=%v), want recorded and NOT gated (enclosed by the existential flatten)", d, ok)
		}
	})

	t.Run("having_exists_untranslatable", func(t *testing.T) {
		t.Parallel()
		// HAVING-EXISTS over a 2-way join input:
		// translateAggregate REJECTS HavingExistsSubqueries entirely (Java has
		// no support either), so no expression exists for the existential
		// quantifiers to land in — the drift assert is unreachable from this
		// shape by construction. The nested join is seeded (and gated: the
		// aggregate boundary roots a fresh cluster) before the rejection, but
		// the plan dies with it.
		nested := inner(scan("Order", "o"), scan("Customer", "c"))
		agg := logical.NewAggregate(nested, []logical.GroupKey{{Display: "o.order_id", Bare: "order_id", Qualifier: "o", Qualified: true}}, []logical.AggregateCall{{Func: "COUNT", Operand: "*", Star: true}}, []string{"cnt"}, false)
		agg.HavingPredicate = &predicates.ComparisonPredicate{
			Operand:    values.NewAggregateValue(values.AggCountStar, nil),
			Comparison: predicates.Comparison{Type: predicates.ComparisonGreaterThan, Operand: &values.ConstantValue{Value: int64(0)}},
		}
		agg.HavingExistsSubqueries = []logical.ExistsSubquery{
			{Alias: values.NamedCorrelationIdentifier("e"), Plan: scan("TypedRecord", "t")},
		}
		tr := newGateTranslator(t)
		if ref := tr.translateRef(translateCtx{}, agg); ref != nil {
			t.Fatal("HAVING-EXISTS must be untranslatable (Java parity) — a plan here would put existential quantifiers above the aggregate with no gate coverage")
		}
	})
}

// TestWalkArmParity closes a dimensional gap between two walks that ask the
// SAME classification two different questions: ordinalEligible and
// clusterArity. The LogicalCTE arm once existed in one but not the other —
// each walk had been verified against the rule it shadows, never against its
// sibling. This table asserts the pair's answers for EVERY logical operator
// type; adding an operator type or an arm to one walk without updating the
// table (and deliberately deciding the other walk's treatment) fails here
// instead of waiting for the next person to read it.
//
// The two walks legitimately DIVERGE on two classes (asserted as such):
//   - joins: ineligible as LEGS categorically (nesting always gates fresh),
//     while clusterArity still counts inner joins (arity 2) for the SEED
//     walk;
//   - unknown/DML/values leaves (the defaults): eligible as legs (their rows
//     are single-namespace) but arity-poison (an unclassifiable CLUSTER
//     fails toward the name model).
func TestWalkArmParity(t *testing.T) {
	t.Parallel()
	tr := newGateTranslator(t)
	tr.cteScope = tr.cteScope.With(testCTEProducer("BODYJOIN", inner(scan("Order", "ox"), scan("Customer", "cx"))))

	cases := []struct {
		name         string
		op           logical.LogicalOperator
		wantEligible bool
		wantArity    int
	}{
		{"scan", scan("Order", "o"), true, 1},
		{"cte_scoped_scan_join_body", scan("bodyjoin", "b"), true, 2}, // body join gates; composition is legal
		{"filter_plain", logical.NewFilter(scan("Order", "o"), "x > 1"), true, 1},
		{"filter_exists", &logical.LogicalFilter{Input: scan("Order", "o"), ExistsSubqueries: []logical.ExistsSubquery{{Alias: values.NamedCorrelationIdentifier("e")}}}, true, 1}, // an EXISTS rider stays transparent
		{"project_plain", logical.NewProject(scan("Order", "o"), []string{"order_id"}, []string{""}), true, 1},
		{"project_scalar_subq", &logical.LogicalProject{Input: scan("Order", "o"), Projections: []string{"order_id"}, ScalarSubqueries: []logical.ScalarSubquery{{Alias: values.NamedCorrelationIdentifier("s")}}}, true, 1}, // an uncorrelated-scalar rider stays transparent
		{"inner_join", inner(scan("Order", "o"), scan("Customer", "c")), true, 2},                                                                                                                                            // eligible iff the leg itself gates
		{"left_join", logical.NewJoin(scan("Order", "o"), scan("Customer", "c"), logical.JoinLeft, ""), true, 2},                                                                                                             // eligible as a leg; arity preserved+1
		{"full_join", logical.NewJoin(scan("Order", "o"), scan("Customer", "c"), logical.JoinFull, ""), true, 1},                                                                                                             // FULL gates unconditionally -> eligible; cluster: opaque box of 1
		{"cte_nonrecursive_derived_join", logical.NewCTE("d", inner(scan("Order", "o"), scan("Customer", "c")), logical.NewScan("d", ""), false), true, 2},                                                                   // derived body join gates
		{"cte_recursive", logical.NewCTE("r", logical.NewUnion([]logical.LogicalOperator{scan("Order", "o"), scan("Order", "o2")}, false), logical.NewScan("r", ""), true), false, arityPoison},
		{"aggregate", logical.NewAggregate(scan("Order", "o"), []logical.GroupKey{{Display: "x", Bare: "x"}}, nil, nil, false), true, 1},
		{"distinct", logical.NewDistinct(scan("Order", "o")), true, 1},
		{"sort", logical.NewSort(scan("Order", "o"), nil), true, 1},
		{"limit", logical.NewLimit(scan("Order", "o"), 5, 0), true, 1},
		{"union", logical.NewUnion([]logical.LogicalOperator{scan("Order", "o"), scan("Customer", "c")}, false), true, 1},
		{"singleton", logical.NewSingleton(), true, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tr.ordinalEligible(translateCtx{}, tc.op); got != tc.wantEligible {
				t.Errorf("ordinalEligible(%s) = %v, want %v", tc.name, got, tc.wantEligible)
			}
			if got := tr.clusterArity(translateCtx{}, tc.op); got != tc.wantArity {
				t.Errorf("clusterArity(%s) = %d, want %d", tc.name, got, tc.wantArity)
			}
		})
	}
}

// TestWhereMergeBakesLegRelative pins the WHERE-merge bake site
// against the nested-binary mismatch: for Filter(join(join(o,c),t)) the
// merged cross-leg conjunct `c.customer_id = t.id` must bake LEG-RELATIVE
// ordinals over each table's OWN type (gatedJoinLegTypes — the gathered-leg
// pairing the seed's quantifiers use). Pairing sourceAlias(join.Left) ("c",
// the buried rightmost table of the left subtree) with
// ordinalLegType(join.Left) (the whole {o,c} concat) baked CONCAT-relative
// ordinals onto the single-table quantifier C — out of range at runtime, or
// silently the WRONG column when FieldIndex first-matches an earlier leg's
// duplicate name.
func TestWhereMergeBakesLegRelative(t *testing.T) {
	t.Parallel()
	tr := newGateTranslator(t)
	customerType := tr.ordinalLegType(translateCtx{}, scan("Customer", "c"))
	orderType := tr.ordinalLegType(translateCtx{}, scan("Order", "o"))
	typedType := tr.ordinalLegType(translateCtx{}, scan("TypedRecord", "t"))
	if customerType == nil || orderType == nil || typedType == nil {
		t.Fatal("leg types must derive from metadata")
	}
	// A leg type names its slots from the DESCRIPTOR and FieldIndexUnique is
	// exact, so every column below is spelled the way the demo .proto declares
	// it. A folded spelling reports "missing" rather than resolving.
	customerOrdinal, found := customerType.FieldIndexUnique("customer_id")
	if !found {
		t.Fatal("customer_id missing from Customer's own type")
	}
	typedOrdinal, found := typedType.FieldIndexUnique("id")
	if !found {
		t.Fatal("id missing from TypedRecord's own type")
	}

	nested := inner(scan("Order", "o"), scan("Customer", "c"))
	root := inner(nested, scan("TypedRecord", "t"))
	pred := &predicates.ComparisonPredicate{
		Operand: exactTestField(t, exactTestQOV(t, "c", customerType), customerOrdinal),
		Comparison: predicates.Comparison{
			Type:    predicates.ComparisonEquals,
			Operand: exactTestField(t, exactTestQOV(t, "t", typedType), typedOrdinal),
		},
	}
	filter := logical.NewFilterWithPredicate(root, pred, "c.customer_id = t.id")

	ref := tr.translateRef(translateCtx{}, filter)
	if ref == nil {
		t.Fatal("Filter over the gated 3-way cluster must translate")
	}
	sel, ok := ref.Members()[0].(*expressions.SelectExpression)
	if !ok {
		t.Fatalf("expected the merged SelectExpression, got %T", ref.Members()[0])
	}

	// The expected leg types: each table's OWN type, the seed's pairing.
	wantOrd, found := customerType.FieldIndexUnique("customer_id")
	if !found {
		t.Fatal("customer_id missing from Customer's own type")
	}

	var bakedC values.FieldValue
	for _, p := range sel.GetPredicates() {
		predicates.ReplaceValues(p, func(v values.Value) values.Value {
			fv, isFV := values.AsFieldValue(v)
			if !isFV || fv.Path() == nil {
				return v
			}
			if qov, isQOV := values.AsQuantifiedObjectValue(fv.ChildValue()); isQOV && qov.Correlation().Name() == "C" {
				bakedC = fv
			}
			return v
		})
	}
	if bakedC == nil {
		t.Fatal("the merged WHERE conjunct's `c` reference must be BAKED (cross-leg conjunct over a gated join)")
	}
	path := bakedC.Path()
	acc, single := path.Accessor(0)
	if !single || path.Len() != 1 {
		t.Fatalf("want a single-accessor bake, got %v", path.Ordinals())
	}
	if acc.Ordinal() != wantOrd {
		t.Fatalf("baked ordinal = %d, want %d (CUSTOMER_ID leg-relative in Customer's OWN type; a concat-relative bake is off by Order's width %d)",
			acc.Ordinal(), wantOrd, len(orderType.Fields))
	}
	qovC, isQOV := values.AsQuantifiedObjectValue(bakedC.ChildValue())
	if !isQOV {
		t.Fatalf("baked field owner = %T, want exact QOV", bakedC.ChildValue())
	}
	rt, isRT := qovC.FlowedType().(*values.RecordType)
	if !isRT || len(rt.Fields) != len(customerType.Fields) {
		t.Fatalf("baked QOV(c) type width = %v, want Customer's own width %d (not the {o,c} concat %d)",
			qovC.FlowedType(), len(customerType.Fields), len(orderType.Fields)+len(customerType.Fields))
	}
}

// TestBoxLegBakeResolvesLeafLocal pins the bake window for a BOX leg: in
// `(o FULL JOIN c) JOIN t ON c.price = t.id` the FULL box enters the binary
// seed as ONE leg NAMED after its rightmost leaf ("c", sourceAlias) and TYPED
// as the {o,c} concat. The bare reference `c.price` addresses THAT LEAF's
// column — but Order also has a PRICE column earlier in the concat, so a
// whole-concat FieldIndex first-match would silently bake ORDER's price
// (wrong column, right range: undetectable at runtime). The bake must
// resolve within the rightmost leaf's own window and offset into the concat.
func TestBoxLegBakeResolvesLeafLocal(t *testing.T) {
	t.Parallel()
	tr := newGateTranslator(t)
	orderType := tr.ordinalLegType(translateCtx{}, scan("Order", "o"))
	customerType := tr.ordinalLegType(translateCtx{}, scan("Customer", "c"))
	typedType := tr.ordinalLegType(translateCtx{}, scan("TypedRecord", "t"))
	if orderType == nil || customerType == nil || typedType == nil {
		t.Fatal("leg types must derive from metadata")
	}
	// Descriptor spelling, exact lookup — see TestWhereMergeBakesLegRelative.
	priceOrdinal, found := customerType.FieldIndexUnique("price")
	if !found {
		t.Fatal("price missing from Customer's own type")
	}
	typedOrdinal, found := typedType.FieldIndexUnique("id")
	if !found {
		t.Fatal("id missing from TypedRecord's own type")
	}

	box := logical.NewJoin(scan("Order", "o"), scan("Customer", "c"), logical.JoinFull, "")
	pred := &predicates.ComparisonPredicate{
		Operand: exactTestField(t, exactTestQOV(t, "c", customerType), priceOrdinal),
		Comparison: predicates.Comparison{
			Type:    predicates.ComparisonEquals,
			Operand: exactTestField(t, exactTestQOV(t, "t", typedType), typedOrdinal),
		},
	}
	root := logical.NewJoinWithPredicate(box, scan("TypedRecord", "t"), logical.JoinInner, pred)

	ref := tr.translateRef(translateCtx{}, root)
	if ref == nil {
		t.Fatal("the gated join over a FULL box leg must translate")
	}
	sel, ok := ref.Members()[0].(*expressions.SelectExpression)
	if !ok {
		t.Fatalf("expected the seed SelectExpression, got %T", ref.Members()[0])
	}

	leafIdx, found := customerType.FieldIndexUnique("price")
	if !found {
		t.Fatal("price missing from Customer's own type")
	}
	firstMatch, found := orderType.FieldIndexUnique("price")
	if !found {
		t.Fatal("the collision premise needs price on Order too")
	}
	wantOrd := len(orderType.Fields) + leafIdx

	var bakedC values.FieldValue
	for _, p := range sel.GetPredicates() {
		predicates.ReplaceValues(p, func(v values.Value) values.Value {
			fv, isFV := values.AsFieldValue(v)
			if !isFV || fv.Path() == nil {
				return v
			}
			if qov, isQOV := values.AsQuantifiedObjectValue(fv.ChildValue()); isQOV && qov.Correlation().Name() == "C$BOX" { // the box quantifier is MINTED (leaf+$BOX)
				bakedC = fv
			}
			return v
		})
	}
	if bakedC == nil {
		t.Fatal("the ON conjunct's `c` reference must be BAKED (cross-leg over the gated join)")
	}
	path := bakedC.Path()
	acc, single := path.Accessor(0)
	if !single || path.Len() != 1 {
		t.Fatalf("want a single-accessor bake, got %v", path.Ordinals())
	}
	if acc.Ordinal() == firstMatch {
		t.Fatalf("baked ordinal %d is the whole-concat FIRST MATCH (Order's PRICE) — the silent wrong-column bake", acc.Ordinal())
	}
	if acc.Ordinal() != wantOrd {
		t.Fatalf("baked ordinal = %d, want %d (Customer's PRICE leaf-local at the box offset %d)", acc.Ordinal(), wantOrd, len(orderType.Fields))
	}
}

// TestGatedJoinLegTypes_BuriedConsistency pins the two predicate-bake
// legTypes maps in lockstep: the WHERE-pred map (gatedJoinLegTypes) must
// register the SAME buried bake windows for a clustered box leg as the
// seed's own map (ordinalJoinSeedFields via addBuriedBakeWindows). A WHERE
// cross-leg conjunct naming a buried source (`WHERE a.x = c.y` over
// `(A⋈B) LEFT C`) bakes through this map; without the buried entries
// predicateLegAliases counts it single-leg and the reference stays a
// grandchild-correlated lazy read.
func TestGatedJoinLegTypes_BuriedConsistency(t *testing.T) {
	t.Parallel()
	tr := newDisjointUnnestTranslator(t)
	// (SRC ⋈ AUX) LEFT AUX2 — the preserved leg is a cluster burying SRC.
	j := logical.NewJoin(inner(scan("SRC", "s"), scan("AUX", "x")),
		scan("AUX2", "y"), logical.JoinLeft, "")
	if d := tr.ordinalWedgeGateDecide(translateCtx{}, j); !d.Gated {
		t.Fatalf("fixture must gate, got %+v", d)
	}
	legTypes := tr.gatedJoinLegTypes(translateCtx{}, j)
	// The buried source S must have a window: box-corr = the cluster's
	// binding (its rightmost leaf X), offset 0 within the cluster concat.
	s, ok := legTypes["S"]
	if !ok {
		t.Fatalf("gatedJoinLegTypes lacks the BURIED leg S: %v — the WHERE-pred bake map diverged from the seed's", keysOf(legTypes))
	}
	if s.bakeCorr == "" || s.leafOffset != 0 || s.leafTyp == nil || len(s.typ.Fields) <= len(s.leafTyp.Fields) {
		t.Fatalf("buried S window = {corr %q offset %d leaf %v concat %v} — want a box-corr window into the cluster concat", s.bakeCorr, s.leafOffset, s.leafTyp, s.typ)
	}
	// And it must AGREE with the seed map's entry bit-for-bit.
	_, seedTypes, _ := tr.ordinalJoinSeedFields(translateCtx{}, tr.legsOfGatedJoin(j))
	seedS, ok := seedTypes["S"]
	if !ok {
		t.Fatal("seed legTypes lacks buried S — fixture invalid")
	}
	if s.bakeCorr != seedS.bakeCorr || s.leafOffset != seedS.leafOffset ||
		len(s.typ.Fields) != len(seedS.typ.Fields) || len(s.leafTyp.Fields) != len(seedS.leafTyp.Fields) {
		t.Fatalf("WHERE-pred buried window %+v disagrees with the seed's %+v", s, seedS)
	}
}

func TestClusterCTEPropertyReadsDoNotPublishBindings(t *testing.T) {
	t.Parallel()
	for _, property := range []string{"eligibility", "arity"} {
		t.Run(property, func(t *testing.T) {
			t.Parallel()
			body, result := scan("C", "BODY"), scan("D", "RESULT")
			input := logical.NewCTE("D", body, result, false)
			plain := testCTEProducer("C", scan("Order", "O"))
			correlated := testCTEProducer("C", &logical.LogicalFilter{
				Input: scan("Order", "O"), CorrelatedScalarSubqueries: []logical.CorrelatedScalarSubquery{{}},
			})
			for _, test := range []struct {
				producer *logical.CTEProducer
				eligible bool
				arity    int
			}{{plain, true, 1}, {correlated, false, arityPoison}, {plain, true, 1}} {
				tr := newGateTranslator(t)
				tr.cteScope = tr.cteScope.With(test.producer)
				if property == "eligibility" {
					if got := tr.ordinalEligible(translateCtx{}, input); got != test.eligible {
						t.Fatalf("eligibility = %t, want %t under this reader's registry", got, test.eligible)
					}
				} else if got := tr.clusterArity(translateCtx{}, input); got != test.arity {
					t.Fatalf("arity = %d, want %d under this reader's registry", got, test.arity)
				}
				if body.Source.Resolved() || result.Source.Resolved() || input.DefiningRegistry().Lookup("C") != nil {
					t.Fatal("cluster property read prepared or bound its caller's CTE graph")
				}
				if tr.cteScope.Lookup("C") != test.producer || tr.cteScope.Lookup("D") != nil {
					t.Fatal("cluster property read leaked its nested lexical scope")
				}
			}
		})
	}
}
