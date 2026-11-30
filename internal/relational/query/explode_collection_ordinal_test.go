package query

import (
	"errors"
	"strconv"
	"strings"
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/relapi"
)

// A lateral UNNEST's Explode must read its array through an ORDINAL bake over
// the quantifier that owns it. The alternative the lowering used to keep — a
// lazy `FieldValue{Field: "SEG0.COL"}` over the merged outer row — is the
// qualified-name channel (RFC-197 item 6): the owning leg packed into a string
// because a bare read over a multi-namespace row is ambiguous (last-leg-wins,
// and the winner follows an operand order the planner may swap).
//
// A string qualifier is not a fix for that ambiguity, it relocates it. Nothing
// downstream can tell the packed qualifier from a leaf name that legitimately
// contains a dot, so the dependency on the owning leg had to be recovered by
// slicing the prefix back off and treating it as a correlation identifier — a
// quantifier's identity decided by text, which loses the edge when the leg is
// addressed by a minted binding and invents one when a sibling shares the alias.
//
// The bake states the same fact as the leg's own WINDOW OFFSET, so no qualifier
// needs encoding and no recovery needs to run. TestGatheredExplodeOwnerEdge…
// (internal/recordlayer/query/plan/cascades) is the consumer-side twin: it runs the
// two rules that read this edge and pins that nothing reconstructs it from a
// name.
//
// This test walks the lowering's OWN output, so it fails the moment a
// name-model collection is reintroduced — a plan-level row assertion cannot,
// because both forms yield the same rows until the operand order swaps.

// unnestArm is one routing case: which lowering arm handles the shape, and what
// the collection must come out as.
type unnestArm struct {
	name string
	// underExistential drives the lowering's routing switch. false is the
	// PRODUCTION DEFAULT (translateGatheredUnnestCluster owns a box outer);
	// true is the under-EXISTS path, which declines the gather and takes
	// translateUnnestJoin's own ordinal seed.
	underExistential bool
	outer            logical.LogicalOperator
	segments         []string
	// wantOwner is the sibling quantifier alias the collection must correlate
	// to. It also PINS THE ROUTING: the gathered arm mints a `$BOX`-suffixed
	// quantifier, the non-gathered arm keeps the plain source alias, so a
	// silent re-route between them shows up here.
	wantOwner string
	// wantRootOrdinal is the array column's offset in the row the collection
	// reads — the leg's own window position, which is the fact the `SEG0.`
	// prefix used to carry. A multi-namespace outer with the owner in SECOND
	// position must NOT answer the same ordinal as the single-source arm, or
	// the arm proves nothing the single-source arm did not already prove.
	wantRootOrdinal int
}

