package query

// White-box pins for the chained-spine ordinal boundary.
//
// The ordinal-vs-name-model choice is INVISIBLE at the SQL level for chained
// unnests: plans, rows, result-column labels, and Datum keys are
// identical between the two models, and even the outer-filter scan SARG is
// model-independent (the ⊆-outerLegs lazy path precedes the seed-form fork in
// rebaseChainedOuterLegPredicate). So — exactly like unnest_seed_test.go
// — these pins assert the SEED FORM directly off translateChainedUnnestJoin's
// result: an admitted spine's select carries a raw (non-AnchoredJoin) ordinal RC;
// a declined shape is a loud translate error (there is no remaining
// name-model fallback). Feature-off
// control: with chainedSpineWalk's admission narrowed back to depth-2 (or its
// ownership law to linear-only), the linear 3/4-link and fork ordinal pins here
// FAIL respectively — verified at each introduction; these are discriminating
// by construction, unlike a rows/EXPLAIN cert.
//
// The FDB integration tests (chained_unnest_3link_filtered_ordinal_fdb_test.go
// and its siblings) stay the rows+correctness pins; THESE pin the boundary.

import (
	"strings"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/types/descriptorpb"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/pkg/recordlayer"
)

// newChainedSpineTranslator builds a translator over a catalog with the nested
// array shapes the chained-spine pins need: T4 mirrors the FDB certs' schema
// (SARR: ELEM{SUB[], K, SUBSTRUCT: ELEM2{DEEP[], LEAF}} + a shadow scalar SUB),
// and T carries a 4-level nesting (A: AElem{B: BElem{C: CElem{V[], LEAF}}}).
func newChainedSpineTranslator(t *testing.T) *cascadesTranslator {
	t.Helper()
	rep := descriptorpb.FieldDescriptorProto_LABEL_REPEATED.Enum()
	opt := descriptorpb.FieldDescriptorProto_LABEL_OPTIONAL.Enum()
	i32 := descriptorpb.FieldDescriptorProto_TYPE_INT32.Enum()
	i64 := descriptorpb.FieldDescriptorProto_TYPE_INT64.Enum()
	msg := descriptorpb.FieldDescriptorProto_TYPE_MESSAGE.Enum()
	pkg := "fdb.test.spine2d"
	tn := func(name string) *string { return proto.String("." + pkg + "." + name) }
	fdp := &descriptorpb.FileDescriptorProto{
		Name:    proto.String("spine2d_test.proto"),
		Package: proto.String(pkg),
		Syntax:  proto.String("proto2"),
		MessageType: []*descriptorpb.DescriptorProto{
			{Name: proto.String("ELEM2"), Field: []*descriptorpb.FieldDescriptorProto{
				{Name: proto.String("DEEP"), Number: proto.Int32(1), Label: rep, Type: i32},
				{Name: proto.String("LEAF"), Number: proto.Int32(2), Label: opt, Type: i64},
			}},
			{Name: proto.String("ELEM"), Field: []*descriptorpb.FieldDescriptorProto{
				{Name: proto.String("SUB"), Number: proto.Int32(1), Label: rep, Type: i32},
				{Name: proto.String("K"), Number: proto.Int32(2), Label: opt, Type: i64},
				{Name: proto.String("SUBSTRUCT"), Number: proto.Int32(3), Label: rep, Type: msg, TypeName: tn("ELEM2")},
			}},
			{Name: proto.String("T4"), Field: []*descriptorpb.FieldDescriptorProto{
				{Name: proto.String("ID"), Number: proto.Int32(1), Label: opt, Type: i64},
				{Name: proto.String("SARR"), Number: proto.Int32(2), Label: rep, Type: msg, TypeName: tn("ELEM")},
				{Name: proto.String("SUB"), Number: proto.Int32(3), Label: opt, Type: i64},
			}},
			{Name: proto.String("CElem"), Field: []*descriptorpb.FieldDescriptorProto{
				{Name: proto.String("V"), Number: proto.Int32(1), Label: rep, Type: i32},
				{Name: proto.String("LEAF"), Number: proto.Int32(2), Label: opt, Type: i64},
			}},
			{Name: proto.String("BElem"), Field: []*descriptorpb.FieldDescriptorProto{
				{Name: proto.String("C"), Number: proto.Int32(1), Label: rep, Type: msg, TypeName: tn("CElem")},
			}},
			{Name: proto.String("AElem"), Field: []*descriptorpb.FieldDescriptorProto{
				{Name: proto.String("B"), Number: proto.Int32(1), Label: rep, Type: msg, TypeName: tn("BElem")},
			}},
			{Name: proto.String("T"), Field: []*descriptorpb.FieldDescriptorProto{
				{Name: proto.String("ID"), Number: proto.Int32(1), Label: opt, Type: i64},
				{Name: proto.String("A"), Number: proto.Int32(2), Label: rep, Type: msg, TypeName: tn("AElem")},
			}},
			{Name: proto.String("RecordTypeUnion"), Field: []*descriptorpb.FieldDescriptorProto{
				{Name: proto.String("_T4"), Number: proto.Int32(1), Label: opt, Type: msg, TypeName: tn("T4")},
				{Name: proto.String("_T"), Number: proto.Int32(2), Label: opt, Type: msg, TypeName: tn("T")},
			}},
		},
	}
	fd, err := protodesc.NewFile(fdp, nil)
	if err != nil {
		t.Fatalf("NewFile: %v", err)
	}
	builder := recordlayer.NewRecordMetaDataBuilder().SetRecords(fd)
	builder.GetRecordType("T4").SetPrimaryKey(recordlayer.Field("ID"))
	builder.GetRecordType("T").SetPrimaryKey(recordlayer.Field("ID"))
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

// link appends one lateral-unnest link to a spine.
func link(t testing.TB, left logical.LogicalOperator, owner, field, alias string) (*logical.LogicalJoin, *logical.LogicalUnnest) {
	t.Helper()
	elem2 := &values.RecordType{Fields: []values.Field{
		{Name: "DEEP", Ordinal: 0, FieldType: values.NewArrayType(false, values.NotNullInt)},
		{Name: "LEAF", Ordinal: 1, FieldType: values.NullableLong},
	}}
	elem := &values.RecordType{Fields: []values.Field{
		{Name: "SUB", Ordinal: 0, FieldType: values.NewArrayType(false, values.NotNullInt)},
		{Name: "K", Ordinal: 1, FieldType: values.NullableLong},
		{Name: "SUBSTRUCT", Ordinal: 2, FieldType: values.NewArrayType(false, elem2)},
	}}
	cElem := &values.RecordType{Fields: []values.Field{{Name: "V", Ordinal: 0, FieldType: values.NewArrayType(false, values.NotNullInt)}, {Name: "LEAF", Ordinal: 1, FieldType: values.NullableLong}}}
	bElem := &values.RecordType{Fields: []values.Field{{Name: "C", Ordinal: 0, FieldType: values.NewArrayType(false, cElem)}}}
	aElem := &values.RecordType{Fields: []values.Field{{Name: "B", Ordinal: 0, FieldType: values.NewArrayType(false, bElem)}}}
	t4 := &values.RecordType{Fields: []values.Field{{Name: "ID", Ordinal: 0, FieldType: values.NullableLong}, {Name: "SARR", Ordinal: 1, FieldType: values.NewArrayType(false, elem)}, {Name: "SUB", Ordinal: 2, FieldType: values.NullableLong}}}
	tRow := &values.RecordType{Fields: []values.Field{{Name: "ID", Ordinal: 0, FieldType: values.NullableLong}, {Name: "A", Ordinal: 1, FieldType: values.NewArrayType(false, aElem)}}}

	layout := t4
	ordinal := 1
	switch field {
	case "SUB":
		layout, ordinal = elem, 0
	case "SUBSTRUCT":
		layout, ordinal = elem, 2
	case "DEEP":
		layout, ordinal = elem2, 0
	case "A":
		layout, ordinal = tRow, 1
	case "B":
		layout, ordinal = aElem, 0
	case "C":
		layout, ordinal = bElem, 0
	case "V":
		layout, ordinal = cElem, 0
	}
	if field == "SARR" && (owner == "A" || owner == "B") {
		layout = rawNullSuppliedLayout(layout)
	}
	u, _ := rawBoundUnnest(t, []string{owner, field}, alias, "", strings.ToUpper(owner), layout, ordinal)
	return inner(left, u), u
}

// seedForm drives the REAL chained dispatch and classifies the resulting
// select's seed: "ordinal" (an RC seed — the sole surviving form since the
// name-model producer's deletion) or "nil" (no select —
// loud error, the correct-or-loud floor for every declined shape).
func seedForm(t *testing.T, tr *cascadesTranslator, tc translateCtx, j *logical.LogicalJoin, u *logical.LogicalUnnest) string {
	t.Helper()
	sel := tr.translateChainedUnnestJoin(tc, j, u, false)
	if sel == nil {
		return "nil"
	}
	rv, ok := sel.(interface{ GetResultValue() values.Value })
	if !ok {
		t.Fatalf("select %T has no GetResultValue", sel)
	}
	if _, ok := rv.GetResultValue().(*values.RecordConstructorValue); !ok {
		t.Fatalf("result value is %T, want *RecordConstructorValue", rv.GetResultValue())
	}
	return "ordinal"
}

// TestChainedSpineSeedForm pins the seed-form boundary:
// LINEAR spines ordinalize at ANY depth, filtered or not; forks,
// box bases, and malformed links decline with a loud error. Each case
// names the boundary condition it pins.
func TestChainedSpineSeedForm(t *testing.T) {
	t.Parallel()

	// Spine builders (fresh trees per case — the translator mutates nothing,
	// but sharing nodes across subtests invites accidental coupling).
	linear3 := func() (*logical.LogicalJoin, *logical.LogicalUnnest) {
		l1, _ := link(t, scan("T4", "T4"), "T4", "SARR", "X")
		l2, _ := link(t, l1, "X", "SUBSTRUCT", "Y")
		return link(t, l2, "Y", "DEEP", "Z")
	}
	linear4 := func() (*logical.LogicalJoin, *logical.LogicalUnnest) {
		l1, _ := link(t, scan("T", "T"), "T", "A", "a")
		l2, _ := link(t, l1, "a", "B", "b")
		l3, _ := link(t, l2, "b", "C", "c")
		return link(t, l3, "c", "V", "v")
	}
	linear2 := func() (*logical.LogicalJoin, *logical.LogicalUnnest) {
		l1, _ := link(t, scan("T4", "T4"), "T4", "SARR", "X")
		return link(t, l1, "X", "SUB", "Y")
	}
	topFork := func() (*logical.LogicalJoin, *logical.LogicalUnnest) {
		// W's owner is X, TWO links back (not the preceding Y): a shape that a
		// simpler owner-resolution would malform-plan (ordinal -1) and would be
		// SILENTLY WRONG with colliding field names.
		l1, _ := link(t, scan("T4", "T4"), "T4", "SARR", "X")
		l2, _ := link(t, l1, "X", "SUBSTRUCT", "Y")
		return link(t, l2, "X", "SUB", "W")
	}
	midFork := func() (*logical.LogicalJoin, *logical.LogicalUnnest) {
		// The fork sits ONE level below the dispatching link: Z↔Y2 is linear,
		// but Y2's owner X is not the preceding Y — a walk over firstBase alone
		// (skipping firstUnnest) would admit it.
		l1, _ := link(t, scan("T4", "T4"), "T4", "SARR", "X")
		l2, _ := link(t, l1, "X", "SUBSTRUCT", "Y")
		l3, _ := link(t, l2, "X", "SUBSTRUCT", "Y2")
		return link(t, l3, "Y2", "DEEP", "Z")
	}
	twinFork := func() (*logical.LogicalJoin, *logical.LogicalUnnest) {
		// TWO iterations of the SAME array (X, X2), the sub-unnest owned by the
		// FIRST: mis-rooting at X2's element would read the SAME-NAMED SUB off
		// the wrong iteration variable — the silent-wrong-rows variant.
		l1, _ := link(t, scan("T4", "T4"), "T4", "SARR", "X")
		l2, _ := link(t, l1, "T4", "SARR", "X2")
		return link(t, l2, "X", "SUB", "Y")
	}
	boxBase3 := func() (*logical.LogicalJoin, *logical.LogicalUnnest) {
		box := inner(scan("T4", "T4"), scan("T4", "T4C"))
		l1, _ := link(t, box, "T4", "SARR", "X")
		l2, _ := link(t, l1, "X", "SUBSTRUCT", "Y")
		return link(t, l2, "Y", "DEEP", "Z")
	}
	oneSegMid := func() (*logical.LogicalJoin, *logical.LogicalUnnest) {
		// A malformed 1-segment unnest mid-spine (constructible via the
		// AT-source parser path) — the mid-spine Segments<2 check.
		l1 := inner(scan("T4", "T4"), &logical.LogicalUnnest{Segments: []string{"SARR"}, Alias: "X"})
		l2, _ := link(t, l1, "X", "SUBSTRUCT", "Y")
		return link(t, l2, "Y", "DEEP", "Z")
	}
	fullBoxBottom := func() (*logical.LogicalJoin, *logical.LogicalUnnest) {
		// The spine bottoms in a FULL OUTER box — clusterArity==1, so ADMITTED
		// (FULL is merge-opaque), but IMPURE: under a box-leg WHERE the arm must
		// stay active and decline the WHOLE chain loudly, coherently
		// with the first link's own gate (which sees pureSpine=false). An
		// incoherent split — an ordinal chained link over a name-keyed first
		// link — would read a name-keyed row positionally: silent wrong rows.
		fullBox := logical.NewJoin(scan("T4", "A"), scan("T4", "B"), logical.JoinFull, "")
		l1, _ := link(t, fullBox, "A", "SARR", "X")
		return link(t, l1, "X", "SUB", "Y")
	}
	nestedBoxBottom := func() (*logical.LogicalJoin, *logical.LogicalUnnest) {
		// The spine bottoms in a NESTED outer box — `(A LEFT B) FULL C` — which
		// is clusterArity==1 (FULL is merge-opaque) and walk-ADMITTED, but does
		// NOT gate fresh (legExposesBuriedOuterBox excludes a nested outer-box
		// leg), so boxOuterBuildsPositional is FALSE. Without the guard, the chained
		// seed ordinalized over it — and adversarial rows-probes showed the
		// tower COHERENTLY positional (the cleared-enclosure first-link translate
		// ordinalizes too) with CORRECT rows. The
		// guard still declines the WHOLE chain loudly: the tower is
		// UNVALIDATED (zero e2e coverage; excluded from the box paths' verified
		// surface), so its correctness must be a pinned law, not an accident of
		// an unvalidated code path.
		innerLeft := logical.NewJoin(scan("T4", "A"), scan("T4", "B"), logical.JoinLeft, "")
		nested := logical.NewJoin(innerLeft, scan("T4", "C"), logical.JoinFull, "")
		l1, _ := link(t, nested, "A", "SARR", "X")
		return link(t, l1, "X", "SUB", "Y")
	}
	forkOverFullBox := func() (*logical.LogicalJoin, *logical.LogicalUnnest) {
		// The FORK admission composing with the impure bottom — the coupling
		// obligation: fork admission must NOT bypass the box-leg-conjunct arm.
		// Unfiltered: ordinal (admitted, fork owner-resolves). Filtered
		// (box-leg WHERE): the WHOLE chain declines loudly via the arm,
		// exactly as the linear FULL-box-bottom spine does.
		fullBox := logical.NewJoin(scan("T4", "A"), scan("T4", "B"), logical.JoinFull, "")
		l1, _ := link(t, fullBox, "A", "SARR", "X")
		l2, _ := link(t, l1, "X", "SUBSTRUCT", "Y")
		return link(t, l2, "X", "SUB", "W")
	}
	linear3AtMid := func() (*logical.LogicalJoin, *logical.LogicalUnnest) {
		// AT-ordinality on the MID link (AS+AT): the linearity walk keys on the
		// AS alias; the AT column rides the leg columns without disturbing
		// elementRootIdx.
		l1, _ := link(t, scan("T4", "T4"), "T4", "SARR", "X")
		elem := rawProtoRowLayout(t, newChainedSpineTranslator(t).md, "T4").Fields[1].FieldType.(*values.ArrayType).ElementType.(*values.RecordType)
		u2, _ := rawBoundUnnest(t, []string{"X", "SUBSTRUCT"}, "Y", "P", "X", elem, 2)
		l2 := inner(l1, u2)
		elem2 := elem.Fields[2].FieldType.(*values.ArrayType).ElementType.(*values.RecordType)
		u3, _ := rawBoundPriorElementUnnest(t, "Y", "P", elem2, []string{"Y", "DEEP"}, "Z", "", 0)
		return inner(l2, u3), u3
	}

	cases := []struct {
		name     string
		build    func() (*logical.LogicalJoin, *logical.LogicalUnnest)
		filtered bool   // simulate the WHERE-merge context (outer-ref conjunct present)
		want     string // seed form
		wantErr  string // required translateErr substring when want == "nil"
	}{
		// linear spines ordinalize at any depth.
		{"linear2_unfiltered", linear2, false, "ordinal", ""},
		{"linear3_unfiltered", linear3, false, "ordinal", ""},
		{"linear4_unfiltered", linear4, false, "ordinal", ""},
		// The box-leg-conjunct decline arm is scoped
		// to BOX bases, so a FILTERED spine still ordinalizes: an earlier,
		// looser implementation would have wrongly kept these three on the
		// name-model path — this is the pin that would have caught it.
		{"linear2_filtered", linear2, true, "ordinal", ""},
		{"linear3_filtered", linear3, true, "ordinal", ""},
		{"linear4_filtered", linear4, true, "ordinal", ""},
		// FORKS ORDINALIZE: the collection roots at the OWNER
		// link element slot, so the mis-root class (loud ordinal -1 on disjoint
		// names, SILENT wrong rows on colliding ones) is closed by correct
		// rooting; a colliding-schema FDB integration test pins the rows.
		{"top_fork_unfiltered", topFork, false, "ordinal", ""},
		{"top_fork_filtered", topFork, true, "ordinal", ""},
		{"mid_spine_fork", midFork, false, "ordinal", ""},
		// Box base ORDINALIZES (the straddle crux): a multi-source INNER box
		// bottom is admitted (bottomInnerBox — its per-leg windows compose into
		// the chained merged row, the first link over it ordinalizes via the
		// gathered path). Its bottom is treated like a pure spine for the
		// box-leg-conjunct arm: a FILTERED straddle bakes POSITIONALLY over the
		// box's leg window (rebaseChainedOuterLegPredicate), so both unfiltered
		// and filtered ordinalize.
		{"box_base_unfiltered", boxBase3, false, "ordinal", ""},
		{"box_base_filtered", boxBase3, true, "ordinal", ""},
		// The FULL-box-bottom spine: ADMITTED (clusterArity==1 — FULL is
		// merge-opaque) so it ordinalizes UNFILTERED; under a box-leg WHERE the
		// ordinal seed declines and LOUD-REJECTS the whole
		// chain (Java rejects FULL OUTER JOIN at the grammar level, so a
		// FULL-box straddle is unsupported).
		{"full_box_bottom_unfiltered", fullBoxBottom, false, "ordinal", ""},
		{"full_box_bottom_filtered", fullBoxBottom, true, "nil", "FULL OUTER JOIN"},
		// The COUPLING pin: fork admission × impure bottom — unfiltered ordinalizes,
		// filtered rejects (same FULL-box straddle rejection).
		{"fork_over_full_box_unfiltered", forkOverFullBox, false, "ordinal", ""},
		{"fork_over_full_box_filtered", forkOverFullBox, true, "nil", "FULL OUTER JOIN"},
		// Nested outer box `(A LEFT B) FULL C`: the ordinal seed declines
		// (boxOuterBuildsPositional false) even UNFILTERED, and the spine bottoms in
		// a FULL box → LOUD-REJECTS both (the outer-box chained straddle is
		// unsupported; TODO.md tracks ordinalizing it).
		{"nested_box_bottom_unfiltered", nestedBoxBottom, false, "nil", "FULL OUTER JOIN"},
		{"nested_box_bottom_filtered", nestedBoxBottom, true, "nil", "FULL OUTER JOIN"},
		// AT-ordinality on the mid link: linear, ordinalizes; the walk keys on
		// the AS alias and the AT column rides the leg without moving the
		// element slot.
		{"linear3_at_mid_unfiltered", linear3AtMid, false, "ordinal", ""},
		{"linear3_at_mid_filtered", linear3AtMid, true, "ordinal", ""},
		// TWO iterations of the SAME table-rooted array, the sub-unnest owned by
		// the FIRST. The second iteration is a sibling link owned by the bottom
		// table (Java: one more ForEach quantifier), and the ownership law
		// resolves Y's owner by correlation identity, so the collection roots at
		// X's element slot, never at the same-named X2. The rows are measured
		// against Java in conformance/ws_f_join_unnest_conformance_test.go
		// (`q, q.bs AS x, q.bs AS x2, x.tags AS y`), where a mis-root would
		// pair y with the wrong iteration.
		{"twin_fork_same_array", twinFork, false, "ordinal", ""},
		// A malformed 1-segment link mid-spine dies LOUDLY in chained
		// classification (chainedOwnerElementMessage requires 2 segments) before
		// the gate ever runs — the walk's own Segments<2 check is defense in
		// depth behind that, pinned directly in the walk test below
		// (one_segment_mid_spine expects admitted=false).
		{"one_segment_mid_spine", oneSegMid, false, "nil", "inadmissible spine"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tr := newChainedSpineTranslator(t)
			ctx := translateCtx{unnestBoxLegConjunct: boxConjNone}
			if tc.filtered {
				ctx.unnestBoxLegConjunct = boxConjUnbakeable
			}
			j, u := tc.build()
			if got := seedForm(t, tr, ctx, j, u); got != tc.want {
				t.Fatalf("seed form = %s, want %s (translateErr: %v)", got, tc.want, tr.translateErr)
			}
			if tc.wantErr == "" {
				return
			}
			// A "nil" case must be LOUD (correct-or-loud): the translate error
			// names the upstream rejection, never a silent no-plan.
			if tr.translateErr == nil || !strings.Contains(tr.translateErr.Error(), tc.wantErr) {
				t.Fatalf("translateErr = %v, want substring %q", tr.translateErr, tc.wantErr)
			}
		})
	}
}

