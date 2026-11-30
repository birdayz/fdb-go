package expr_test

import (
	"slices"
	"testing"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/expr"
)

func intConst(n int64) values.Value {
	return &values.ConstantValue{Value: n, Typ: values.NotNullInt}
}

func poolRef(id string) *values.ConstantObjectValue {
	return values.NewConstantObjectValue(values.NamedCorrelationIdentifier("q"), id, values.NotNullInt)
}

func offsetsOf(b *expr.Bindings) []int {
	var out []int
	b.EachOwn(func(s expr.Binding) { out = append(out, s.Offset) })
	return out
}

func TestBindingsBindKeepsOffsetOrder(t *testing.T) {
	t.Parallel()
	b := expr.NewBindings(nil, nil, nil)
	for _, off := range []int{4, 9, 1, 6, 9} { // appends, inserts and a replacement
		b.Bind(expr.Binding{Offset: off, Value: intConst(int64(off))})
	}
	b.Bind(expr.Binding{Offset: -1, Value: intConst(0)}) // ignored: no offset
	b.Bind(expr.Binding{Offset: 20})                     // ignored: no value
	if got, want := offsetsOf(b), []int{1, 4, 6, 9}; !slices.Equal(got, want) || b.Len() != 4 {
		t.Fatalf("offsets %v (len %d), want %v", got, b.Len(), want)
	}
	for _, off := range []int{1, 4, 6, 9} {
		v, ok := b.BoundValue(off)
		if !ok || !b.IsBound(off) || v.(*values.ConstantValue).Value != int64(off) {
			t.Errorf("offset %d: %v %t", off, v, ok)
		}
	}
	for _, off := range []int{0, 2, 5, 10, -1} {
		if b.IsBound(off) {
			t.Errorf("offset %d is bound", off)
		}
	}
	b.Bind(expr.Binding{Offset: 4, Value: intConst(40)})
	if v, _ := b.BoundValue(4); v.(*values.ConstantValue).Value != int64(40) || b.Len() != 4 {
		t.Errorf("a second Bind at 4 did not replace: %v (len %d)", v, b.Len())
	}
}

func TestBindingsParentLayering(t *testing.T) {
	t.Parallel()
	parent := expr.NewBindings(nil, nil, nil)
	parent.Bind(expr.Binding{Offset: 2, Value: intConst(2)})
	parent.Bind(expr.Binding{Offset: 7, Value: intConst(7)})
	child := expr.NewBindings(nil, parent, nil)
	child.Bind(expr.Binding{Offset: 7, Value: poolRef("0"), Literal: intConst(7), Position: 0})
	child.Bind(expr.Binding{Offset: 11, Value: intConst(11)})
	if child.Parent() != parent || parent.Parent() != nil {
		t.Fatal("Parent")
	}
	if s, ok := child.Lookup(7); !ok || !s.Pooled() {
		t.Errorf("the child's pool reference does not shadow the parent's parameter: %+v", s)
	}
	if s, ok := parent.Lookup(7); !ok || s.Pooled() {
		t.Errorf("the child changed the parent: %+v", s)
	}
	if _, ok := child.Lookup(2); !ok {
		t.Error("the child does not see the parent's site")
	}
	if _, ok := parent.Lookup(11); ok {
		t.Error("the parent sees the child's site")
	}
	var seen []int
	child.Each(func(s expr.Binding) { seen = append(seen, s.Offset) })
	if want := []int{7, 11, 2}; !slices.Equal(seen, want) {
		t.Errorf("Each visited %v, want %v (own layer first, shadowed 7 once)", seen, want)
	}
	if child.Len() != 2 || parent.Len() != 2 {
		t.Errorf("Len: child %d parent %d, want 2 and 2", child.Len(), parent.Len())
	}
}

func TestBindingsSpecializePinsOnce(t *testing.T) {
	t.Parallel()
	var calls []int
	parent := expr.NewBindings(nil, nil, func(p int) { calls = append(calls, 100+p) })
	parentRef := poolRef("0")
	parent.Bind(expr.Binding{Offset: 1, Value: parentRef, Literal: intConst(10), Position: 0})
	child := expr.NewBindings(nil, parent, func(p int) { calls = append(calls, p) })
	a, b := poolRef("0"), poolRef("0") // equal pool ids, distinct references
	child.Bind(expr.Binding{Offset: 5, Value: a, Literal: intConst(50), Position: 3})
	child.Bind(expr.Binding{Offset: 9, Value: b, Literal: intConst(90), Position: 4})
	child.Bind(expr.Binding{Offset: 12, Value: intConst(12)}) // a plain parameter

	if v, ok := child.Specialize(intConst(1)); ok || v.(*values.ConstantValue).Value != int64(1) {
		t.Errorf("a constant specialized: %v %t", v, ok)
	}
	if _, ok := child.Specialize(poolRef("0")); ok {
		t.Error("a reference of no table specialized")
	}
	if len(calls) != 0 || len(child.Pinned()) != 0 {
		t.Fatalf("pins before any specialization: %v %v", calls, child.Pinned())
	}
	if lit, ok := child.Specialize(b); !ok || lit.(*values.ConstantValue).Value != int64(90) {
		t.Fatalf("Specialize(b) = %v %t", lit, ok)
	}
	if lit, ok := child.Specialize(parentRef); !ok || lit.(*values.ConstantValue).Value != int64(10) {
		t.Fatalf("Specialize(parent ref) = %v %t", lit, ok)
	}
	child.Specialize(b) // the callback runs on every pin, the set does not grow
	if want := []int{4, 100, 4}; !slices.Equal(calls, want) {
		t.Errorf("pin callbacks %v, want %v (the parent's own, for its own reference)", calls, want)
	}
	if got := child.Pinned(); !slices.Equal(got, []int{4}) || !child.IsPinned(4) || child.IsPinned(3) {
		t.Errorf("child pinned %v", got)
	}
	if got := parent.Pinned(); !slices.Equal(got, []int{0}) || !parent.IsPinned(0) {
		t.Errorf("parent pinned %v", got)
	}
	// A reference bound after the first Specialize is found too.
	c := poolRef("1")
	child.Bind(expr.Binding{Offset: 30, Value: c, Literal: intConst(300), Position: 7})
	if lit, ok := child.Specialize(c); !ok || lit.(*values.ConstantValue).Value != int64(300) {
		t.Errorf("Specialize of a late reference = %v %t", lit, ok)
	}
}