func TestExplodeCollectionsAreOrdinalBaked(t *testing.T) {
	t.Parallel()

	// Owner FIRST: TAGS is at ordinal 3 of Order's own 8-column row, and at
	// ordinal 3 of the merged row too — so this box shape alone cannot tell an
	// owner-window bake from a lucky coincidence.
	boxOwnerFirst := logical.NewJoin(
		logical.NewJoin(scan("Order", "o"), scan("Customer", "c"), logical.JoinInner, ""),
		scan("TypedRecord", "d"), logical.JoinFull, "")
	// Owner SECOND: Customer's four columns precede Order's, so the same array
	// sits at ordinal 7 of the merged row. This is the shape that distinguishes
	// the two, and it is the one the `O.` qualifier existed to disambiguate.
	boxOwnerSecond := logical.NewJoin(
		logical.NewJoin(scan("Customer", "c"), scan("Order", "o"), logical.JoinInner, ""),
		scan("TypedRecord", "d"), logical.JoinFull, "")

	for _, tc := range []unnestArm{
		// Single namespace: a bare read WOULD have been unambiguous here, so
		// this arm pins that the ordinal bake is unconditional rather than a
		// multi-source special case.
		{
			name:  "single source, production default",
			outer: scan("Order", "o"), segments: []string{"o", "TAGS"},
			wantOwner: "O", wantRootOrdinal: 3,
		},
		{
			name: "single source, under EXISTS", underExistential: true,
			outer: scan("Order", "o"), segments: []string{"o", "TAGS"},
			wantOwner: "O", wantRootOrdinal: 3,
		},
		// MULTI-namespace INNER cluster — `FROM O, C, O.TAGS AS X`. The outer
		// row carries both sources, so the qualifier was the only thing
		// distinguishing the array; the bake reads Order's OWN row instead, so
		// the ordinal is 3 of 8 and the owner is O, not the merged flow leg.
		{
			name:  "multi-source INNER cluster, production default",
			outer: inner(scan("Order", "o"), scan("Customer", "c")), segments: []string{"o", "TAGS"},
			wantOwner: "O", wantRootOrdinal: 3,
		},
		// FULL-outer box. At the production default this routes through
		// translateGatheredUnnestCluster (the `$BOX` owner); under EXISTS the
		// gather declines and translateUnnestJoin's own seed handles it. Both
		// arms are covered because both are reachable, and they mint DIFFERENT
		// owner quantifiers.
		{
			name:  "clustered FULL box, owner first, production default",
			outer: boxOwnerFirst, segments: []string{"o", "TAGS"},
			wantOwner: "D$BOX", wantRootOrdinal: 3,
		},
		{
			name:  "clustered FULL box, owner SECOND, production default",
			outer: boxOwnerSecond, segments: []string{"o", "TAGS"},
			wantOwner: "D$BOX", wantRootOrdinal: 7,
		},
		{
			name: "clustered FULL box, owner SECOND, under EXISTS", underExistential: true,
			outer: boxOwnerSecond, segments: []string{"o", "TAGS"},
			wantOwner: "D", wantRootOrdinal: 7,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tr := newGateTranslator(t)
			tctx := translateCtx{unnestUnderExistential: tc.underExistential}
			ownerLayout := rawProtoRowLayout(t, tr.md, "Order")
			if strings.Contains(tc.name, "FULL box") {
				ownerLayout = rawNullSuppliedLayout(ownerLayout)
			}
			u, _ := rawBoundUnnest(t, tc.segments, "X", "", "O", ownerLayout, 3)
			j := logical.NewJoin(tc.outer, u, logical.JoinInner, "")
			expr := tr.translateUnnestJoin(tctx, j, j.Right.(*logical.LogicalUnnest)).expr //nolint:errcheck // fixture
			if expr == nil {
				t.Fatalf("translation failed: %v", tr.translateErr)
			}
			sel, ok := expr.(*expressions.SelectExpression)
			if !ok {
				t.Fatalf("unnest expr = %T, want a SelectExpression", expr)
			}

			collections := explodeCollectionsOf(sel)
			if len(collections) == 0 {
				t.Fatal("no Explode in the lowered unnest — the fixture stopped exercising the collection producer")
			}
			for _, coll := range collections {
				if why := whyNotOrdinalBaked(coll, tc.wantOwner, tc.wantRootOrdinal); why != "" {
					t.Fatal(why)
				}
			}
			// The owner must be a SIBLING QUANTIFIER of this select, or the
			// correlation names something the bipartition rules do not own and
			// the edge is not an edge.
			if !hasQuantifier(sel, tc.wantOwner) {
				t.Fatalf("owner %q is not a quantifier of the lowered select (%v) — a "+
					"correlation to a non-sibling is invisible to the partition rules",
					tc.wantOwner, quantifierAliases(sel))
			}
		})
	}
}

