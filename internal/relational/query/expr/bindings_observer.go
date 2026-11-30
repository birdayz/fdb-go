package expr

import (
	"sync/atomic"
	"testing"

	"github.com/antlr4-go/antlr/v4"
)

// BindingsObserver sees every statement's Bindings while its token bindings are
// in force, for the differential harness in exprshadow, which compares the two.
// tree is the parse tree the table was built over.
type BindingsObserver struct {
	// Bound runs once the table is built and its sites are bound to tokens.
	Bound func(b *Bindings, tree antlr.Tree)
	// Released runs just before the token bindings are removed.
	Released func(b *Bindings, tree antlr.Tree)
}

var bindingsObserver atomic.Pointer[BindingsObserver]

// SetBindingsObserverForTesting installs o, or removes the observer when o is
// nil. It panics outside a test binary, so production never runs the hook: a
// statement then pays one atomic load and a nil check.
func SetBindingsObserverForTesting(o *BindingsObserver) {
	if !testing.Testing() {
		panic("expr.SetBindingsObserverForTesting called outside a test binary")
	}
	bindingsObserver.Store(o)
}

// ObserveBound reports a statement's table as in force. A nil table is not
// reported.
func ObserveBound(b *Bindings, tree antlr.Tree) {
	if o := bindingsObserver.Load(); o != nil && o.Bound != nil && b != nil {
		o.Bound(b, tree)
	}
}

// ObserveReleased reports a statement's table as about to be released.
func ObserveReleased(b *Bindings, tree antlr.Tree) {
	if o := bindingsObserver.Load(); o != nil && o.Released != nil && b != nil {
		o.Released(b, tree)
	}
}
