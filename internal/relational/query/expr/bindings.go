package expr

import (
	"slices"
	"sort"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"github.com/antlr4-go/antlr/v4"
)

// Binding is one bound site of a statement: a prepared-statement parameter or
// a runtime constant, keyed by the byte offset its first byte has in the
// statement's text. A negative literal's site is its '-', as its span and its
// first token are.
type Binding struct {
	// Offset is the byte offset of the site's first byte.
	Offset int
	// Value is what a walk reads at the site: the parameter's constant, or,
	// for a runtime constant, the statement-pool reference (a
	// *values.ConstantObjectValue) that stands for it in cached plans.
	Value values.Value
	// Literal is the constant a pool reference stands for, which a decision
	// made from its value specializes the plan to (see Bindings.Specialize).
	// It is nil for a binding that is not a pool reference.
	Literal values.Value
	// Position is the reference's index in the statement's pool and the
	// ordinal its pin is reported under. It means nothing without Literal.
	Position int
}

// Pooled reports whether Value is a statement-pool reference.
func (b Binding) Pooled() bool { return b.Literal != nil }

// Bindings is a statement's table of bound sites by byte offset: the AST
// walker's replacement for the token-keyed BoundParameter and
// BindSpecializableParameter, which are process-global. A walk looks up a
// LiteralExpr or ParamExpr by Span.Start.Offset.
//
// Layers: a table may sit over a parent. A lookup finds the table's own site
// first, so a pool reference shadows the parameter value it was made from, as
// the later token binding replaces the earlier one. Dropping the table drops
// its sites; the parent is untouched. Nothing is restored.
//
// Pins: Specialize (specialize, keyed by the pool reference) and Pin record that a
// decision depended on a pooled constant's value, and tell the table's pin
// callback, which the statement's planner points at its constraint set.
//
// Lifetime and concurrency: a table is built by the goroutine that plans one
// statement, is used by that goroutine alone while the statement is planned,
// and is garbage once planning ends. It is not safe for concurrent use. After
// the last Bind its read-only methods (Lookup, IsBound, BoundValue, Each, Len)
// may be called from several goroutines, as long as none calls Specialize, Pin
// or PinConstants, which record state.
//
// Nil: every method may be called on a nil table, which is an empty one:
// lookups find nothing, Specialize returns its argument, and Bind, Pin and the
// other recording methods do nothing. A resolver of synthesized text may hold
// one.
//
// A cached parse tree or binding program never holds a table: the values are
// the statement's arguments.
type Bindings struct {
	stream antlr.CharStream
	parent *Bindings
	sites  []Binding // ascending by Offset, one per offset
	onPin  func(position int)
	pinned map[int]struct{}
	byRef  map[*values.ConstantObjectValue]int // index into sites, built by the first Specialize
}

// NewBindings returns an empty table for sites of text read from stream, over
// parent (nil for none). onPin, when not nil, is called with the position of a
// pooled constant each time it is pinned.
func NewBindings(stream antlr.CharStream, parent *Bindings, onPin func(position int)) *Bindings {
	return &Bindings{stream: stream, parent: parent, onPin: onPin}
}

// Stream returns the character stream whose text the offsets are into.
func (b *Bindings) Stream() antlr.CharStream {
	if b == nil {
		return nil
	}
	return b.stream
}

// Parent returns the table this one sits over, or nil.
func (b *Bindings) Parent() *Bindings {
	if b == nil {
		return nil
	}
	return b.parent
}

// Len returns the number of sites the table itself holds, not its parent's.
func (b *Bindings) Len() int {
	if b == nil {
		return 0
	}
	return len(b.sites)
}

// Bind records a site, replacing the table's own site at the same offset. A
// site with a negative offset or a nil Value is ignored. Sites normally arrive
// in increasing offset order, which appends; an earlier one is inserted.
func (b *Bindings) Bind(s Binding) {
	if b == nil || s.Offset < 0 || s.Value == nil {
		return
	}
	b.byRef = nil
	if n := len(b.sites); n == 0 || b.sites[n-1].Offset < s.Offset {
		b.sites = append(b.sites, s)
		return
	}
	i, found := b.search(s.Offset)
	if found {
		b.sites[i] = s
		return
	}
	b.sites = slices.Insert(b.sites, i, s)
}

func (b *Bindings) search(offset int) (int, bool) {
	return slices.BinarySearchFunc(b.sites, offset, func(s Binding, off int) int { return s.Offset - off })
}

