package query

// White-box pins for the GATHERED multi-source lateral-unnest
// translation (the flat (N+1)-quantifier select).
// The FDB e2e (array_unnest_ordinality_fdb_test.go multi-source families)
// proves rows; these prove the SEED and QUANTIFIER shapes plus the
// fail-open decline boundary directly.

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/metadata"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/relapi"
)

// newDisjointUnnestTranslator builds a translator over a CUSTOM two-table
// schema with fully DISJOINT column names (every pair of demo-proto tables
// shares PRICE, which the name-ambiguity gate rightly declines — the
// gather-admitting shape needs disjoint legs): SRC(SID, ARR) owns the array;
// AUX(XID, V) is the second source.
func newDisjointUnnestTranslator(t *testing.T) *cascadesTranslator {
	t.Helper()
	b := metadata.NewSchemaTemplateBuilder().SetName("w5wb")
	b.AddTable("SRC", []metadata.ColumnSpec{
		metadata.NewColumnSpec("SID", api.NewLongType(false), 1),
		metadata.NewColumnSpec("ARR", api.NewArrayType(api.NewLongType(false), true), 2),
	}, []string{"SID"})
	b.AddTable("AUX", []metadata.ColumnSpec{
		metadata.NewColumnSpec("XID", api.NewLongType(false), 1),
		metadata.NewColumnSpec("V", api.NewLongType(true), 2),
	}, []string{"XID"})
	b.AddTable("AUX2", []metadata.ColumnSpec{
		metadata.NewColumnSpec("YID", api.NewLongType(false), 1),
		metadata.NewColumnSpec("W", api.NewLongType(true), 2),
	}, []string{"YID"})
	// SRC2 deliberately SHARES the column name SID with SRC — the box-involved
	// cross-leg dup fixture (a FULL box of SRC2 collides with a sibling SRC scan).
	b.AddTable("SRC2", []metadata.ColumnSpec{
		metadata.NewColumnSpec("SID", api.NewLongType(false), 1),
		metadata.NewColumnSpec("W", api.NewLongType(true), 2),
	}, []string{"SID"})
	tmpl, err := b.Build()
	if err != nil {
		t.Fatalf("build schema: %v", err)
	}
	return &cascadesTranslator{
		md:              tmpl.Underlying(),
		cteScope:        logical.CTERegistry{},
		cteExprScope:    make(map[*logical.CTEProducer]expressions.RelationalExpression),
		cteColumnsScope: make(map[*logical.CTEProducer][]values.Field),
	}
}

func rawSRCArrayUnnest(t testing.TB, tr *cascadesTranslator, alias, atAlias string) *logical.LogicalUnnest {
	t.Helper()
	u, _ := rawBoundProtoUnnest(t, tr.md, "SRC", "S", []string{"s", "ARR"}, alias, atAlias, "ARR")
	return u
}

// gatheredFixture builds the canonical multi-source shape
// `FROM SRC s, AUX x, s.ARR AS EL [AT ord]` — the unnest join whose left is
// the 2-source comma cluster and whose owning source is the FIRST
// (non-rightmost) leg.
func gatheredFixture(t testing.TB, tr *cascadesTranslator, asAlias, atAlias string) (*logical.LogicalJoin, *logical.LogicalUnnest) {
	u := rawSRCArrayUnnest(t, tr, asAlias, atAlias)
	left := inner(scan("SRC", "s"), scan("AUX", "x"))
	return logical.NewJoin(left, u, logical.JoinInner, ""), u
}

// TestGatheredSeedShape pins the flat gathered translation: one
// select with N+1 quantifiers in FROM order; the Explode's collection is a
// BAKED reference to the OWNING source's own quantifier (the genuine
// per-source correlation — never the
// whole-cluster concat); the seed = full ordinal leg runs + the shared
// unnest-seed inner
// fields, asserted pristine for the full-baked AS+AT form.
func TestGatheredSeedShape(t *testing.T) {
	t.Parallel()
	tr := newDisjointUnnestTranslator(t)

	j, u := gatheredFixture(t, tr, "EL", "ORD")
	innerCorr := values.NamedCorrelationIdentifier("EL")
	sel := tr.translateGatheredUnnestCluster(translateCtx{}, j, u, innerCorr, values.NotNullLong, unnestTrailing).expr
	if sel == nil {
		t.Fatal("a gated 2-source cluster + owned unnest must gather, got nil (declined)")
	}
	gathered, isSel := sel.(*expressions.SelectExpression)
	if !isSel {
		t.Fatalf("gathered = %T, want *SelectExpression", sel)
	}
	quants := gathered.GetQuantifiers()
	if len(quants) != 3 {
		t.Fatalf("gathered select has %d quantifiers, want 3 (S, X-aux, X in FROM order)", len(quants))
	}
	if quants[0].GetAlias().Name() != "S" || quants[1].GetAlias().Name() != "X" || quants[2].GetAlias() != innerCorr {
		t.Fatalf("quantifier order/aliases = [%s %s %s], want FROM order [S X EL] (leg aliases flow UPPER via sourceAlias)",
			quants[0].GetAlias(), quants[1].GetAlias(), quants[2].GetAlias())
	}

	// The Explode: its collection is baked ofOrdinal over the OWNER's own
	// typed QOV — correlation "O", frontier-pinned, at the owner-type index of
	// the classified field.
	explode := quants[2].GetRangesOver().Members()[0]
	exp, isExp := explode.(*expressions.ExplodeExpression)
	if !isExp {
		t.Fatalf("inner quantifier ranges over %T, want *ExplodeExpression", explode)
	}
	coll, isFV := values.AsFieldValue(exp.GetCollectionValue())
	if !isFV || !coll.Path().IsFrontierPinned() {
		t.Fatalf("collection = %T (exact=%v), want a frontier-pinned exact FieldValue", exp.GetCollectionValue(), isFV)
	}
	qov, isQOV := values.AsQuantifiedObjectValue(coll.ChildValue())
	if !isQOV || !strings.EqualFold(qov.Correlation().Name(), "s") {
		t.Fatalf("collection correlates to %v, want the OWNING source s (the per-source edge, never the cluster concat)", coll.ChildValue())
	}
	ownerType := tr.ordinalLegType(translateCtx{}, scan("SRC", "s"))
	wantIdx, _ := ownerType.FieldIndexUnique("ARR")
	acc, single := coll.Path().Accessor(0)
	if !single || coll.Path().Len() != 1 || acc.Ordinal() != wantIdx {
		t.Fatalf("collection baked at ordinals %v, want [%d] (the unique-name ordinal of the classified field on the OWNER type)", coll.Path().Ordinals(), wantIdx)
	}

	// The seed: full O-run + full C-run + element + ordinal — all baked (AS+AT
	// is the full-baked form) — and pristine per AssertOrdinalJoinSeed.
	rc, isRC := gathered.GetResultValue().(*values.RecordConstructorValue)
	if !isRC {
		t.Fatalf("seed = %T, want the ordinal RC", gathered.GetResultValue())
	}
	values.AssertOrdinalJoinSeed(rc)
	cType := tr.ordinalLegType(translateCtx{}, scan("AUX", "x"))
	wantFields := len(ownerType.Fields) + len(cType.Fields) + 2
	if len(rc.Fields) != wantFields {
		t.Fatalf("seed has %d fields, want %d (O-run + TR-run + element + ordinal)", len(rc.Fields), wantFields)
	}
	if rc.Fields[wantFields-2].Name != "EL" || rc.Fields[wantFields-1].Name != "ORD" {
		t.Fatalf("inner field names = [%s %s], want [EL ORD] (the AS/AT aliases)",
			rc.Fields[wantFields-2].Name, rc.Fields[wantFields-1].Name)
	}
}