// TestChainedSpineWalk pins the gate walk itself — the peel's
// (admitted, pureSpine) verdict + link count per structural shape, independent
// of seed building.
func TestChainedSpineWalk(t *testing.T) {
	t.Parallel()
	tr := newChainedSpineTranslator(t)

	l1, _ := link(t, scan("T4", "T4"), "T4", "SARR", "X")
	l2, _ := link(t, l1, "X", "SUBSTRUCT", "Y")
	l3, _ := link(t, l2, "Y", "DEEP", "Z")
	// A TABLE-owned mid-spine link (X2's owner is T4, the spine's single-source
	// bottom — a sibling of X): owned by the bottom's own row, it is admitted,
	// its collection rooting at the bottom's window.
	forkL2, _ := link(t, l1, "T4", "SARR", "X2")
	forkAtY, _ := link(t, forkL2, "X", "SUB", "Y")
	// A GENUINE fork spine: Y and Y2 both owned by X, Z owned by Y2 — every
	// above-first owner resolves to exactly one deeper link → ADMITTED; the
	// collection roots at the OWNER's element
	// slot via chainedOwnerElementSlot, so the mis-root class a simpler
	// linear-only rule would have to reject is closed by construction, not by
	// declining.
	gf2, _ := link(t, l1, "X", "SUBSTRUCT", "Y")
	gf3, _ := link(t, gf2, "X", "SUBSTRUCT", "Y2")
	gf4, _ := link(t, gf3, "Y2", "DEEP", "Z")
	box := inner(scan("T4", "T4"), scan("T4", "T4C"))
	boxL1, _ := link(t, box, "T4", "SARR", "X")
	// A FULL box is clusterArity==1 (merge-opaque): ADMITTED, but IMPURE: its
	// bottom binds the two
	// leg aliases, which are genuine box legs, so the box-leg-conjunct arm must
	// stay active (a pure verdict here would ordinalize a chained link over the
	// first link's name-keyed seed under a box-leg WHERE → silent wrong rows).
	fullBox := logical.NewJoin(scan("T4", "A"), scan("T4", "B"), logical.JoinFull, "")
	fullBoxL1, _ := link(t, fullBox, "A", "SARR", "X")
	fullBoxL2, _ := link(t, fullBoxL1, "X", "SUB", "Y")
	// A malformed 1-SEGMENT link mid-spine (constructible via the AT-source
	// parser path): the peel's own Segments<2 check must decline it — WITHOUT
	// this check a 1-segment link peels as a normal link and the walk would
	// admit the spine.
	oneSegL1 := inner(scan("T4", "T4"), &logical.LogicalUnnest{Segments: []string{"SARR"}, Alias: "X"})
	oneSegL2, _ := link(t, oneSegL1, "X", "SUBSTRUCT", "Y")
	// DUPLICATE aliases in the spine (42712-loud upstream — this arm is the
	// defensive fail-toward-name-model): Y's owner "X" matches TWO links.
	dupL1, _ := link(t, scan("T4", "T4"), "T4", "SARR", "X")
	dupL2, _ := link(t, dupL1, "X", "SUBSTRUCT", "X")
	dupAtY, _ := link(t, dupL2, "X", "SUB", "Y")
	// An owner alias matching NO deeper link, not the bottom's source and not an
	// enclosing row (defensive: the binder resolves every owner it emits).
	orphanL2, _ := link(t, l1, "NOSUCH", "SUB", "W")

	cases := []struct {
		name          string
		op            logical.LogicalOperator
		wantLinks     int
		wantAdmitted  bool
		wantPureSpine bool
	}{
		{"single_scan", scan("T4", "T4"), 0, true, true},
		{"one_link_spine", l1, 1, true, true},
		{"two_link_spine", l2, 2, true, true},
		{"three_link_spine", l3, 3, true, true},
		{"table_owned_mid_spine", forkAtY, 3, true, true},
		{"genuine_fork_spine", gf4, 4, true, true},
		// A multi-source INNER box bottom is ADMITTED (bottomInnerBox) and treated
		// as pure (its per-leg windows compose into the chained merged row). A bare
		// box with 0 links is admitted structurally but the caller rejects 0 links.
		{"box_base", box, 0, true, true},
		{"box_under_first_link", boxL1, 1, true, true},
		{"full_box_bottom", fullBox, 0, true, false},
		{"full_box_one_link", fullBoxL1, 1, true, false},
		{"full_box_two_link", fullBoxL2, 2, true, false},
		{"one_segment_mid_spine", oneSegL2, 0, false, false},
		{"duplicate_alias_spine", dupAtY, 0, false, false},
		{"orphan_owner_mid_spine", orphanL2, 0, false, false},
		{"non_join_non_scan", &logical.LogicalUnnest{Segments: []string{"T4", "SARR"}}, 0, false, false},
	}
	for _, tc := range cases {
		links, admitted, pure := tr.chainedSpineWalk(translateCtx{}, tc.op)
		if admitted != tc.wantAdmitted || pure != tc.wantPureSpine {
			t.Errorf("%s: chainedSpineWalk = (links=%d, %v, %v), want (admitted=%v, pure=%v)",
				tc.name, len(links), admitted, pure, tc.wantAdmitted, tc.wantPureSpine)
			continue
		}
		if admitted && len(links) != tc.wantLinks {
			t.Errorf("%s: len(links) = %d, want %d", tc.name, len(links), tc.wantLinks)
		}
	}
}