// TestBoxCollectionOrdinalIndexesTheMergedRow records the fact that makes the
// box arms above worth their lines: the single-source and box collections do
// NOT address the same row.
//
// Ordinal 3 and ordinal 7 are only different if they index different layouts —
// two ordinals against one layout would just be a wrong number. The domain
// token is what states the layout, so comparing the two directly is the
// assertion; without it, an implementation that read Order's OWN row from
// inside the box (and so answered 3) would look identical to the correct one on
// the single-source arm and merely "wrong" on the box arm.
func TestBoxCollectionOrdinalIndexesTheMergedRow(t *testing.T) {
	t.Parallel()

	bake := func(t *testing.T, outer logical.LogicalOperator) values.FieldValue {
		t.Helper()
		tr := newGateTranslator(t)
		ownerLayout := rawProtoRowLayout(t, tr.md, "Order")
		if _, boxed := outer.(*logical.LogicalJoin); boxed {
			ownerLayout = rawNullSuppliedLayout(ownerLayout)
		}
		u, _ := rawBoundUnnest(t, []string{"o", "TAGS"}, "X", "", "O", ownerLayout, 3)
		j := logical.NewJoin(outer, u, logical.JoinInner, "")
		expr := tr.translateUnnestJoin(translateCtx{}, j, j.Right.(*logical.LogicalUnnest)).expr //nolint:errcheck // fixture
		sel, ok := expr.(*expressions.SelectExpression)
		if !ok {
			t.Fatalf("unnest expr = %T (%v)", expr, tr.translateErr)
		}
		colls := explodeCollectionsOf(sel)
		if len(colls) != 1 {
			t.Fatalf("want exactly one Explode collection, got %d", len(colls))
		}
		fv, isFV := values.AsFieldValue(colls[0])
		if !isFV || fv.Path() == nil {
			t.Fatalf("collection = %#v, want an admitted exact FieldValue", colls[0])
		}
		return fv
	}

	single := bake(t, scan("Order", "o"))
	box := bake(t, logical.NewJoin(
		logical.NewJoin(scan("Customer", "c"), scan("Order", "o"), logical.JoinInner, ""),
		scan("TypedRecord", "d"), logical.JoinFull, ""))

	if single.Path().RootDomain() == box.Path().RootDomain() {
		t.Fatalf("the single-source and box collections claim the SAME ordinal domain (%v) — "+
			"then their ordinals are two readings of one layout and the box arm proves "+
			"nothing about owner windows", single.Path().RootDomain())
	}
	singleRoot, singleOK := single.Path().Accessor(0)
	boxRoot, boxOK := box.Path().Accessor(0)
	if !singleOK || !boxOK {
		t.Fatal("collection is missing its root accessor")
	}
	if singleRoot.Ordinal() == boxRoot.Ordinal() {
		t.Fatalf("both collections root at ordinal %d — the fixture stopped placing the "+
			"owner off the merged row's front, which is the only arrangement that can "+
			"tell an owner-window bake from a bare first-match",
			singleRoot.Ordinal())
	}
}

// TestNameModelCollectionIsRejectedByTheGate proves the checker above can
// EXPRESS the defect it claims to exclude. Every arm asserts an absence, and an
// absence assertion that no input can violate is not coverage — it passes just
// as happily over a checker that returns "" unconditionally.
//
// The three inputs are the three ways the name model showed up.
func TestNameModelCollectionIsRejectedByTheGate(t *testing.T) {
	t.Parallel()

	arrType := values.NewArrayType(true, values.NullableString)
	dottedType := &values.RecordType{Fields: []values.Field{{Name: "O.TAGS", Ordinal: 0, FieldType: arrType}}}
	dotted := exactTestField(t, exactTestQOV(t, "D$BOX", dottedType), 0)
	for _, tc := range []struct {
		name string
		coll values.Value
		want string
	}{
		{
			// The multi-namespace mint: leg packed into the name, read off the
			// merged flow leg's row.
			name: "dotted read off the merged row",
			coll: dotted,
			want: "packs its owning leg into the name",
		},
		{
			// Lazy and childless FieldValues are no longer constructible:
			// RFC-232 admits only exact QOV-rooted, completely resolved fields.
			// A non-field Value still proves the gate rejects a foreign shape.
			name: "non-field value",
			coll: values.LiteralValue("not-a-field"),
			want: "is not an exact FieldValue",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			why := whyNotOrdinalBaked(tc.coll, "O", 3)
			if why == "" {
				t.Fatalf("the gate ACCEPTED %#v — it cannot express the shape it exists to "+
					"exclude, so every green arm above proves nothing", tc.coll)
			}
			if !strings.Contains(why, tc.want) {
				t.Fatalf("gate rejected for %q, want a rejection mentioning %q", why, tc.want)
			}
		})
	}
}