// TestGatheredDeclineBoundary pins the fail-open scope:
// every declined shape returns nil so the caller keeps the name-model path
// that handles it today.
func TestGatheredDeclineBoundary(t *testing.T) {
	t.Parallel()
	tr := newDisjointUnnestTranslator(t)
	innerCorr := values.NamedCorrelationIdentifier("EL")

	// (a) ON-carrying cluster GATHERS: the ON conjunct rides the flat select
	// baked through the cluster spine.
	uOn := rawSRCArrayUnnest(t, tr, "EL", "")
	onLeft := logical.NewJoinWithPredicate(scan("SRC", "s"), scan("AUX", "x"), logical.JoinInner,
		corrEq(t, "x", "XID", "s", "SID"))
	jOn := logical.NewJoin(onLeft, uOn, logical.JoinInner, "")
	gotOn := tr.translateGatheredUnnestCluster(translateCtx{}, jOn, uOn, innerCorr, values.NotNullLong, unnestTrailing).expr
	if gotOn == nil {
		t.Fatal("an ON-carrying cluster must GATHER")
	}
	if len(gotOn.(*expressions.SelectExpression).GetPredicates()) == 0 {
		t.Fatal("the gathered ON-carrying select must carry the ON conjunct")
	}

	// (b) NAME-AMBIGUOUS bare-twin: a column name shared by two
	// NON-BOX legs (same table twice) GATHERS via the RAW seed — NOT a positional
	// wrap. Each plain leg is its own quantifier, so a qualified `s.SID`/`s2.SID` read
	// routes to its own scan (in the SELECT, an outer WHERE, and a cross-leg predicate
	// alike — an FDB integration test pins those rows). A wrap here would be wrong: its bare
	// pass-through key would make an outer filter resolve a qualified dup column to
	// first-match. (A BARE ambiguous reference errors 42702 at semantic analysis
	// before the translator, so only qualified reads reach here.) The raw seed is a
	// SelectExpression, no nested projection.
	uDup := rawSRCArrayUnnest(t, tr, "EL", "")
	jDup := logical.NewJoin(inner(scan("SRC", "s"), scan("SRC", "s2")), uDup, logical.JoinInner, "")
	gotDup := tr.translateGatheredUnnestCluster(translateCtx{}, jDup, uDup, innerCorr, values.NotNullLong, unnestTrailing).expr
	if gotDup == nil {
		t.Fatal("cross-leg duplicate column names between two non-box legs must GATHER via the raw seed, not decline")
	}
	if _, ok := gotDup.(*expressions.SelectExpression); !ok {
		t.Fatalf("non-box dup-name gather must be the RAW seed SelectExpression (no wrap), got %T", gotDup)
	}

	// (b2) BOX-INVOLVED CROSS-LEG dup: a merge-opaque FULL box
	// leg BURYING SID collides with a sibling SRC scan's SID — the dup crosses legs with one
	// leg a box. The two SIDs live in DIFFERENT legs, so each keeps its own [Offset,Width)
	// window (the box's buried SID sub-window via finalizeSeedWindows, the scan's SID run),
	// and a qualified read routes by SLOT — it GATHERS the raw seed. The
	// discriminating FULL-NULL / cross-leg-predicate / ORDER BY rows are pinned e2e in
	// the sqldriver FDB integration suite.
	uBox := rawSRCArrayUnnest(t, tr, "EL", "")
	boxLeg := logical.NewJoin(scan("SRC2", "s2"), scan("AUX", "x"), logical.JoinFull, "")
	jBox := logical.NewJoin(inner(boxLeg, scan("SRC", "s")), uBox, logical.JoinInner, "")
	gotBox := tr.translateGatheredUnnestCluster(translateCtx{}, jBox, uBox, innerCorr, values.NotNullLong, unnestTrailing).expr
	if _, ok := gotBox.(*expressions.SelectExpression); !ok {
		t.Fatalf("a box-involved CROSS-LEG dup must GATHER the raw seed, got %T", gotBox)
	}

	// (b2-within) WITHIN-BOX dup: a
	// single merge-opaque FULL box whose concat carries the SAME column name TWICE (SRC2.W +
	// AUX2.W are both `W`) GATHERS. buriedLegBounds windows the two same-named buried
	// leaves at distinct slots, so a qualified SRC2.W / AUX2.W resolves to its own window;
	// the box's DOUBLY-null-fill (both W NULL on opposite unmatched rows) resolves through
	// the FULL-NULL substrate (e2e discriminating rows: the sqldriver FDB integration suite).
	uWithin := rawSRCArrayUnnest(t, tr, "EL", "")
	withinBox := logical.NewJoin(scan("SRC2", "s2"), scan("AUX2", "y"), logical.JoinFull, "")
	jWithin := logical.NewJoin(inner(withinBox, scan("SRC", "s")), uWithin, logical.JoinInner, "")
	gotWithin := tr.translateGatheredUnnestCluster(translateCtx{}, jWithin, uWithin, innerCorr, values.NotNullLong, unnestTrailing).expr
	if _, ok := gotWithin.(*expressions.SelectExpression); !ok {
		t.Fatalf("a WITHIN-box dup (two same-named columns in ONE box) must GATHER the raw seed, got %T", gotWithin)
	}

	// (b3) GROUPED non-box cross-leg dup GATHERS via the un-collapse: the SAME
	// two-scan bare-twin as case (b), UNDER AGGREGATE, returns
	// the RAW per-leg seed (a *SelectExpression, NOT the retired name-keyed wrap). The
	// ancestor GROUP-BY positionally bakes its keys over it (translateAggregate:
	// OrdinalSeedLegWindows for leg columns — a TRAILING-element bare-twin windows
	// cleanly). The collapse and its ALIAS.COL name keys are gone; the qualified dup
	// keys route by slot, not first-match. Same cluster as (b) — the ONLY difference is
	// underAggregate, and both now gather the raw seed.
	uGrouped := rawSRCArrayUnnest(t, tr, "EL", "")
	jGrouped := logical.NewJoin(inner(scan("SRC", "s"), scan("SRC", "s2")), uGrouped, logical.JoinInner, "")
	gotGrouped := tr.translateGatheredUnnestCluster(translateCtx{underAggregate: true}, jGrouped, uGrouped, innerCorr, values.NotNullLong, unnestTrailing).expr
	if _, ok := gotGrouped.(*expressions.SelectExpression); !ok {
		t.Fatalf("a GROUPED non-box cross-leg dup must GATHER via the un-collapse (raw SelectExpression), got %T", gotGrouped)
	}

	// (c) SHADOWING GATHERS: the element alias
	// equaling an outer column name resolves correctly — the visitor
	// qualifies the shadowed bare projection and the span windows route the
	// qualified read to the ELEMENT leg (last-binding-wins preserved).
	uShadow := rawSRCArrayUnnest(t, tr, "V", "")
	jShadow := logical.NewJoin(inner(scan("SRC", "s"), scan("AUX", "x")), uShadow, logical.JoinInner, "")
	if got := tr.translateGatheredUnnestCluster(translateCtx{}, jShadow, uShadow, values.NamedCorrelationIdentifier("V"), values.NotNullLong, unnestTrailing).expr; got == nil {
		t.Fatal("an element alias shadowing an outer column must GATHER")
	}

	// (d) UNGATED left cluster: flows name-model rows the baked collection
	// cannot consume. A gated outer box gathers as
	// ONE opaque leg (see TestOuterBoxLeftGathers); the still-
	// ungated class is a DUPLICATE-BINDING cluster, poisoned by the wedge
	// gate before any leg translates.
	uLeft := rawSRCArrayUnnest(t, tr, "EL", "")
	jLeft := logical.NewJoin(
		inner(scan("SRC", "s"), scan("SRC", "s")),
		uLeft, logical.JoinInner, "")
	if got := tr.translateGatheredUnnestCluster(translateCtx{}, jLeft, uLeft, innerCorr, values.NotNullLong, unnestTrailing).expr; got != nil {
		t.Fatal("an UNGATED (duplicate-binding) cluster must DECLINE")
	}

	// (e) SINGLE-SOURCE left: the binary unnest-seed path owns N=1.
	uSingle := rawSRCArrayUnnest(t, tr, "EL", "")
	jSingle := logical.NewJoin(scan("SRC", "s"), uSingle, logical.JoinInner, "")
	if got := tr.translateGatheredUnnestCluster(translateCtx{}, jSingle, uSingle, innerCorr, values.NotNullLong, unnestTrailing).expr; got != nil {
		t.Fatal("a single-source outer must DECLINE the gather (the binary seed owns it)")
	}

	// (f) The bound owner must be a gathered PLAIN leg: a real exact array
	// correlated to foreign owner Z declines.
	foreignLayout := &values.RecordType{Fields: []values.Field{
		{Name: "ARR", Ordinal: 0, FieldType: values.NewArrayType(false, values.NotNullLong)},
	}}
	uNoOwner, _ := rawBoundUnnest(t, []string{"z", "ORDER_ID"}, "EL", "", "Z", foreignLayout, 0)
	jNoOwner := logical.NewJoin(inner(scan("SRC", "s"), scan("AUX", "x")), uNoOwner, logical.JoinInner, "")
	if got := tr.translateGatheredUnnestCluster(translateCtx{}, jNoOwner, uNoOwner, innerCorr, values.NotNullLong, unnestTrailing).expr; got != nil {
		t.Fatal("a foreign bound owner must DECLINE")
	}

	// (g) A bound owner layout that disagrees with SRC's actual source window
	// declines. Segments remains diagnostic and cannot manufacture a lookup.
	mismatchedLayout := &values.RecordType{Fields: []values.Field{
		{Name: "A", Ordinal: 0, FieldType: values.NewArrayType(false, values.NotNullLong)},
	}}
	uDeep, _ := rawBoundUnnest(t, []string{"s", "A", "B"}, "EL", "", "S", mismatchedLayout, 0)
	jDeep := logical.NewJoin(inner(scan("SRC", "s"), scan("AUX", "x")), uDeep, logical.JoinInner, "")
	if got := tr.translateGatheredUnnestCluster(translateCtx{}, jDeep, uDeep, innerCorr, values.NotNullLong, unnestTrailing).expr; got != nil {
		t.Fatal("a bound collection with a mismatched source window must DECLINE")
	}
}

// TestGatheredMixedElementSkipsAssert pins the NO-AT gathered form:
// a MIXED RC (baked outer runs + a direct bare-QOV element) — legitimately
// not AssertOrdinalJoinSeed-conformant, same rule as the binary unnest seed.
func TestGatheredMixedElementSkipsAssert(t *testing.T) {
	t.Parallel()
	tr := newDisjointUnnestTranslator(t)

	j, u := gatheredFixture(t, tr, "EL", "")
	sel := tr.translateGatheredUnnestCluster(translateCtx{}, j, u, values.NamedCorrelationIdentifier("EL"), values.NotNullLong, unnestTrailing).expr
	if sel == nil {
		t.Fatal("the no-AT gathered form must translate")
	}
	rc := sel.(*expressions.SelectExpression).GetResultValue().(*values.RecordConstructorValue)
	last := rc.Fields[len(rc.Fields)-1]
	if _, isQOV := values.AsQuantifiedObjectValue(last.Value); !isQOV {
		t.Fatalf("no-AT element field = %T, want the DIRECT bare QOV (Java's primitive branch; the mixed RC skips the seed assert)", last.Value)
	}
	if last.Name != "EL" {
		t.Fatalf("element field name = %q, want the AS alias EL", last.Name)
	}
}