// TestForkOwnerElementSlot pins the slot law per AT-combination:
// each link appends [element, AT?], so the owner's element slot is
// len(ordinalLegColumns(owner.join.Left)) — invariant under the owner's own AT
// (the ordinal FOLLOWS the element), under downstream links (append after),
// and under upstream AT columns (counted inside the prefix — an AT-only
// upstream link contributing ONE column included).
func TestForkOwnerElementSlot(t *testing.T) {
	t.Parallel()
	tr := newChainedSpineTranslator(t)

	linkAT := func(t testing.TB, left logical.LogicalOperator, owner, field, alias, atAlias string) (*logical.LogicalJoin, *logical.LogicalUnnest) {
		t.Helper()
		_, u := link(t, left, owner, field, alias)
		u.AtAlias = atAlias
		return inner(left, u), u
	}
	slotOf := func(name string, spine logical.LogicalOperator, owner string, wantSlot int, wantOK bool) {
		t.Helper()
		links, admitted, _ := tr.chainedSpineWalk(translateCtx{}, spine)
		if !admitted {
			t.Fatalf("%s: spine not admitted", name)
		}
		bottom := spine
		if len(links) > 0 {
			bottom = links[0].join.Left
		}
		got, ok := tr.chainedOwnerElementSlot(translateCtx{}, bottom, links, owner)
		if ok != wantOK || (ok && got != wantSlot) {
			t.Errorf("%s: chainedOwnerElementSlot(%q) = (%d, %v), want (%d, %v)", name, owner, got, ok, wantSlot, wantOK)
		}
	}

	// T4 columns: [ID SARR SUB] (3). X's element lands at slot 3 in every
	// combination; Y's at len(prefix incl. X's link columns).
	l1, _ := link(t, scan("T4", "T4"), "T4", "SARR", "X")
	l2, _ := link(t, l1, "X", "SUBSTRUCT", "Y")
	slotOf("linear_no_at_X", l2, "X", 3, true)
	slotOf("linear_no_at_Y", l2, "Y", 4, true)

	// AT on the owner: element still at 3 (P follows at 4); Y shifts to 5.
	a1, _ := linkAT(t, scan("T4", "T4"), "T4", "SARR", "X", "P")
	a2, _ := link(t, a1, "X", "SUBSTRUCT", "Y")
	slotOf("at_on_owner_X", a2, "X", 3, true)
	slotOf("at_on_owner_Y", a2, "Y", 5, true)

	// AT on the downstream link: X's slot unmoved.
	b1, _ := link(t, scan("T4", "T4"), "T4", "SARR", "X")
	b2, _ := linkAT(t, b1, "X", "SUBSTRUCT", "Y", "Q")
	slotOf("at_downstream_X", b2, "X", 3, true)
	slotOf("at_downstream_Y", b2, "Y", 4, true)

	// AT-ONLY link UPSTREAM of the resolution target: contributes ONE column
	// (no element field without AS — but the parser defaults AS to the last
	// segment, so a true AT-only link is parser-unreachable; constructed here
	// directly to pin the arithmetic's invariance to a one-column link).
	c1, _ := link(t, scan("T4", "T4"), "T4", "SARR", "X")
	_, atOnly := link(t, c1, "X", "SUB", "")
	atOnly.AtAlias = "O"
	c2 := inner(c1, atOnly)
	c3, _ := link(t, c2, "X", "SUBSTRUCT", "Y")
	slotOf("at_only_upstream_X", c3, "X", 3, true)
	// Y's prefix = [ID SARR SUB X] ++ [O] = 5 columns.
	slotOf("at_only_upstream_Y", c3, "Y", 5, true)

	// Absent owner declines.
	slotOf("absent_owner", l2, "NOSUCH", 0, false)
}