// Lookup returns the site at offset, the table's own before its parent's.
func (b *Bindings) Lookup(offset int) (Binding, bool) {
	for t := b; t != nil; t = t.parent {
		if i, ok := t.search(offset); ok {
			return t.sites[i], true
		}
	}
	return Binding{}, false
}

// IsBound reports whether a site starts at offset.
func (b *Bindings) IsBound(offset int) bool {
	_, ok := b.Lookup(offset)
	return ok
}

// BoundValue is BoundParameter by offset: the value a walk reads at offset.
func (b *Bindings) BoundValue(offset int) (values.Value, bool) {
	s, ok := b.Lookup(offset)
	return s.Value, ok
}

// EachOwn calls fn for each site the table itself holds, in increasing offset
// order.
func (b *Bindings) EachOwn(fn func(Binding)) {
	if b == nil {
		return
	}
	for _, s := range b.sites {
		fn(s)
	}
}

// Each calls fn for every site in effect, in increasing offset order within
// each layer, the table's own layer before its parent's. A parent site an own
// site shadows is skipped.
func (b *Bindings) Each(fn func(Binding)) {
	for t := b; t != nil; t = t.parent {
		for _, s := range t.sites {
			if t == b || !b.shadows(s.Offset, t) {
				fn(s)
			}
		}
	}
}

// shadows reports whether a layer above below holds a site at offset.
func (b *Bindings) shadows(offset int, below *Bindings) bool {
	for t := b; t != below; t = t.parent {
		if _, ok := t.search(offset); ok {
			return true
		}
	}
	return false
}

// Specialize is specialize for this table: if v is a pool reference of the
// table (or of its parents), it pins the reference and returns the constant it
// stands for. Any other value is returned as it is, with false.
func (b *Bindings) Specialize(v values.Value) (values.Value, bool) {
	ref, ok := v.(*values.ConstantObjectValue)
	if !ok {
		return v, false
	}
	for t := b; t != nil; t = t.parent {
		if t.byRef == nil {
			t.indexRefs()
		}
		if i, ok := t.byRef[ref]; ok {
			s := t.sites[i]
			t.Pin(s.Position)
			return s.Literal, true
		}
	}
	return v, false
}

func (b *Bindings) indexRefs() {
	b.byRef = make(map[*values.ConstantObjectValue]int)
	for i, s := range b.sites {
		if ref, ok := s.Value.(*values.ConstantObjectValue); ok && s.Pooled() {
			b.byRef[ref] = i
		}
	}
}

// PinConstants is PinConstants for this table: it pins every pool reference
// under v.
func (b *Bindings) PinConstants(v values.Value) {
	values.WalkValue(v, func(n values.Value) bool {
		b.Specialize(n)
		return true
	})
}

// Pin records that the pooled constant at position was pinned and calls the
// pin callback. It is idempotent, and the callback runs every time.
func (b *Bindings) Pin(position int) {
	if b == nil {
		return
	}
	if b.pinned == nil {
		b.pinned = make(map[int]struct{})
	}
	b.pinned[position] = struct{}{}
	if b.onPin != nil {
		b.onPin(position)
	}
}

// Fork returns a copy of the table and its parents that shares their sites and
// nothing else: it has no pin callback, and its own pinned set is pinned, where
// each parent keeps the set it has. The differential harness walks the AST
// against a fork, so that the walk pins no constant of the statement itself.
func (b *Bindings) Fork(pinned []int) *Bindings {
	if b == nil {
		return nil
	}
	f := &Bindings{stream: b.stream, sites: slices.Clone(b.sites)}
	if b.parent != nil {
		f.parent = b.parent.Fork(b.parent.Pinned())
	}
	if len(pinned) > 0 {
		f.pinned = make(map[int]struct{}, len(pinned))
		for _, p := range pinned {
			f.pinned[p] = struct{}{}
		}
	}
	return f
}

// IsPinned reports whether the table's own pooled constant at position was
// pinned.
func (b *Bindings) IsPinned(position int) bool {
	if b == nil {
		return false
	}
	_, ok := b.pinned[position]
	return ok
}

// Pinned returns the positions pinned in the table itself, ascending.
func (b *Bindings) Pinned() []int {
	if b == nil {
		return []int{}
	}
	out := make([]int, 0, len(b.pinned))
	for p := range b.pinned {
		out = append(out, p)
	}
	sort.Ints(out)
	return out
}