// TestBakeNormalizesCorrelationCase pins the gather-boundary case
// authority: bakeGatedJoinPredicates matches leg aliases case-insensitively
// but must EMIT the baked node under the leg-alias case the gather minted
// (UPPER via sourceAlias) — a baked correlation in the reference's original
// case diverges from the quantifier it binds to, and downstream
// classification (exact-compare) silently misrouted a lowercase ON conjunct
// as deeply-correlated. Unreachable via production
// SQL (uppercased upstream) — pinned white-box.
func TestBakeNormalizesCorrelationCase(t *testing.T) {
	t.Parallel()
	tr := newDisjointUnnestTranslator(t)

	pu := tr.ordinalLegType(translateCtx{}, scan("SRC", "s"))
	aux := tr.ordinalLegType(translateCtx{}, scan("AUX", "x"))
	legTypes := map[string]bakeLegType{
		"S": {typ: pu, leafOffset: 0, leafTyp: pu},
		"X": {typ: aux, leafOffset: 0, leafTyp: aux},
	}
	// A cross-leg conjunct whose references carry LOWERCASE correlations and
	// the exact source-row types the bake windows state.
	pred := predicates.NewComparisonPredicate(
		exactTestField(t, exactTestQOV(t, "s", pu), 0),
		predicates.Comparison{
			Type:    predicates.ComparisonEquals,
			Operand: exactTestField(t, exactTestQOV(t, "x", aux), 0),
		},
	)
	baked := bakeGatedJoinPredicates([]predicates.QueryPredicate{pred}, legTypes)
	found := 0
	predicates.ReplaceValues(baked[0], func(v values.Value) values.Value {
		if fv, isFV := values.AsFieldValue(v); isFV {
			qov, isQOV := values.AsQuantifiedObjectValue(fv.ChildValue())
			if !isQOV {
				t.Fatalf("baked field owner = %T, want exact QOV", fv.ChildValue())
			}
			if n := qov.Correlation().Name(); n != strings.ToUpper(n) {
				t.Errorf("baked correlation %q keeps the reference's original case — must take the gather's UPPER case authority", n)
			}
			found++
		}
		return v
	})
	if found != 2 {
		t.Fatalf("expected both cross-leg references baked, got %d", found)
	}
}

// chainEqPredLocal builds a cross-leg equality conjunct over two named
// correlations (the white-box twin of the SQL WHERE/ON spelling).
func chainEqPredLocal(t *testing.T, a, aCol, b, bCol string) predicates.QueryPredicate {
	t.Helper()
	return predicates.NewComparisonPredicate(
		exactTestNamedField(t, a, aCol, values.NotNullLong),
		predicates.Comparison{
			Type:    predicates.ComparisonEquals,
			Operand: exactTestNamedField(t, b, bCol, values.NotNullLong),
		},
	)
}

// enclosedFixture builds the ENCLOSED shape `FROM SRC s, s.ARR AS EL, AUX x`
// — the unnest join buried as the LEFT leg of the enclosing cluster, the
// rotation's canonical input.
func enclosedFixture(t testing.TB, tr *cascadesTranslator, asAlias, atAlias string) *logical.LogicalJoin {
	u := rawSRCArrayUnnest(t, tr, asAlias, atAlias)
	unnestJoin := logical.NewJoin(scan("SRC", "s"), u, logical.JoinInner, "")
	return logical.NewJoin(unnestJoin, scan("AUX", "x"), logical.JoinInner, "")
}

// TestEnclosedRotation pins the rotation: the buried-unnest
// cluster rebuilds as Join(Join(plain legs, FROM order), Unnest) — the exact
// root form the gathered-cluster builder owns — and the full dispatch produces the
// same flat gathered select the trailing form does.
func TestEnclosedRotation(t *testing.T) {
	t.Parallel()
	tr := newDisjointUnnestTranslator(t)

	root := enclosedFixture(t, tr, "EL", "")
	rebuilt, u, elementType, pos, ok := tr.rotateEnclosedUnnest(root)
	if !ok {
		t.Fatal("the enclosed 2-plain-leg cluster must classify and rotate, got ok=false")
	}
	if u == nil || elementType == nil || elementType.Code() != values.TypeCodeLong || elementType.IsNullable() {
		t.Fatalf("classification: u=%v type=%v, want exact LONG NOT NULL", u != nil, elementType)
	}
	if _, isU := rebuilt.Right.(*logical.LogicalUnnest); !isU {
		t.Fatalf("rotation must place the unnest at root-right, got %T", rebuilt.Right)
	}
	lj, isJ := rebuilt.Left.(*logical.LogicalJoin)
	if !isJ {
		t.Fatalf("rotated left = %T, want the plain-leg join", rebuilt.Left)
	}
	ls, lok := lj.Left.(*logical.LogicalScan)
	rs, rok := lj.Right.(*logical.LogicalScan)
	if !lok || !rok || ls.Table != "SRC" || rs.Table != "AUX" {
		t.Fatalf("rotated plain legs = (%T, %T), want (Scan(SRC), Scan(AUX)) in FROM order", lj.Left, lj.Right)
	}
	if rebuilt.OnPredicate != nil || lj.OnPredicate != nil {
		t.Fatal("a pure comma cluster must rotate ON-free at both levels")
	}
	if pos != 1 {
		t.Fatalf("unnestPos = %d, want 1 (`FROM SRC, SRC.arr, AUX` — one plain leg precedes)", pos)
	}

	sel := tr.translateEnclosedUnnestGather(translateCtx{}, root, nil)
	if sel == nil {
		t.Fatal("the enclosed dispatch must gather, got nil")
	}
	gathered, isSel := sel.(*expressions.SelectExpression)
	if !isSel {
		t.Fatalf("gathered = %T, want *SelectExpression", sel)
	}
	quants := gathered.GetQuantifiers()
	if len(quants) != 3 {
		t.Fatalf("gathered select has %d quantifiers, want 3", len(quants))
	}
	// FROM order preserved: the Explode sits at the unnest's position (after
	// SRC, before AUX) so a SELECT * expansion matches the user's FROM list.
	if quants[1].GetAlias().Name() != "EL" || quants[0].GetAlias().Name() != "S" || quants[1+1].GetAlias().Name() != "X" {
		t.Fatalf("quantifier order = [%s %s %s], want FROM order [S EL X]",
			quants[0].GetAlias(), quants[1].GetAlias(), quants[2].GetAlias())
	}
	// The seed fields mirror the same order: SRC's run, the element, AUX's run.
	rc := gathered.GetResultValue().(*values.RecordConstructorValue)
	names := make([]string, 0, len(rc.Fields))
	for _, f := range rc.Fields {
		names = append(names, f.Name)
	}
	want := []string{"SID", "ARR", "EL", "XID", "V"}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("seed field order = %v, want FROM order %v", names, want)
	}
}

// TestEnclosedRotationONCollection pins the ON handling: every ON
// conjunct collected along the buried spine (including one referencing the
// ELEMENT alias) rides the rebuilt ROOT's OnPredicate — never the plain-leg
// chain, where the element is out of scope.
func TestEnclosedRotationONCollection(t *testing.T) {
	t.Parallel()
	tr := newDisjointUnnestTranslator(t)

	u := rawSRCArrayUnnest(t, tr, "EL", "")
	unnestJoin := logical.NewJoin(scan("SRC", "s"), u, logical.JoinInner, "")
	onPred := chainEqPredLocal(t, "x", "XID", "s", "SID")
	root := logical.NewJoinWithPredicate(unnestJoin, scan("AUX", "x"), logical.JoinInner, onPred)

	rebuilt, _, _, _, ok := tr.rotateEnclosedUnnest(root)
	if !ok {
		t.Fatal("the ON-carrying enclosed cluster must rotate")
	}
	lj := rebuilt.Left.(*logical.LogicalJoin)
	if lj.OnPredicate != nil {
		t.Fatal("the rotated plain-leg chain must stay ON-free (the element may be referenced)")
	}
	got, isQP := rebuilt.OnPredicate.(predicates.QueryPredicate)
	if !isQP || got == nil {
		t.Fatalf("the collected ON conjunct must ride the rebuilt ROOT, got %T", rebuilt.OnPredicate)
	}
}

// TestEnclosedRotationDeclineBoundary pins the fail-open declines:
// (a) two buried unnests; (b) a single plain leg (nothing to enclose);
// (c) the element alias colliding with a leg AFTER the unnest in FROM order —
// the widened all-legs collision scope the rotation demands (the original
// gauntlet only sees the legs BEFORE the unnest); (d) a LEFT-kind root.
func TestEnclosedRotationDeclineBoundary(t *testing.T) {
	t.Parallel()
	tr := newDisjointUnnestTranslator(t)

	u2 := rawSRCArrayUnnest(t, tr, "E2", "")
	twoUnnests := logical.NewJoin(
		logical.NewJoin(enclosedFixture(t, tr, "EL", ""), u2, logical.JoinInner, ""),
		scan("AUX", "y"), logical.JoinInner, "")
	if _, _, _, _, ok := tr.rotateEnclosedUnnest(twoUnnests); ok {
		t.Error("two buried unnests must decline (chained/multi is out of scope)")
	}

	u := rawSRCArrayUnnest(t, tr, "EL", "")
	singleLeg := logical.NewJoin(scan("SRC", "s"), u, logical.JoinInner, "")
	if _, _, _, _, ok := tr.rotateEnclosedUnnest(singleLeg); ok {
		t.Error("the root form (unnest at root-right) must decline — translateUnnestJoin owns it")
	}

	uCollide := rawSRCArrayUnnest(t, tr, "X", "")
	collideRoot := logical.NewJoin(
		logical.NewJoin(scan("SRC", "s"), uCollide, logical.JoinInner, ""),
		scan("AUX", "x"), logical.JoinInner, "")
	if _, _, _, _, ok := tr.rotateEnclosedUnnest(collideRoot); ok {
		t.Error("an element alias colliding with a TRAILING leg alias must decline (all-legs scope)")
	}

	leftRoot := logical.NewJoin(
		logical.NewJoin(scan("SRC", "s"), u, logical.JoinInner, ""),
		scan("AUX", "x"), logical.JoinLeft, "")
	if _, _, _, _, ok := tr.rotateEnclosedUnnest(leftRoot); ok {
		t.Error("a LEFT-kind enclosing root must decline (inner-only rotation)")
	}
}