// TestSpineElementLinks pins the slot every spine link's columns start at in
// the merged row — the authority a WHERE reading a link's element re-roots
// through — and how a reference path over the element, or over its AT pair,
// maps onto those columns.
func TestSpineElementLinks(t *testing.T) {
	t.Parallel()
	tr := newChainedSpineTranslator(t)
	slotsOf := func(name string, spine logical.LogicalOperator, want map[string]int) {
		t.Helper()
		links, ok := tr.spineElementLinks(translateCtx{}, spine)
		if !ok {
			t.Fatalf("%s: spineElementLinks declined", name)
		}
		got := map[string]int{}
		for _, l := range links {
			got[l.corr.Name()] = l.slot
		}
		if len(got) != len(want) || len(links) != len(want) {
			t.Fatalf("%s: links = %v, want %v", name, got, want)
		}
		for corr, slot := range want {
			if got[corr] != slot {
				t.Errorf("%s: slot of %s = %d, want %d (all: %v)", name, corr, got[corr], slot, got)
			}
		}
	}

	// T4 columns [ID SARR SUB], then one element slot per link.
	l1, _ := link(t, scan("T4", "T4"), "T4", "SARR", "X")
	l2, _ := link(t, l1, "X", "SUBSTRUCT", "Y")
	l3, _ := link(t, l2, "Y", "DEEP", "Z")
	slotsOf("linear", l3, map[string]int{"X": 3, "Y": 4, "Z": 5})

	// An AT link is an element/ordinal run: everything above it shifts by two.
	_, atX := link(t, scan("T4", "T4"), "T4", "SARR", "X")
	atX.AtAlias = "P"
	a1 := inner(scan("T4", "T4"), atX)
	a2, _ := link(t, a1, "X", "SUBSTRUCT", "Y")
	slotsOf("at_link", a2, map[string]int{"X": 3, "Y": 5})

	// A first-item bottom leads the merged row; alone it is no merged row.
	_, first := link(t, scan("T4", "T4"), "T4", "SARR", "X")
	first.EnclosingOwner = true
	f1, _ := link(t, first, "X", "SUBSTRUCT", "Y")
	f2, _ := link(t, f1, "Y", "DEEP", "Z")
	slotsOf("first_item_bottom", f2, map[string]int{"X": 0, "Y": 1, "Z": 2})
	slotsOf("first_item_bottom_alone", first, map[string]int{})

	for _, tc := range []struct {
		name          string
		alias, at     string
		path          []int
		wantRoot      int
		wantRest      []int
		wantResolving bool
	}{
		{"element_whole_path", "X", "", []int{1}, 7, []int{1}, true},
		{"element_deep_path", "X", "", []int{2, 0}, 7, []int{2, 0}, true},
		{"at_pair_element", "X", "P", []int{0, 1}, 7, []int{1}, true},
		{"at_pair_ordinal", "X", "P", []int{1}, 8, []int{}, true},
		{"at_pair_out_of_range", "X", "P", []int{2}, 0, nil, false},
		{"at_pair_bare", "X", "P", nil, 0, nil, false},
		// The parser defaults AS to the array's name, so an AT-only link is
		// built only here; its run is boundUnnestLegColumns' ordinal alone.
		{"at_only_ordinal", "", "P", []int{1}, 7, []int{}, true},
		{"at_only_hidden_element", "", "P", []int{0}, 0, nil, false},
	} {
		l := spineElementLink{link: &logical.LogicalUnnest{Alias: tc.alias, AtAlias: tc.at}, slot: 7}
		root, rest, ok := l.root(tc.path)
		if ok != tc.wantResolving || (ok && (root != tc.wantRoot || len(rest) != len(tc.wantRest))) {
			t.Errorf("%s: root(%v) = (%d, %v, %v), want (%d, %v, %v)",
				tc.name, tc.path, root, rest, ok, tc.wantRoot, tc.wantRest, tc.wantResolving)
			continue
		}
		for i := range tc.wantRest {
			if rest[i] != tc.wantRest[i] {
				t.Errorf("%s: rest = %v, want %v", tc.name, rest, tc.wantRest)
				break
			}
		}
	}
}

