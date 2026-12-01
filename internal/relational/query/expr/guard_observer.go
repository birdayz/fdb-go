package expr

import (
	"sync/atomic"
	"testing"

	"github.com/antlr4-go/antlr/v4"
)

// GuardObserver sees every call of a structural guard the planner answers with
// the AST (ContainsExistsAtomAST and its siblings), for the differential harness
// in exprshadow. name names the guard and tree is its input. paired is false
// when the planner found no AST for the input and answered with the ANTLR
// guard, which is then got. Otherwise got is the AST guard's answer and legacy
// the ANTLR guard's. Both are comparable values.
type GuardObserver func(name string, tree antlr.Tree, paired bool, got, legacy any)

var guardObserver atomic.Pointer[GuardObserver]

// SetGuardObserverForTesting installs o, or removes the observer when o is nil.
// It panics outside a test binary.
func SetGuardObserverForTesting(o GuardObserver) {
	if !testing.Testing() {
		panic("expr.SetGuardObserverForTesting called outside a test binary")
	}
	if o == nil {
		guardObserver.Store(nil)
		return
	}
	guardObserver.Store(&o)
}

// ObserveGuard reports a guard call to the observer, if one is installed, and
// otherwise does nothing: legacy runs only when it is.
func ObserveGuard(name string, tree antlr.Tree, paired bool, got any, legacy func() any) {
	if o := guardObserver.Load(); o != nil {
		(*o)(name, tree, paired, got, legacy())
	}
}