func TestBoundSeedCollectionNullableOwner(t *testing.T) {
	t.Parallel()
	element := &values.RecordType{Fields: []values.Field{{Name: "SUB", FieldType: values.NotNullLong, Ordinal: 0}}}
	array := &values.ArrayType{ElementType: element}
	ownerType := &values.RecordType{Nullable: true, Fields: []values.Field{{Name: "ARR", FieldType: array, Ordinal: 0}}}
	owner := exactTestQOV(t, "A", ownerType)
	u := &logical.LogicalUnnest{CorrelatedCollection: exactTestField(t, owner, 0)}
	for _, mismatch := range []bool{false, true} {
		t.Run(strconv.FormatBool(mismatch), func(t *testing.T) {
			t.Parallel()
			elementType := element
			if mismatch {
				elementType = &values.RecordType{Fields: []values.Field{{Name: "SUB", FieldType: values.NullableLong, Ordinal: 0}}}
			}
			root := exactTestQOV(t, "BOX", &values.RecordType{Fields: []values.Field{
				{Name: "PAD", FieldType: values.NotNullLong, Ordinal: 0},
				{Name: "ARR", FieldType: &values.ArrayType{Nullable: true, ElementType: elementType}, Ordinal: 1},
			}})
			got := resolveBoundSeedCollection(root, u, 1, false)
			if mismatch {
				if got != nil {
					t.Fatal("accepted nested element nullability mismatch")
				}
				return
			}
			field, ok := values.AsFieldValue(got)
			if !ok || !got.Type().Equals(&values.ArrayType{Nullable: true, ElementType: element}) {
				t.Fatalf("nullable owner collection = %v, want nullable array with unchanged element", got)
			}
			ordinals := field.Path().Ordinals()
			if len(ordinals) != 1 || ordinals[0] != 1 {
				t.Fatalf("collection path = %v, want [1]", ordinals)
			}
		})
	}
}