// TestEnclosedRotationONElementRewrite pins the review finding:
// a collected ON conjunct referencing the ELEMENT alias rides the rebuilt
// root's OnPredicate, and the builder must REWRITE it (rewriteUnnestPredicate
// — the WHERE merge arm's exact treatment) before baking: the Explode flows a
// bare scalar (no-AT), so an unrewritten `FieldValue(QOV(EL), "EL")`
// evaluates NIL and the join silently drops or misfilters every row.
func TestEnclosedRotationONElementRewrite(t *testing.T) {
	t.Parallel()
	tr := newDisjointUnnestTranslator(t)

	u := rawSRCArrayUnnest(t, tr, "EL", "")
	unnestJoin := logical.NewJoin(scan("SRC", "s"), u, logical.JoinInner, "")
	onPred := chainEqPredLocal(t, "x", "V", "EL", "EL") // B.V = EL — references the element
	root := logical.NewJoinWithPredicate(unnestJoin, scan("AUX", "x"), logical.JoinInner, onPred)

	sel := tr.translateEnclosedUnnestGather(translateCtx{}, root, nil)
	if sel == nil {
		t.Fatal("the ON-carrying enclosed cluster must gather")
	}
	gathered := sel.(*expressions.SelectExpression)
	var sawBareElementQOV, sawUnrewritten bool
	inspect := func(v values.Value) {
		if v == nil {
			return
		}
		values.WalkValue(v, func(node values.Value) bool {
			if fv, isFV := values.AsFieldValue(node); isFV {
				if qov, isQOV := values.AsQuantifiedObjectValue(fv.ChildValue()); isQOV &&
					strings.EqualFold(qov.Correlation().Name(), "EL") && strings.EqualFold(fv.DisplayName(), "EL") {
					sawUnrewritten = true
				}
			}
			if qov, isQOV := values.AsQuantifiedObjectValue(node); isQOV && strings.EqualFold(qov.Correlation().Name(), "EL") {
				sawBareElementQOV = true
			}
			return true
		})
	}
	for _, p := range gathered.GetPredicates() {
		predicates.ReplaceValues(p, func(v values.Value) values.Value {
			inspect(v)
			return v
		})
	}
	if sawUnrewritten {
		t.Fatal("the collected ON's element ref survived UNREWRITTEN (FieldValue(QOV(EL), EL)) — it evaluates NIL over the bare-scalar Explode (silent drop/misfilter)")
	}
	if !sawBareElementQOV {
		t.Fatal("the rewritten ON must reference the element as the bare QOV(EL) (the no-AT scalar collapse)")
	}
}

// TestEnclosedRotationThreeLegsMidUnnest pins the wider-cluster
// bookkeeping the 2-leg pins cannot (the review coverage ask): with THREE
// plain legs and the unnest strictly in the middle of the FROM list
// (`FROM SRC s, s.ARR AS EL, AUX x, AUX2 y`), the rotation reports the right
// unnestPos and the built select preserves FROM order in BOTH the quantifier
// list and the seed-field offsets (the per-leg run-width summation).
func TestEnclosedRotationThreeLegsMidUnnest(t *testing.T) {
	t.Parallel()
	tr := newDisjointUnnestTranslator(t)

	u := rawSRCArrayUnnest(t, tr, "EL", "")
	unnestJoin := logical.NewJoin(scan("SRC", "s"), u, logical.JoinInner, "")
	mid := logical.NewJoin(unnestJoin, scan("AUX", "x"), logical.JoinInner, "")
	root := logical.NewJoin(mid, scan("AUX2", "y"), logical.JoinInner, "")

	_, _, _, pos, ok := tr.rotateEnclosedUnnest(root)
	if !ok || pos != 1 {
		t.Fatalf("rotate: ok=%v pos=%d, want ok with unnestPos 1 (one plain leg precedes)", ok, pos)
	}

	sel := tr.translateEnclosedUnnestGather(translateCtx{}, root, nil)
	if sel == nil {
		t.Fatal("the 3-plain-leg mid-unnest cluster must gather")
	}
	gathered := sel.(*expressions.SelectExpression)
	quants := gathered.GetQuantifiers()
	order := make([]string, 0, len(quants))
	for _, q := range quants {
		order = append(order, q.GetAlias().Name())
	}
	if strings.Join(order, ",") != "S,EL,X,Y" {
		t.Fatalf("quantifier order = %v, want FROM order [S EL X Y]", order)
	}
	rc := gathered.GetResultValue().(*values.RecordConstructorValue)
	names := make([]string, 0, len(rc.Fields))
	for _, f := range rc.Fields {
		names = append(names, f.Name)
	}
	if strings.Join(names, ",") != "SID,ARR,EL,XID,V,YID,W" {
		t.Fatalf("seed field order = %v, want [SID ARR EL XID V YID W] (element at its FROM offset, per-leg runs intact)", names)
	}
}

// TestBoxLegOwnerGathers pins unnest-residual class 1: an owner
// BURIED inside a box leg of the gathered cluster (`FROM (s LEFT x), y,
// s.ARR AS EL`) gathers — the collection bakes at the box quantifier's
// WINDOW (the box quantifier's correlation, the buried leaf's offset in the
// concat), never a leg-local ordinal over a quantifier that does not exist
// at this select.
func TestBoxLegOwnerGathers(t *testing.T) {
	t.Parallel()
	tr := newDisjointUnnestTranslator(t)
	box := logical.NewJoin(scan("SRC", "s"), scan("AUX", "x"), logical.JoinLeft, "")
	left := inner(box, scan("AUX2", "y"))
	u := rawSRCArrayUnnest(t, tr, "EL", "ORD")
	j := logical.NewJoin(left, u, logical.JoinInner, "")
	innerCorr := values.NamedCorrelationIdentifier("EL")
	sel := tr.translateGatheredUnnestCluster(translateCtx{}, j, u, innerCorr, values.NotNullLong, unnestTrailing).expr
	if sel == nil {
		t.Fatal("a buried box-leg owner must GATHER (class 1), got nil (declined)")
	}
	gathered := sel.(*expressions.SelectExpression)
	quants := gathered.GetQuantifiers()
	if len(quants) != 3 {
		t.Fatalf("quantifiers = %d, want 3 (box leg, y, EL)", len(quants))
	}
	explode := quants[2].GetRangesOver().Members()[0]
	exp, isExp := explode.(*expressions.ExplodeExpression)
	if !isExp {
		t.Fatalf("inner quantifier ranges over %T, want *ExplodeExpression", explode)
	}
	coll, isFV := values.AsFieldValue(exp.GetCollectionValue())
	if !isFV || !coll.Path().IsFrontierPinned() {
		t.Fatalf("collection = %T, want a frontier-pinned baked FieldValue", exp.GetCollectionValue())
	}
	qov, isQOV := values.AsQuantifiedObjectValue(coll.ChildValue())
	if !isQOV {
		t.Fatalf("collection owner = %T, want exact box QOV", coll.ChildValue())
	}
	// The box quantifier's binding carries the leg's minted $BOX name; the
	// concat is 4 wide (SID, ARR, XID, V) with s's window at offset 0 —
	// ARR = concat ordinal 1.
	if qov.Correlation() != quants[0].GetAlias() {
		t.Fatalf("collection correlates to %s, want the BOX leg quantifier %s (the box-leg window)", qov.Correlation(), quants[0].GetAlias())
	}
	rt := qov.FlowedType().(*values.RecordType)
	if len(rt.Fields) != 4 {
		t.Fatalf("collection QOV type = %d fields, want the 4-wide box concat", len(rt.Fields))
	}
	acc, single := coll.Path().Accessor(0)
	if !single || coll.Path().Len() != 1 || acc.Ordinal() != 1 {
		t.Fatalf("collection ordinal = %v, want box-level 1 (offset 0 + ARR idx 1)", coll.Path().Ordinals())
	}

	// Seed RC run layout: the leg runs must be the flat
	// concat the box + y contribute, in FROM order — box concat [SID ARR XID
	// V] baked over the box quantifier, then y's [YID W] baked over y, then
	// the element/ordinal run over EL. Assert the RUN structure, not just the
	// collection: a wrong run layout mis-windows every downstream read.
	rc := gathered.GetResultValue().(*values.RecordConstructorValue)
	wantNames := []string{"SID", "ARR", "XID", "V", "YID", "W", "EL", "ORD"}
	if len(rc.Fields) != len(wantNames) {
		t.Fatalf("seed RC has %d fields, want %d (box concat + y + element/ordinal)", len(rc.Fields), len(wantNames))
	}
	boxAlias := quants[0].GetAlias()
	yAlias := quants[1].GetAlias()
	for i, want := range wantNames {
		f := rc.Fields[i]
		if !strings.EqualFold(f.Name, want) {
			t.Fatalf("seed field %d = %q, want %q (FROM-order concat)", i, f.Name, want)
		}
		fv, ok := values.AsFieldValue(f.Value)
		if !ok {
			t.Fatalf("seed field %d (%s) is %T, want a baked FieldValue", i, f.Name, f.Value)
		}
		childQOV, childOK := values.AsQuantifiedObjectValue(fv.ChildValue())
		if !childOK {
			t.Fatalf("seed field %d owner = %T, want exact QOV", i, fv.ChildValue())
		}
		child := childQOV.Correlation()
		switch {
		case i < 4 && child != boxAlias: // the 4-wide box concat run
			t.Fatalf("seed field %d (%s) correlates to %s, want the box leg %s", i, f.Name, child, boxAlias)
		case i >= 4 && i < 6 && child != yAlias: // y's run
			t.Fatalf("seed field %d (%s) correlates to %s, want leg y %s", i, f.Name, child, yAlias)
		case i >= 6 && child != innerCorr: // the element/ordinal run
			t.Fatalf("seed field %d (%s) correlates to %s, want the element %s", i, f.Name, child, innerCorr)
		}
	}
}