func TestBindingsPinConstantsPinsEveryReferenceUnderAValue(t *testing.T) {
	t.Parallel()
	var pinned []int
	b := expr.NewBindings(nil, nil, func(p int) { pinned = append(pinned, p) })
	refs := []*values.ConstantObjectValue{poolRef("0"), poolRef("1"), poolRef("2")}
	for i, r := range refs {
		b.Bind(expr.Binding{Offset: i * 3, Value: r, Literal: intConst(int64(i)), Position: i})
	}
	b.PinConstants(values.NewArrayConstructorValue(values.NotNullInt, []values.Value{refs[0], intConst(5), refs[2]}))
	if want := []int{0, 2}; !slices.Equal(b.Pinned(), want) || !slices.Equal(pinned, want) {
		t.Errorf("pinned %v (callbacks %v), want %v", b.Pinned(), pinned, want)
	}
	b.PinConstants(nil)
}

func TestBindingsStream(t *testing.T) {
	t.Parallel()
	s := antlr.NewInputStream("SELECT 1")
	if b := expr.NewBindings(s, nil, nil); b.Stream() != antlr.CharStream(s) {
		t.Error("Stream")
	}
}

func TestBindingsNilTableIsEmpty(t *testing.T) {
	t.Parallel()
	var b *expr.Bindings
	b.Bind(expr.Binding{Offset: 1, Value: intConst(1)}) // does nothing
	b.Pin(3)
	b.PinConstants(poolRef("0"))
	b.EachOwn(func(expr.Binding) { t.Error("EachOwn visited a site of a nil table") })
	b.Each(func(expr.Binding) { t.Error("Each visited a site of a nil table") })
	ref := poolRef("0")
	if v, ok := b.Specialize(ref); ok || v != values.Value(ref) {
		t.Errorf("Specialize on a nil table = %v %t, want its argument", v, ok)
	}
	if _, ok := b.Lookup(1); ok || b.IsBound(1) {
		t.Error("a nil table holds a site")
	}
	if _, ok := b.BoundValue(1); ok {
		t.Error("a nil table has a bound value")
	}
	if b.Len() != 0 || b.Stream() != nil || b.Parent() != nil || b.IsPinned(3) || len(b.Pinned()) != 0 || b.Pinned() == nil {
		t.Errorf("nil table: len %d stream %v parent %v pinned %v", b.Len(), b.Stream(), b.Parent(), b.Pinned())
	}
	if b.Fork(nil) != nil {
		t.Error("Fork of a nil table is not nil")
	}
}

func TestBindingsForkSharesSitesAndNothingElse(t *testing.T) {
	t.Parallel()
	var calls []int
	parent := expr.NewBindings(nil, nil, func(p int) { calls = append(calls, p) })
	pref := poolRef("p")
	parent.Bind(expr.Binding{Offset: 2, Value: pref, Literal: intConst(2), Position: 0})
	parent.Pin(0)
	child := expr.NewBindings(nil, parent, func(p int) { calls = append(calls, 100+p) })
	cref := poolRef("c")
	child.Bind(expr.Binding{Offset: 5, Value: cref, Literal: intConst(5), Position: 1})
	child.Pin(1)
	calls = nil

	f := child.Fork([]int{})
	if len(f.Pinned()) != 0 || !slices.Equal(f.Parent().Pinned(), []int{0}) || f.Len() != 1 || f.Parent().Len() != 1 {
		t.Fatalf("fork: pinned %v, parent pinned %v, len %d/%d", f.Pinned(), f.Parent().Pinned(), f.Len(), f.Parent().Len())
	}
	if lit, ok := f.Specialize(cref); !ok || lit.(*values.ConstantValue).Value != int64(5) {
		t.Fatalf("fork Specialize = %v %t", lit, ok)
	}
	f.Specialize(pref)
	f.Bind(expr.Binding{Offset: 9, Value: intConst(9)})
	if len(calls) != 0 || child.Len() != 1 || !slices.Equal(child.Pinned(), []int{1}) || !slices.Equal(parent.Pinned(), []int{0}) {
		t.Errorf("the fork reached the table: callbacks %v, len %d, pinned %v / %v", calls, child.Len(), child.Pinned(), parent.Pinned())
	}
	if !slices.Equal(f.Pinned(), []int{1}) {
		t.Errorf("fork pinned %v, want [1]", f.Pinned())
	}
}