// TestUnnestBakedRootCollectionFusesAMultiSegmentPath covers the MULTI-SEGMENT
// arm (`FROM t, t.rec.arr AS x`) at its own entry point. The fixture supplies a
// real exact nested ARRAY: using the catalog's scalar Order.FLOWER.TYPE here
// would now correctly decline at the exact collection-type gate and would no
// longer exercise fused-array construction.
//
// The root segment must bake POSITIONALLY (the owner's window offset) and the
// suffix must resolve exactly within the nested record. Getting either part
// wrong is how a multi-segment path silently reads the wrong column.
func TestUnnestBakedRootCollectionFusesAMultiSegmentPath(t *testing.T) {
	t.Parallel()

	tr := newGateTranslator(t)
	outer, u, elementType := nestedArrayUnnestFixture(t, "ARR")
	ownerType := tr.ordinalLegType(translateCtx{}, outer)
	if ownerType == nil || len(ownerType.Fields) != 2 {
		t.Fatalf("projected owner type = %v, want [PAD N]", ownerType)
	}
	// Two identically typed owner windows make a lost offset a valid read of
	// the WRONG array. The second window starts at 2 and its N is at 3; the
	// nested ARR stays at 0. This also exercises the production binder's exact
	// carrier contract, which the higher-level bake does not expose as input.
	mergedType := &values.RecordType{Fields: append(append([]values.Field(nil), ownerType.Fields...), ownerType.Fields...)}
	for i := range mergedType.Fields {
		mergedType.Fields[i].Ordinal = i
	}
	carrier := exactTestQOV(t, "D$BOX", mergedType)
	for _, tc := range []struct {
		name        string
		lower       func() values.Value
		owner       string
		rootOrdinal int
		columns     []string
		rowType     *values.RecordType
		carrier     values.QuantifiedObjectValue
	}{
		{
			name: "projected root bake",
			lower: func() values.Value {
				return tr.unnestBakedRootCollection(translateCtx{}, outer, values.NamedCorrelationIdentifier("D"), u, -1)
			},
			owner: "D", rootOrdinal: 1, columns: []string{"PAD", "N"}, rowType: ownerType,
		},
		{
			name: "second owner window",
			lower: func() values.Value {
				return resolveBoundSeedCollection(carrier, u, 2, false)
			},
			owner: "D$BOX", rootOrdinal: 3, columns: []string{"PAD", "N", "PAD", "N"}, rowType: mergedType, carrier: carrier,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := tc.lower()
			fv, isFV := values.AsFieldValue(got)
			if !isFV || fv.Path() == nil {
				t.Fatalf("multi-segment bake = %#v, want an admitted exact FieldValue", got)
			}
			if n := fv.Path().Len(); n != 2 {
				t.Fatalf("accessors = %v, want exactly root+suffix", fv.Path().Ordinals())
			}
			root, ok := fv.Path().Accessor(0)
			if !ok {
				t.Fatal("multi-segment field has no root accessor")
			}
			if root.Ordinal() != tc.rootOrdinal {
				t.Fatalf("root accessor = %#v, want ordinal %d (N's physical offset) — a "+
					"root that is not positional is the name model with extra steps", root, tc.rootOrdinal)
			}
			// The suffix descends an exact struct value and therefore carries the
			// exact ARR field ordinal too; it must not acquire the owner's offset.
			suffix, ok := fv.Path().Accessor(1)
			if !ok {
				t.Fatal("multi-segment field has no suffix accessor")
			}
			suffixName, named := suffix.DisplayName()
			if !named || suffixName != "ARR" || suffix.Ordinal() != 0 {
				t.Fatalf("suffix accessor = %#v, want exact {ARR 0}", suffix)
			}
			if corr := values.GetCorrelatedToOfValue(fv); len(corr) != 1 {
				t.Fatalf("multi-segment collection correlates to %v, want exactly the owner %s", corr, tc.owner)
			}
			if _, hasOwner := values.GetCorrelatedToOfValue(fv)[values.NamedCorrelationIdentifier(tc.owner)]; !hasOwner {
				t.Fatalf("multi-segment collection does not correlate to its owner %s", tc.owner)
			}
			if !fv.Path().IsFrontierPinned() {
				t.Fatal("multi-segment collection lost its physical root's frontier pin")
			}
			wantDomain := values.OrdinalDomainOfColumnNames(tc.columns)
			if domain := fv.Path().RootDomain(); !domain.IsKnown() || domain != wantDomain {
				t.Fatalf("root domain = %v, want physical row %v domain %v", domain, tc.columns, wantDomain)
			}
			qov, ok := values.AsQuantifiedObjectValue(fv.ChildValue())
			if !ok || qov.Correlation() != values.NamedCorrelationIdentifier(tc.owner) {
				t.Fatalf("collection child = %T, want physical owner QOV %s", fv.ChildValue(), tc.owner)
			}
			if !qov.FlowedType().Equals(tc.rowType) || values.OrdinalDomainOfQuantified(qov) != wantDomain {
				t.Fatalf("collection carrier type = %v, want exact physical row %v", qov.FlowedType(), tc.rowType)
			}
			if tc.carrier != nil && fv.ChildValue() != tc.carrier {
				t.Fatal("collection did not retain the exact carrier supplied to production lowering")
			}
			if !got.Type().Equals(values.NewArrayType(true, elementType)) {
				t.Fatalf("collection type = %v, want ARRAY<LONG NOT NULL>", got.Type())
			}
		})
	}
}