// TestOuterBoxLeftGathers pins the rule: a gated OUTER box as the unnest's LEFT gathers as ONE OPAQUE leg —
// never its legs into the flat select — plus the Explode. The padded row's
// NULL array explodes to zero rows downstream (Java's Explode-over-NULL).
// The box carries a REAL ON predicate: the box's gating ON must stay INSIDE
// the box leg and never hoist into the flat select's predicates (a hoisted
// copy re-applies the ON as a WHERE and converts LEFT to INNER — the padded
// row's NULL-supplied columns fail it and the row silently drops; the FDB
// row-matrix pin caught exactly that with an ON-free box here).
func TestOuterBoxLeftGathers(t *testing.T) {
	t.Parallel()
	tr := newDisjointUnnestTranslator(t)
	box := logical.NewJoinWithPredicate(scan("SRC", "s"), scan("AUX", "x"), logical.JoinLeft,
		chainEqPredLocal(t, "x", "XID", "s", "SID"))
	u := rawSRCArrayUnnest(t, tr, "EL", "ORD")
	j := logical.NewJoin(box, u, logical.JoinInner, "")
	innerCorr := values.NamedCorrelationIdentifier("EL")
	sel := tr.translateGatheredUnnestCluster(translateCtx{}, j, u, innerCorr, values.NotNullLong, unnestTrailing).expr
	if sel == nil {
		t.Fatal("an outer box as unnest-left must GATHER as one leg (class 1), got nil")
	}
	gathered := sel.(*expressions.SelectExpression)
	quants := gathered.GetQuantifiers()
	if len(quants) != 2 {
		t.Fatalf("quantifiers = %d, want 2 (the OPAQUE box + EL — the box's legs are never gathered)", len(quants))
	}
	if got := len(gathered.GetPredicates()); got != 0 {
		t.Fatalf("flat select carries %d predicates, want 0 — the OUTER box's gating ON must stay inside the box, never hoist (LEFT→INNER corruption)", got)
	}
	coll := exactTestFieldView(t, quants[1].GetRangesOver().Members()[0].(*expressions.ExplodeExpression).GetCollectionValue())
	qov, isQOV := values.AsQuantifiedObjectValue(coll.ChildValue())
	if !isQOV {
		t.Fatalf("collection owner = %T, want exact box QOV", coll.ChildValue())
	}
	if qov.Correlation() != quants[0].GetAlias() {
		t.Fatalf("collection correlates to %s, want the box quantifier %s", qov.Correlation(), quants[0].GetAlias())
	}
	acc, single := coll.Path().Accessor(0)
	if !single || coll.Path().Len() != 1 || acc.Ordinal() != 1 {
		t.Fatalf("collection ordinal = %v, want box-level 1", coll.Path().Ordinals())
	}
}

// TestDupAliasOwnerFirstMatch pins the owner-lookup discipline
// under DUPLICATE FROM aliases: the FIRST duplicate keeps the alias as its binding, later
// duplicates carry parser-minted ids the name lookup cannot reach, so
// `s.ARR` resolves to the FIRST leg's window and the collection correlates
// to THAT leg's binding — never the later duplicate's.
func TestDupAliasOwnerFirstMatch(t *testing.T) {
	t.Parallel()
	tr := newDisjointUnnestTranslator(t)
	first := scan("SRC", "s")
	second := scan("AUX", "s") // same SQL alias, distinct table
	second.Binding = "Q$DUP1"  // the parser's mint for a later duplicate
	u := rawSRCArrayUnnest(t, tr, "EL", "ORD")
	j := logical.NewJoin(inner(first, second), u, logical.JoinInner, "")
	innerCorr := values.NamedCorrelationIdentifier("EL")
	sel := tr.translateGatheredUnnestCluster(translateCtx{}, j, u, innerCorr, values.NotNullLong, unnestTrailing).expr
	if sel == nil {
		t.Fatal("a dup-alias cluster with distinct bindings must GATHER, got nil")
	}
	gathered := sel.(*expressions.SelectExpression)
	quants := gathered.GetQuantifiers()
	if len(quants) != 3 {
		t.Fatalf("quantifiers = %d, want 3", len(quants))
	}
	coll := exactTestFieldView(t, quants[2].GetRangesOver().Members()[0].(*expressions.ExplodeExpression).GetCollectionValue())
	qov, isQOV := values.AsQuantifiedObjectValue(coll.ChildValue())
	if !isQOV || qov.Correlation().Name() != "S" {
		t.Fatalf("collection owner = %v, want the FIRST duplicate's binding S (first-match by alias, correlate by binding)", qov)
	}
}

// TestOpaqueBoxNestedClusterPredsStayInside pins the twin of the
// ON-hoist guard: a class-1 opaque OUTER box whose null side is itself a
// nested inner cluster (`SRC LEFT JOIN (AUX JOIN AUX2 ON x.XID = y.YID), s.ARR
// AS EL`) must NOT leak that nested cluster's ON into the flat gathered
// select. The ON is already enforced inside the box leg's own translation;
// re-applying it flat over the box's NULL-padded rows fails the null-supplied
// AUX/AUX2 slots and silently drops the preserved SRC row (LEFT→INNER). The
// gather's flat select carries ZERO predicates for this shape.
func TestOpaqueBoxNestedClusterPredsStayInside(t *testing.T) {
	t.Parallel()
	tr := newDisjointUnnestTranslator(t)
	innerCluster := logical.NewJoin(scan("AUX", "x"), scan("AUX2", "y"), logical.JoinInner, "")
	innerCluster.OnPredicate = chainEqPredLocal(t, "x", "XID", "y", "YID")
	box := logical.NewJoin(scan("SRC", "s"), innerCluster, logical.JoinLeft, "")
	u := rawSRCArrayUnnest(t, tr, "EL", "")
	j := logical.NewJoin(box, u, logical.JoinInner, "")
	sel := tr.translateGatheredUnnestCluster(translateCtx{}, j, u, values.NamedCorrelationIdentifier("EL"), values.NotNullLong, unnestTrailing).expr
	if sel == nil {
		t.Fatal("a nested-cluster opaque box must GATHER, got nil")
	}
	if n := len(sel.(*expressions.SelectExpression).GetPredicates()); n != 0 {
		t.Fatalf("opaque outer box leaked %d nested-cluster predicates into the flat select, want 0 (the box's ONs stay inside)", n)
	}
}