// TestChainedSpineOverAFirstFromItem pins a block's first FROM item over an
// enclosing array (a standalone bound unnest, EnclosingOwner) as a chain's
// bottom — Java's first ForEach quantifier, whose element the next link
// explodes. The walk admits it with no links of its own; its element is slot 0
// of the merged row, the owner a first link resolves to; and the real chained
// dispatch builds the ordinal seed over it, one link or two. A standalone
// unnest the binder did NOT resolve to an enclosing owner is no bottom.
func TestChainedSpineOverAFirstFromItem(t *testing.T) {
	t.Parallel()
	tr := newChainedSpineTranslator(t)

	_, first := link(t, scan("T4", "T4"), "T4", "SARR", "X")
	first.EnclosingOwner = true
	l1, u1 := link(t, first, "X", "SUBSTRUCT", "Y")
	l2, u2 := link(t, l1, "Y", "DEEP", "Z")
	fork, uFork := link(t, l1, "X", "SUB", "W")
	// A link above the fork that reads it: the fork, owned by the bottom, is
	// now an inner link the ownership law must resolve.
	aboveFork, uAboveFork := link(t, l1, "X", "SUBSTRUCT", "Y2")
	aboveFork2, uAboveFork2 := link(t, aboveFork, "Y2", "DEEP", "Z2")

	for _, tc := range []struct {
		name      string
		op        logical.LogicalOperator
		wantLinks int
	}{
		{"bottom_alone", first, 0},
		{"one_link", l1, 1},
		{"two_links", l2, 2},
		{"fork_on_the_bottom", fork, 2},
		{"link_above_a_bottom_owned_fork", aboveFork2, 3},
	} {
		links, admitted, pure := tr.chainedSpineWalk(translateCtx{}, tc.op)
		if !admitted || !pure || len(links) != tc.wantLinks {
			t.Errorf("%s: chainedSpineWalk = (links=%d, %v, %v), want (%d, true, true)",
				tc.name, len(links), admitted, pure, tc.wantLinks)
		}
	}

	slot := func(name string, spine logical.LogicalOperator, owner string, want int) {
		t.Helper()
		links, admitted, _ := tr.chainedSpineWalk(translateCtx{}, spine)
		if !admitted {
			t.Fatalf("%s: spine not admitted", name)
		}
		bottom := spine
		if len(links) > 0 {
			bottom = links[0].join.Left
		}
		if got, ok := tr.chainedOwnerElementSlot(translateCtx{}, bottom, links, owner); !ok || got != want {
			t.Errorf("%s: chainedOwnerElementSlot(%q) = (%d, %v), want (%d, true)", name, owner, got, ok, want)
		}
	}
	slot("first_link_owner", first, "X", 0)
	slot("second_link_owner_is_the_first_link", l1, "Y", 1)
	slot("fork_owner_is_the_bottom", l1, "X", 0)
	slot("bottom_owned_fork_as_inner_link", aboveFork, "Y2", 2)

	for _, tc := range []struct {
		name string
		j    *logical.LogicalJoin
		u    *logical.LogicalUnnest
	}{
		{"one_link", l1, u1},
		{"two_links", l2, u2},
		{"fork_on_the_bottom", fork, uFork},
		{"bottom_owned_fork_as_tip", aboveFork, uAboveFork},
		{"link_above_a_bottom_owned_fork", aboveFork2, uAboveFork2},
	} {
		if got := seedForm(t, tr, translateCtx{}, tc.j, tc.u); got != "ordinal" {
			t.Errorf("%s: chained seed over a first-item bottom = %s, want ordinal", tc.name, got)
		}
	}

	_, unbound := link(t, scan("T4", "T4"), "T4", "SARR", "X")
	unboundLink, _ := link(t, unbound, "X", "SUBSTRUCT", "Y")
	if _, admitted, _ := tr.chainedSpineWalk(translateCtx{}, unboundLink); admitted {
		t.Error("a standalone unnest the binder did not resolve to an enclosing owner was admitted as a bottom")
	}
}