// TestMultiSegmentUnnestIsRejectedBeforeTheBake supplies an exact nested scalar
// field rather than an array. Its type, not its source spelling, must produce
// the same non-array diagnostic as semantic FROM binding.
func TestMultiSegmentUnnestIsRejectedBeforeTheBake(t *testing.T) {
	t.Parallel()

	tr := newGateTranslator(t)
	ownerLayout, ordinals := rawProtoPath(t, tr.md, "Order", "FLOWER", "TYPE")
	u := &logical.LogicalUnnest{
		Segments:             []string{"o", "FLOWER", "TYPE"},
		Alias:                "X",
		CorrelatedCollection: rawCorrelatedValue(t, "O", ownerLayout, ordinals...),
	}
	j := logical.NewJoin(scan("Order", "o"), u, logical.JoinInner, "")
	if expr := tr.translateUnnestJoin(translateCtx{}, j, j.Right.(*logical.LogicalUnnest)).expr; expr != nil {
		t.Fatalf("a multi-segment unnest over a NON-array leaf translated (%T) — the "+
			"bound collection must remain an ARRAY", expr)
	}
	var apiErr *api.Error
	if !errors.As(tr.translateErr, &apiErr) || apiErr.Code != api.ErrCodeInvalidColumnReference {
		t.Fatalf("translate error = %v, want %s", tr.translateErr, api.ErrCodeInvalidColumnReference)
	}
}

// whyNotOrdinalBaked returns "" when coll is the ordinal bake this lowering
// must emit, or the reason it is not. Shared by the routing arms and by the
// rejection test that proves it discriminates.
func whyNotOrdinalBaked(coll values.Value, wantOwner string, wantRootOrdinal int) string {
	fv, isFV := values.AsFieldValue(coll)
	if !isFV {
		return "Explode collection is not an exact FieldValue read of the owner's column"
	}
	if strings.Contains(fv.DisplayName(), ".") {
		return "Explode collection field " + fv.DisplayName() + " packs its owning leg into the " +
			"name — qualification must be the bake's ordinal, not a string prefix"
	}
	corr := values.GetCorrelatedToOfValue(coll)
	if len(corr) == 0 {
		return "Explode collection " + fv.DisplayName() + " correlates to nothing — no owner edge " +
			"for the bipartition rules to respect"
	}
	if _, ok := corr[values.NamedCorrelationIdentifier(wantOwner)]; !ok || len(corr) != 1 {
		return "Explode collection " + fv.DisplayName() + " correlates to something other than its " +
			"owner " + wantOwner
	}
	path := fv.Path()
	if path == nil || path.Len() == 0 {
		return "Explode collection " + fv.DisplayName() + " has no resolved accessor"
	}
	root, ok := path.Accessor(0)
	if !ok {
		return "Explode collection " + fv.DisplayName() + " has no resolved root accessor"
	}
	if got := root.Ordinal(); got != wantRootOrdinal {
		return "Explode collection " + fv.DisplayName() + " roots at ordinal " +
			strconv.Itoa(got) + ", want " + strconv.Itoa(wantRootOrdinal) +
			" — the array's offset in the row the collection reads is the fact the " +
			"dotted qualifier used to carry, so a wrong offset is a wrong column"
	}
	if !path.RootDomain().IsKnown() {
		return "Explode collection " + fv.DisplayName() + " carries no ordinal DOMAIN — without it " +
			"the ordinal is an unchecked integer rather than an addressed slot, and " +
			"OrdinalIn declines for it downstream"
	}
	return ""
}

// explodeCollectionsOf returns the collection Value of every Explode reachable
// through sel's quantifiers.
func explodeCollectionsOf(sel *expressions.SelectExpression) []values.Value {
	var out []values.Value
	for _, q := range sel.GetQuantifiers() {
		ref := q.GetRangesOver()
		if ref == nil {
			continue
		}
		for _, m := range ref.Members() {
			if ex, isExplode := m.(*expressions.ExplodeExpression); isExplode {
				out = append(out, ex.GetCollectionValue())
			}
		}
	}
	return out
}

func quantifierAliases(sel *expressions.SelectExpression) []string {
	var out []string
	for _, q := range sel.GetQuantifiers() {
		out = append(out, q.GetAlias().Name())
	}
	return out
}

func hasQuantifier(sel *expressions.SelectExpression, alias string) bool {
	for _, a := range quantifierAliases(sel) {
		if a == alias {
			return true
		}
	}
	return false
}