// TestGatheredOuterConjunctCoupling pins the 3-state verdict routing
// at translateGatheredUnnestCluster's OUTER-box arm: UNBAKEABLE declines (nil,
// name-model), while None AND BAKEABLE gather an ordinal seed — admitting
// bakeable conjuncts, so a regression of gather's `== boxConjUnbakeable`
// comparison back to the blanket `!= boxConjNone` decline breaks the Bakeable
// arm here. A DISTINCT-leg-column box can't bypass the narrowing via the gather
// (SRC/AUX share no column name → the name-ambiguity decline never fires and
// can't mask the verdict). The corresponding e2e rows are OVER-DETERMINED (the
// name-model fallback yields the same rows), so the decline-vs-gather DECISION
// must be pinned white-box, not by row output — the same discipline the
// ClusteredBoxSeedsOrdinal pin follows.
func TestGatheredOuterConjunctCoupling(t *testing.T) {
	t.Parallel()
	tr := newDisjointUnnestTranslator(t)
	innerCorr := values.NamedCorrelationIdentifier("EL")

	// OUTER-box arm. None → must GATHER an ORDINAL seed (an unconditional/
	// over-broad decline would break the verdict-clear case — the very bug
	// path); BAKEABLE → must ALSO GATHER (the merge later bakes
	// the conjunct over the gather's recorded legTypes); UNBAKEABLE → must
	// DECLINE to name-model (the conjunct would merge by name over a positional
	// gather with no per-leg window → malformed). Both FULL and LEFT boxes are
	// tested, since LEFT shares the one-opaque-leg gather with FULL.
	for _, kind := range []logical.JoinKind{logical.JoinFull, logical.JoinLeft} {
		box := logical.NewJoinWithPredicate(scan("SRC", "s"), scan("AUX", "x"), kind,
			chainEqPredLocal(t, "x", "XID", "s", "SID"))
		u := rawSRCArrayUnnest(t, tr, "EL", "ORD")
		j := logical.NewJoin(box, u, logical.JoinInner, "")

		trClear := newDisjointUnnestTranslator(t)
		clear := trClear.translateGatheredUnnestCluster(translateCtx{unnestBoxLegConjunct: boxConjNone}, j, u, innerCorr, values.NotNullLong, unnestTrailing).expr
		if clear == nil {
			t.Fatalf("%v box, verdict None: must GATHER (got nil) — the decline must fire ONLY on Unbakeable", kind)
		}
		if _, ok := clear.(*expressions.SelectExpression).GetResultValue().(*values.RecordConstructorValue); !ok {
			t.Fatalf("%v box, verdict None: gathered seed must be the ordinal RC, got %T",
				kind, clear.(*expressions.SelectExpression).GetResultValue())
		}

		trBake := newDisjointUnnestTranslator(t)
		bakedGather := trBake.translateGatheredUnnestCluster(translateCtx{unnestBoxLegConjunct: boxConjBakeable}, j, u, innerCorr, values.NotNullLong, unnestTrailing)
		baked := bakedGather.expr
		if baked == nil {
			t.Fatalf("%v box, BAKEABLE: must GATHER (got nil) — B2 admits bakeable conjuncts; a `!= boxConjNone` blanket decline regressed", kind)
		}
		if _, ok := baked.(*expressions.SelectExpression).GetResultValue().(*values.RecordConstructorValue); !ok {
			t.Fatalf("%v box, BAKEABLE: gathered seed must be the ordinal RC, got %T",
				kind, baked.(*expressions.SelectExpression).GetResultValue())
		}
		if bakedGather.boxLegTypes == nil {
			t.Fatalf("%v box, BAKEABLE: gather must RECORD its legTypes for the merge-site bake (one-authority law), found no record", kind)
		}

		trSet := newDisjointUnnestTranslator(t)
		if got := trSet.translateGatheredUnnestCluster(translateCtx{unnestBoxLegConjunct: boxConjUnbakeable}, j, u, innerCorr, values.NotNullLong, unnestTrailing).expr; got != nil {
			t.Fatalf("%v box, UNBAKEABLE: must DECLINE to name-model (got %T) — the conjunct merges by name over a positional gather with no per-leg window; gathering malforms", kind, got)
		}
	}

	// INNER-cluster arm — NOT declined by the verdict (even Unbakeable): each
	// leg keeps its own positional window, so a leg conjunct resolves THROUGH
	// the gather. The anti-over-decline sentinel: an over-broad decline of the
	// INNER arm drops the gather optimization silently (the e2e {7,8} can't
	// catch it — name-model also yields {7,8}), so pin the DECISION and that
	// the seed is ORDINAL (AnchoredJoin==false), mirroring the
	// ClusteredBoxSeedsOrdinal pin.
	innerCluster := inner(scan("SRC", "s"), scan("AUX", "x"))
	uInner := rawSRCArrayUnnest(t, tr, "EL", "ORD")
	jInner := logical.NewJoin(innerCluster, uInner, logical.JoinInner, "")
	trInner := newDisjointUnnestTranslator(t)
	got := trInner.translateGatheredUnnestCluster(translateCtx{unnestBoxLegConjunct: boxConjUnbakeable}, jInner, uInner, innerCorr, values.NotNullLong, unnestTrailing).expr
	if got == nil {
		t.Fatal("INNER cluster, UNBAKEABLE: must STILL GATHER (got nil) — the verdict couples only the OUTER-box arm; over-declining the INNER cluster drops the gather optimization")
	}
	if _, ok := got.(*expressions.SelectExpression).GetResultValue().(*values.RecordConstructorValue); !ok {
		t.Fatalf("INNER cluster, UNBAKEABLE: gathered seed must be the ordinal RC, got %T",
			got.(*expressions.SelectExpression).GetResultValue())
	}
}

// gatheredSeedProbeWindows builds the name-COLLISION probe layout directly: leg
// `A` occupies slots [0,4) and carries a column `K` at slot 0, and the seed's
// ELEMENT — a separate field, also spelled `K` — sits at slot 7.
//
// The shape is the whole point of the probe. `A.K` and the element name collide,
// so the two resolution routes a qualified reference can take answer with
// DIFFERENT slots, and a resolver that silently takes the wrong one is
// indistinguishable from a correct one on any layout where the names are
// disjoint. That is why the pin cannot use a simpler cousin: with distinct names
// the element fallback misses and the bug passes.
func gatheredSeedProbeWindows() (map[values.CorrelationIdentifier]values.OrdinalSeedLegWindow, map[string]int) {
	legA := values.NamedCorrelationIdentifier("A")
	windows := map[values.CorrelationIdentifier]values.OrdinalSeedLegWindow{
		legA: {
			Kind:   values.LegKindFlatRun,
			Offset: 0,
			Alias:  legA,
			Typ: &values.RecordType{Fields: []values.Field{
				{Name: "K", FieldType: values.UnknownType, Ordinal: 0},
				{Name: "P", FieldType: values.UnknownType, Ordinal: 1},
				{Name: "Q", FieldType: values.UnknownType, Ordinal: 2},
				{Name: "R", FieldType: values.UnknownType, Ordinal: 3},
			}},
		},
	}
	// The ELEMENT shares the leaf name with leg A's column and lives far from it.
	elementSlots := map[string]int{"K": 7}
	return windows, elementSlots
}

// TestSlotInGatheredSeed_DottedQualifierNeverReadsTheElement pins the resolver's decline: a QUALIFIED
// reference whose qualifier was sliced out of the NAME has no correlation to
// select a leg window with, and must DECLINE rather than fall through to the
// element-first bare namespace.
//
// Before the fix the flat-dotted arm set `qualified = true` with a ZERO
// correlation, so the leg lookup was skipped (it is guarded on
// `!corr.IsZero()`) and the very next arm answered from `elementSlots` — the
// element's slot 7 for a reference that names leg A's column at slot 0. The
// QOV-qualified spelling of the SAME reference answered 0. One column, two
// answers, decided by which spelling the producer happened to emit.
//
// The decline is deliberate and is NOT to be replaced by re-keying the sliced
// qualifier: minting a CorrelationIdentifier out of a column name is the forgery
// RFC-197 removes, and CQ-52 inherits the hole if a text route is reintroduced
// here.
func TestSlotInGatheredSeed_DottedQualifierNeverReadsTheElement(t *testing.T) {
	t.Parallel()
	windows, elementSlots := gatheredSeedProbeWindows()
	legA := values.NamedCorrelationIdentifier("A")

	// The QOV-qualified route: the correlation selects leg A's window, and `K`
	// resolves WITHIN it — slot 0. This is the answer `A.K` means.
	qovSlot, qovOK := slotInGatheredSeed(windows, elementSlots, legA, "K", true)
	if !qovOK || qovSlot != 0 {
		t.Fatalf("QOV-qualified A.K resolved to (%d, %v), want (0, true) — the probe's "+
			"control arm is broken, so its comparison arm proves nothing", qovSlot, qovOK)
	}

	// The flat-dotted route: same reference, no identifier. It must DECLINE.
	dotSlot, dotOK := slotInGatheredSeed(windows, elementSlots, values.CorrelationIdentifier{}, "K", true)
	if dotOK {
		t.Fatalf("flat-dotted A.K resolved to slot %d; it must DECLINE.\n"+
			"  A qualified reference with no correlation cannot select a leg window, and\n"+
			"  falling through hands it to the ELEMENT-first bare namespace: this layout\n"+
			"  answers %d (the element) for a reference naming leg A's column at %d.\n"+
			"  Fix the resolver, NOT this test — and do not fix it by re-keying the\n"+
			"  sliced qualifier: that mints an identifier out of a column name.",
			dotSlot, elementSlots["K"], qovSlot)
	}

	// The BARE route is unchanged and still element-first: this is what the
	// decline must not become.
	bareSlot, bareOK := slotInGatheredSeed(windows, elementSlots, values.CorrelationIdentifier{}, "K", false)
	if !bareOK || bareSlot != 7 {
		t.Fatalf("bare K resolved to (%d, %v), want (7, true) — the decline above must "+
			"fire on the QUALIFIER, not on the absence of a correlation, or it has "+
			"turned off element-first resolution as well", bareSlot, bareOK)
	}
}

// Exact group values are routed solely by their QOV owner. A semantic field
// name containing a dot remains one accessor and cannot be interpreted as a
// qualifier or redirected into the element namespace.
func TestBakeGatheredGroupValue_ExactOwnerWinsOverDottedDisplay(t *testing.T) {
	t.Parallel()
	windows, elementSlots := gatheredSeedProbeWindows()
	// The seed's merged row: 8 slots, so both candidate answers (leg A's K at 0
	// and the element K at 7) are in range and a bake to EITHER succeeds. An
	// out-of-range seed would make the wrong answer fail for the wrong reason.
	mergedFields := make([]values.Field, 8)
	for i := range mergedFields {
		mergedFields[i] = values.Field{Name: fmt.Sprintf("F%d", i), FieldType: values.NotNullLong, Ordinal: i}
	}
	seedQOV := exactTestQOV(t, "SEED", &values.RecordType{Fields: mergedFields})
	legType := &values.RecordType{Fields: []values.Field{
		{Name: "K", Ordinal: 0, FieldType: values.NotNullLong},
		{Name: "A.K", Ordinal: 1, FieldType: values.NotNullLong},
	}}

	qovRef := exactTestField(t, exactTestQOV(t, "A", legType), 0)
	bakedValue, err := bakeGatheredGroupValue(qovRef, windows, elementSlots, seedQOV)
	if err != nil {
		t.Fatalf("bake exact A.K: %v", err)
	}
	bakedQOV := exactTestFieldView(t, bakedValue)
	if got := bakedQOV.Path().Ordinals(); len(got) != 1 || got[0] != 0 {
		t.Fatalf("QOV-qualified A.K baked to path %v, want [0]", got)
	}

	dottedName := exactTestField(t, exactTestQOV(t, "A", legType), 1)
	out, err := bakeGatheredGroupValue(dottedName, windows, elementSlots, seedQOV)
	if err != nil {
		t.Fatalf("bake exact dotted semantic name: %v", err)
	}
	if out != dottedName {
		t.Fatalf("exact field named A.K was reinterpreted: got %v, want original authority unchanged", out)
	}
}

func TestExactGatheredCTEGroupKeyValueUsesUniqueSeedField(t *testing.T) {
	t.Parallel()

	seedType := &values.RecordType{Fields: []values.Field{
		{Name: "AID", FieldType: values.NullableLong, Ordinal: 0},
		{Name: "K", FieldType: values.NullableLong, Ordinal: 1},
		{Name: "ARR", FieldType: values.NewArrayType(true, values.NotNullInt), Ordinal: 2},
		{Name: "BID", FieldType: values.NullableLong, Ordinal: 3},
		{Name: "K", FieldType: values.NullableLong, Ordinal: 4},
		{Name: "X", FieldType: values.NotNullInt, Ordinal: 5},
	}}
	seed := exactTestQOV(t, "q$seed", seedType)
	body := logical.NewScan("A", "A")
	tr := &cascadesTranslator{cteScope: testCTERegistry(map[string]logical.LogicalOperator{"D": body})}
	bake := gatheredSeedBake{seedQOV: seed}

	tests := []struct {
		name     string
		input    logical.LogicalOperator
		key      logical.GroupKey
		bake     gatheredSeedBake
		wantOK   bool
		wantPath int
		wantType values.Type
	}{
		{
			name:  "unique leg field",
			input: logical.NewScan("D", "D"),
			key: logical.GroupKey{
				Display: "AID", Bare: "AID", Segs: []string{"AID"},
			},
			bake: bake, wantOK: true, wantPath: 0, wantType: values.NullableLong,
		},
		{
			name:  "unique element",
			input: logical.NewScan("D", "D"),
			key: logical.GroupKey{
				Display: "X", Bare: "X", Segs: []string{"X"},
			},
			bake: bake, wantOK: true, wantPath: 5, wantType: values.NotNullInt,
		},
		{
			name:  "duplicate stays unresolved",
			input: logical.NewScan("D", "D"),
			key: logical.GroupKey{
				Display: "K", Bare: "K", Segs: []string{"K"},
			},
			bake: bake,
		},
		{
			name:  "missing stays unresolved",
			input: logical.NewScan("D", "D"),
			key: logical.GroupKey{
				Display: "NOPE", Bare: "NOPE", Segs: []string{"NOPE"},
			},
			bake: bake,
		},
		{
			name:  "qualified key stays on semantic path",
			input: logical.NewScan("D", "D"),
			key: logical.GroupKey{
				Display: "D.AID", Bare: "AID", Qualifier: "D", Qualified: true,
				Segs: []string{"D", "AID"},
			},
			bake: bake,
		},
		{
			name:  "nested key path",
			input: logical.NewScan("D", "D"),
			key: logical.GroupKey{
				Display: "AID.CHILD", Bare: "AID", Segs: []string{"AID", "CHILD"},
			},
			bake: bake,
		},
		{
			name:  "structured path disagrees with bare name",
			input: logical.NewScan("D", "D"),
			key: logical.GroupKey{
				Display: "AID", Bare: "AID", Segs: []string{"OTHER"},
			},
			bake: bake,
		},
		{
			name:  "non CTE scan",
			input: logical.NewScan("A", "A"),
			key: logical.GroupKey{
				Display: "AID", Bare: "AID", Segs: []string{"AID"},
			},
			bake: bake,
		},
		{
			name:  "projected input",
			input: logical.NewProject(logical.NewScan("D", "D"), []string{"AID"}, nil),
			key: logical.GroupKey{
				Display: "AID", Bare: "AID", Segs: []string{"AID"},
			},
			bake: bake,
		},
		{
			name:  "no gathered seed",
			input: logical.NewScan("D", "D"),
			key: logical.GroupKey{
				Display: "AID", Bare: "AID", Segs: []string{"AID"},
			},
		},
		{
			name:  "non record seed",
			input: logical.NewScan("D", "D"),
			key: logical.GroupKey{
				Display: "AID", Bare: "AID", Segs: []string{"AID"},
			},
			bake: gatheredSeedBake{seedQOV: exactTestQOV(t, "q$scalar", values.NotNullLong)},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			beforeKey := tc.key
			beforeSegments := append([]string(nil), tc.key.Segs...)
			got, ok, err := tr.exactGatheredCTEGroupKeyValue(tc.input, tc.key, tc.bake)
			if err != nil {
				t.Fatalf("resolve key: %v", err)
			}
			if tc.key.Value != beforeKey.Value || tc.key.Display != beforeKey.Display ||
				tc.key.Bare != beforeKey.Bare || tc.key.Qualifier != beforeKey.Qualifier ||
				tc.key.Qualified != beforeKey.Qualified || !slices.Equal(tc.key.Segs, beforeSegments) {
				t.Fatalf("source group key mutated: before=%+v after=%+v", beforeKey, tc.key)
			}
			if tr.cteScope.Lookup("D").Body() != body {
				t.Fatal("CTE source registration mutated")
			}
			if ok != tc.wantOK {
				t.Fatalf("resolved = (%v, %v), want ok=%v", got, ok, tc.wantOK)
			}
			if !tc.wantOK {
				if got != nil {
					t.Fatalf("declined key returned %v, want nil", got)
				}
				return
			}
			field := exactTestFieldView(t, got)
			if ordinals := field.Path().Ordinals(); len(ordinals) != 1 || ordinals[0] != tc.wantPath {
				t.Fatalf("resolved path = %v, want [%d]", ordinals, tc.wantPath)
			}
			owner, ownerOK := values.AsQuantifiedObjectValue(field.ChildValue())
			if !ownerOK || owner != seed {
				t.Fatalf("resolved owner = %v, want exact gathered seed %v", field.ChildValue(), seed)
			}
			if field.ResultType() == nil || !field.ResultType().Equals(tc.wantType) {
				t.Fatalf("resolved type = %v, want %v", field.ResultType(), tc.wantType)
			}
		})
	}
}

func mustGatherTestConstruct[T any](t testing.TB, value T, err error) T {
	t.Helper()
	if err != nil {
		t.Fatalf("construct gathered CTE fixture: %v", err)
	}
	return value
}

func projectedCTEOutputGroupKeyFixture(
	t *testing.T,
	shape string,
	outputNames []string,
	sourceOrdinals []int,
) (*cascadesTranslator, *logical.LogicalScan, gatheredSeedBake) {
	t.Helper()
	if len(outputNames) != len(sourceOrdinals) {
		t.Fatalf("fixture output names = %d, source ordinals = %d", len(outputNames), len(sourceOrdinals))
	}

	tr := newDisjointUnnestTranslator(t)
	j, u := gatheredFixture(t, tr, "EL", "ORD")
	gathered := tr.translateGatheredUnnestCluster(
		translateCtx{underAggregate: true},
		j, u, values.NamedCorrelationIdentifier("EL"), values.NotNullLong, unnestTrailing).expr
	if gathered == nil {
		t.Fatal("fixture gathered seed declined")
	}

	project := func(input expressions.RelationalExpression, alias string) *expressions.SelectExpression {
		inputQ := expressions.NamedForEachQuantifier(
			values.NamedCorrelationIdentifier(alias), expressions.InitialOf(input))
		inputRow, inputErr := inputQ.RequireFlowedObjectValue()
		inputRow = mustGatherTestConstruct(t, inputRow, inputErr)
		projected := make([]values.Value, len(sourceOrdinals))
		for i, ordinal := range sourceOrdinals {
			resolved, resolveErr := values.ResolveFieldOrdinals(inputRow, []int{ordinal})
			projected[i] = mustGatherTestConstruct(t, resolved, resolveErr)
		}
		row, rowErr := values.ProjectionResultValueForOutputSchema(projected, nil, outputNames)
		row = mustGatherTestConstruct(t, row, rowErr)
		block, blockErr := expressions.NewSelectExpression(row, []expressions.Quantifier{inputQ}, nil)
		return mustGatherTestConstruct(t, block, blockErr)
	}

	var output expressions.RelationalExpression
	switch shape {
	case "reorder":
		output = project(gathered, "REORDER_INPUT")
	case "sort-limit":
		sortInputQ := expressions.NamedForEachQuantifier(
			values.NamedCorrelationIdentifier("SORT_INPUT"), expressions.InitialOf(gathered))
		sortInput, sortInputErr := sortInputQ.RequireFlowedObjectValue()
		sortInput = mustGatherTestConstruct(t, sortInput, sortInputErr)
		sortKey, sortKeyErr := values.ResolveFieldOrdinals(sortInput, []int{sourceOrdinals[0]})
		sortKey = mustGatherTestConstruct(t, sortKey, sortKeyErr)
		sortExpr, sortErr := expressions.NewLogicalSortExpression(
			[]expressions.SortKey{{Value: sortKey}}, sortInputQ)
		sortExpr = mustGatherTestConstruct(t, sortExpr, sortErr)
		projection := project(sortExpr, "PROJECT_INPUT")
		limitQ := expressions.NamedForEachQuantifier(
			values.NamedCorrelationIdentifier("LIMIT_INPUT"), expressions.InitialOf(projection))
		limitExpr, limitErr := expressions.NewLogicalLimitExpression(100, 0, limitQ)
		output = mustGatherTestConstruct(t, limitExpr, limitErr)
	case "union":
		left := project(gathered, "LEFT_PROJECT_INPUT")
		right := project(gathered, "RIGHT_PROJECT_INPUT")
		unionExpr, unionErr := expressions.NewLogicalUnionExpression([]expressions.Quantifier{
			expressions.NamedForEachQuantifier(values.NamedCorrelationIdentifier("LEFT_UNION"), expressions.InitialOf(left)),
			expressions.NamedForEachQuantifier(values.NamedCorrelationIdentifier("RIGHT_UNION"), expressions.InitialOf(right)),
		})
		output = mustGatherTestConstruct(t, unionExpr, unionErr)
	default:
		t.Fatalf("unknown projected CTE fixture shape %q", shape)
	}

	input := logical.NewScan("D", "D")
	tr.cteScope = tr.cteScope.With(testCTEProducer("D", logical.NewScan("SRC", "S")))
	return tr, input, gatheredSeedBake{
		quant: expressions.NamedForEachQuantifier(
			values.NamedCorrelationIdentifier("D"), expressions.InitialOf(output)),
	}
}

func TestExactProjectedCTEOutputGroupKeyValueUsesExactOutputRow(t *testing.T) {
	t.Parallel()

	positives := []struct {
		name           string
		shape          string
		outputNames    []string
		sourceOrdinals []int
		wantOrdinal    int
	}{
		{
			name: "reordered projection", shape: "reorder",
			outputNames: []string{"BID", "AID", "K"}, sourceOrdinals: []int{2, 3, 0}, wantOrdinal: 1,
		},
		{
			name: "sort limit over projection", shape: "sort-limit",
			outputNames: []string{"AID"}, sourceOrdinals: []int{3}, wantOrdinal: 0,
		},
		{
			name: "union of projections", shape: "union",
			outputNames: []string{"AID"}, sourceOrdinals: []int{3}, wantOrdinal: 0,
		},
	}
	for _, tc := range positives {
		t.Run(tc.name, func(t *testing.T) {
			tr, input, bake := projectedCTEOutputGroupKeyFixture(
				t, tc.shape, tc.outputNames, tc.sourceOrdinals)
			key := logical.GroupKey{Display: "AID", Bare: "AID", Segs: []string{"AID"}}
			beforeSegments := slices.Clone(key.Segs)
			beforeRef := bake.quant.GetRangesOver()
			beforeExpr := beforeRef.Get()
			beforeBody := tr.cteScope.Lookup("D").Body()

			got, ok, err := tr.exactProjectedCTEOutputGroupKeyValue(input, key, bake)
			if err != nil {
				t.Fatalf("resolve projected CTE output key: %v", err)
			}
			if !ok {
				t.Fatal("exact projected CTE output key was not resolved")
			}
			field := exactTestFieldView(t, got)
			if ordinals := field.Path().Ordinals(); len(ordinals) != 1 || ordinals[0] != tc.wantOrdinal {
				t.Fatalf("resolved path = %v, want [%d]", ordinals, tc.wantOrdinal)
			}
			owner, ownerOK := values.AsQuantifiedObjectValue(field.ChildValue())
			wantOwner, wantOwnerErr := bake.quant.RequireFlowedObjectValue()
			wantOwner = mustGatherTestConstruct(t, wantOwner, wantOwnerErr)
			if !ownerOK || owner.Correlation() != wantOwner.Correlation() ||
				owner.FlowedType() == nil || !owner.FlowedType().Equals(wantOwner.FlowedType()) {
				t.Fatalf("resolved owner = %v, want exact aggregate input owner %v", field.ChildValue(), wantOwner)
			}
			if field.ResultType() == nil || !field.ResultType().Equals(values.NullableLong) {
				t.Fatalf("resolved type = %v, want nullable LONG", field.ResultType())
			}
			if key.Value != nil || key.Display != "AID" || key.Bare != "AID" ||
				key.Qualified || !slices.Equal(key.Segs, beforeSegments) {
				t.Fatalf("source key mutated: %+v", key)
			}
			if bake.quant.GetRangesOver() != beforeRef || beforeRef.Get() != beforeExpr || tr.cteScope.Lookup("D").Body() != beforeBody {
				t.Fatal("source CTE/output expression graph was mutated")
			}
		})
	}
}

func TestExactProjectedCTEOutputGroupKeyValueDeclinesOutsideExactContract(t *testing.T) {
	t.Parallel()

	base := func(t *testing.T) (*cascadesTranslator, *logical.LogicalScan, gatheredSeedBake) {
		return projectedCTEOutputGroupKeyFixture(t, "reorder", []string{"BID", "AID", "K"}, []int{2, 3, 0})
	}
	tests := []struct {
		name   string
		mutate func(*testing.T, *cascadesTranslator, **logical.LogicalScan, *logical.GroupKey, *gatheredSeedBake)
	}{
		{
			name: "duplicate output name",
			mutate: func(t *testing.T, _ *cascadesTranslator, _ **logical.LogicalScan, _ *logical.GroupKey, bake *gatheredSeedBake) {
				inputQ := expressions.NamedForEachQuantifier(
					values.NamedCorrelationIdentifier("DUP_INPUT"), bake.quant.GetRangesOver())
				inputRow, inputErr := inputQ.RequireFlowedObjectValue()
				inputRow = mustGatherTestConstruct(t, inputRow, inputErr)
				first, firstErr := values.ResolveFieldOrdinals(inputRow, []int{1})
				first = mustGatherTestConstruct(t, first, firstErr)
				duplicate := values.NewRawRecordConstructorValue(
					values.RecordConstructorField{Name: "AID", Value: first},
					values.RecordConstructorField{Name: "AID", Value: first},
				)
				selectExpr, selectErr := expressions.NewSelectExpressionWithAliases(
					duplicate, []expressions.Quantifier{inputQ}, nil, []string{"DUP_INPUT"})
				selectExpr = mustGatherTestConstruct(t, selectExpr, selectErr)
				bake.quant = expressions.NamedForEachQuantifier(
					values.NamedCorrelationIdentifier("D"), expressions.InitialOf(selectExpr))
			},
		},
		{
			name: "missing output name",
			mutate: func(t *testing.T, tr *cascadesTranslator, input **logical.LogicalScan, _ *logical.GroupKey, bake *gatheredSeedBake) {
				missingTr, missingInput, missingBake := projectedCTEOutputGroupKeyFixture(
					t, "reorder", []string{"BID", "K"}, []int{2, 0})
				*tr, *input, *bake = *missingTr, missingInput, missingBake
			},
		},
		{
			name: "nested key path",
			mutate: func(_ *testing.T, _ *cascadesTranslator, _ **logical.LogicalScan, key *logical.GroupKey, _ *gatheredSeedBake) {
				*key = logical.GroupKey{
					Display: "N.AID", Bare: "AID", Qualifier: "N", Qualified: true, Segs: []string{"N", "AID"},
				}
			},
		},
		{
			name: "foreign output owner",
			mutate: func(_ *testing.T, _ *cascadesTranslator, _ **logical.LogicalScan, _ *logical.GroupKey, bake *gatheredSeedBake) {
				bake.quant = expressions.NamedForEachQuantifier(
					values.NamedCorrelationIdentifier("FOREIGN"), bake.quant.GetRangesOver())
			},
		},
		{
			name: "non CTE scan",
			mutate: func(_ *testing.T, _ *cascadesTranslator, input **logical.LogicalScan, _ *logical.GroupKey, bake *gatheredSeedBake) {
				*input = logical.NewScan("NOT_CTE", "NOT_CTE")
				bake.quant = expressions.NamedForEachQuantifier(
					values.NamedCorrelationIdentifier("NOT_CTE"), bake.quant.GetRangesOver())
			},
		},
		{
			name: "already resolved key",
			mutate: func(t *testing.T, _ *cascadesTranslator, _ **logical.LogicalScan, key *logical.GroupKey, _ *gatheredSeedBake) {
				key.Value = exactTestNamedField(t, "EXISTING", "AID", values.NullableLong)
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			tr, input, bake := base(t)
			key := logical.GroupKey{Display: "AID", Bare: "AID", Segs: []string{"AID"}}
			tc.mutate(t, tr, &input, &key, &bake)
			beforeKey := key
			beforeSegments := slices.Clone(key.Segs)
			beforeRef := bake.quant.GetRangesOver()
			beforeExpr := beforeRef.Get()
			beforeScopeLen := len(tr.cteScope.Names())
			beforeCTEBody := tr.cteScope.Lookup("D").Body()

			got, ok, err := tr.exactProjectedCTEOutputGroupKeyValue(input, key, bake)
			if err != nil {
				t.Fatalf("decline returned error: %v", err)
			}
			if ok || got != nil {
				t.Fatalf("resolved outside exact contract: (%v, %v)", got, ok)
			}
			if key.Value != beforeKey.Value || key.Display != beforeKey.Display ||
				key.Bare != beforeKey.Bare || key.Qualifier != beforeKey.Qualifier ||
				key.Qualified != beforeKey.Qualified || !slices.Equal(key.Segs, beforeSegments) {
				t.Fatalf("source key mutated: before=%+v after=%+v", beforeKey, key)
			}
			if bake.quant.GetRangesOver() != beforeRef || beforeRef.Get() != beforeExpr ||
				len(tr.cteScope.Names()) != beforeScopeLen || tr.cteScope.Lookup("D").Body() != beforeCTEBody {
				t.Fatal("source output expression or CTE scope was mutated")
			}
		})
	}
}
