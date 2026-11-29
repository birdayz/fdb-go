// Portions derived from FoundationDB Record Layer (FieldValue.java,
// CastValue.java, ArithmeticValue.java, PromoteValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2024 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package values

import (
	"time"
)

// --- Concrete values ------------------------------------------------

// ConstantValue is a literal. Evaluate returns Value verbatim.
//
// Typ carries the literal's rich Type. NULL constants
// (`Value == nil`) keep Typ for the typed-NULL case (e.g.
// `CAST(NULL AS INT)`); the constructor / call sites set
// the canonical singleton appropriate for the literal's Go
// runtime type.
type ConstantValue struct {
	Value any
	Typ   Type
}

func (c *ConstantValue) Children() []Value         { return []Value{} }
func (c *ConstantValue) Name() string              { return "constant" }
func (c *ConstantValue) Evaluate(any) (any, error) { return c.Value, nil }

// Type returns the constant's rich Type. Nullability is derived
// from Value: nil Value → nullable (a typed NULL literal); non-nil
// Value → NOT NULL (the literal carries a concrete value, so by
// definition can't be NULL). Mirrors Java's
// `LiteralValue.computeReturnType` shape.
//
// The Typ field's own nullability is overridden — callers shouldn't
// have to pre-compute the right NotNull / Nullable singleton; the
// presence/absence of Value is the authoritative signal.
func (c *ConstantValue) Type() Type {
	if c.Typ == nil {
		return UnknownType
	}
	return WithNullability(c.Typ, c.Value == nil)
}

// NullValue is the SQL NULL literal — evaluates to nil regardless
// of context. Not collapsed into ConstantValue{Value: nil} because
// having a dedicated type lets rule matchers check for NULL
// specifically (without also matching `Value: nil` ConstantValues
// that happen to represent a NULL literal in a non-type-annotated
// way).
type NullValue struct {
	Typ Type // type NULL was cast to; UnknownType when unconstrained
}

// NewNullValue constructs a NullValue of the given type.
func NewNullValue(typ Type) *NullValue {
	return &NullValue{Typ: typ}
}

func (*NullValue) Children() []Value         { return []Value{} }
func (*NullValue) Name() string              { return "null" }
func (*NullValue) Evaluate(any) (any, error) { return nil, nil }

// Type returns the typed-NULL annotation (UnknownType when
// unannotated). SQL NULL is always nullable so the result is forced
// to nullable regardless of how the caller stored Typ.
func (n *NullValue) Type() Type {
	if n.Typ == nil {
		return UnknownType
	}
	return WithNullability(n.Typ, true)
}

// ParameterValue is a placeholder for a prepared-statement parameter
// — `?` (positional, Ordinal>=1) or `:name` (named, Ordinal=0).
// Its concrete value is unknown at plan time, so Evaluate returns
// nil unless the eval context implements ParameterBinder. Treated
// as non-constant by IsConstantValue, so constant-fold rules
// decline to fire on `x = ?` / `x = :foo`.
//
// Plan-cache keying: ExplainValue renders a parameter as `?N` /
// `:name`, which means `WHERE x = ?` and `WHERE x = ?` for two
// different bind-values share the same Explain string — the seam a
// future plan cache will key on.
//
// Runtime evaluation goes through the ParameterBinder interface: an
// evalCtx that implements it (RowEvalContext.Binder) resolves the
// binding by ordinal/name; without a binder the value degrades to
// NULL — acceptable only for plan-time / explain-time evaluation.
type ParameterValue struct {
	Ordinal   int    // 1-based positional index; 0 ⇒ named parameter
	ParamName string // populated when Ordinal == 0
	Typ       Type   // UnknownType until upstream type inference fills it
}

// NewParameterValue constructs a positional `?` parameter (1-based).
func NewParameterValue(ordinal int) *ParameterValue {
	return &ParameterValue{Ordinal: ordinal, Typ: UnknownType}
}

// NewNamedParameterValue constructs a named `:name` parameter.
func NewNamedParameterValue(name string) *ParameterValue {
	return &ParameterValue{ParamName: name, Typ: UnknownType}
}

// ParameterBinder is an optional eval-context capability: when
// ParameterValue.Evaluate is called with a context that implements
// this interface, the parameter is resolved to its bound value.
// Otherwise Evaluate returns nil (SQL UNKNOWN), which is the safe
// default for plan-time evaluation where no bindings exist.
type ParameterBinder interface {
	BindParameter(ordinal int, name string) (any, bool)
}

// CorrelationBinder is an optional eval-context capability for
// resolving correlation bindings. When QuantifiedObjectValue.Evaluate
// is called with a context implementing this interface, it resolves the
// correlated row. Mirrors Java's EvaluationContext.getBinding(CORRELATION, alias).
type CorrelationBinder interface {
	GetCorrelationBinding(id CorrelationIdentifier) (any, bool)
}

// RowEvalContext is a composite evaluation context for Value.Evaluate that
// carries the ordinal frontier row plus prepared-statement parameters
// (ParameterBinder), correlation bindings (CorrelationBinder), and pre-evaluated
// scalar subqueries. Pass this when evaluating expressions that mix field
// references, parameters, and correlation bindings (e.g. InJoin explode aliases).
type RowEvalContext struct {
	// Positional is the authoritative ordinal-model row for the non-join
	// frontier — the SOLE runtime row. When non-nil, FieldValue resolution goes
	// through the ordinal path (the plan-time-baked ordinal, resolveOrdinal), a
	// loud OrdinalResolutionError on a miss, NO name resolution. It is the
	// single frontier quantifier's row: an outer correlation still resolves via
	// Correlations first, and only an unbound (frontier) quantifier reference
	// falls through to this row.
	Positional OrdinalRow
	// Objects is the exact-QOV binding authority for an admitted physical
	// evaluation layout. When present, QOV evaluation never falls through to
	// Positional or the alias-only legacy correlation binder.
	Objects          QuantifiedObjectBinder
	Binder           ParameterBinder
	Correlations     CorrelationBinder
	ScalarSubqueries map[CorrelationIdentifier]any // pre-evaluated scalar subquery results
	// Clock supplies the statement-stable CURRENT_TIMESTAMP-family instant
	// (StatementClock). Set from the executor's EvaluationContext so every
	// row of one statement observes the same time; nil falls back to
	// time.Now() per evaluation (the pre-statement-clock behavior).
	Clock StatementClock
}

// StatementNow implements StatementClock by delegating to the carried
// Clock; without one it degrades to the wall clock, which is the
// per-evaluation drift the statement clock exists to prevent — callers
// that need statement stability must set Clock.
func (r *RowEvalContext) StatementNow() time.Time {
	if r.Clock != nil {
		return r.Clock.StatementNow()
	}
	return time.Now().UTC()
}

func (r *RowEvalContext) BindParameter(ordinal int, name string) (any, bool) {
	if r.Binder == nil {
		return nil, false
	}
	return r.Binder.BindParameter(ordinal, name)
}

// DereferenceConstant preserves constant pools through row-context adapters.
func (r *RowEvalContext) DereferenceConstant(alias CorrelationIdentifier, constantID string) (any, bool) {
	if binder, ok := r.Binder.(ConstantDeref); ok {
		return binder.DereferenceConstant(alias, constantID)
	}
	return nil, false
}

func (r *RowEvalContext) GetCorrelationBinding(id CorrelationIdentifier) (any, bool) {
	if r.Correlations == nil {
		return nil, false
	}
	return r.Correlations.GetCorrelationBinding(id)
}

func (*ParameterValue) Children() []Value { return []Value{} }
func (*ParameterValue) Name() string      { return "param" }

// Type returns the parameter's rich Type. Parameter bindings can be
// NULL so the result is forced to nullable regardless of how the
// caller stored Typ.
func (p *ParameterValue) Type() Type {
	if p.Typ == nil {
		return UnknownType
	}
	return WithNullability(p.Typ, true)
}

func (p *ParameterValue) Evaluate(evalCtx any) (any, error) {
	if evalCtx == nil {
		return nil, nil
	}
	if b, ok := evalCtx.(ParameterBinder); ok {
		v, _ := b.BindParameter(p.Ordinal, p.ParamName)
		return v, nil
	}
	return nil, nil
}

// StatementClock is the optional evalCtx capability supplying the
// statement-stable timestamp: SQL fixes CURRENT_TIMESTAMP / CURRENT_DATE
// / CURRENT_TIME per STATEMENT, so every reference inside one statement
// must observe the same instant. Evaluation contexts that carry a
// statement time (the executor's EvaluationContext, the INSERT-VALUES
// fold) implement this; without it the arms fall back to time.Now().
type StatementClock interface {
	StatementNow() time.Time
}

// DependsOnStatementClock reports whether the value tree contains a
// CURRENT_TIMESTAMP-family function — one whose result is defined by
// the statement clock rather than by its (zero) arguments. The executor
// computes this ONCE per operator to decide whether a bare frontier row
// must be wrapped in a clock-bearing RowEvalContext: evaluating such a
// value against a bare OrdinalRow falls back to per-row time.Now() and
// drifts across the rows of one statement, which SQL forbids.
// ReadsConstantPool reports whether v dereferences a statement constant pool,
// which only a RowEvalContext with the statement binder can resolve.
func ReadsConstantPool(v Value) bool {
	found := false
	WalkValue(v, func(n Value) bool {
		if _, ok := n.(*ConstantObjectValue); ok {
			found = true
		}
		return !found
	})
	return found
}

// --- BooleanValue + CastValue -------------------------------------

// BooleanValue is a literal true / false (and NULL when Value is
// nil — SQL UNKNOWN at the Value layer).
//
// NAMING CAVEAT: Java has a `BooleanValue` of the same name but
// it's an INTERFACE (Value→QueryPredicate translation shim), not a
// concrete type. The Go-side concrete is closer to Java's
// `LiteralValue<Boolean>`. The name collision is regrettable but
// the Go code references this concrete type explicitly; rule code
// should not pattern-match on `*BooleanValue` thinking it has
// Java's interface semantics.
type BooleanValue struct {
	Value *bool // nil = UNKNOWN
}

// NewBooleanValue wraps a Go bool.
func NewBooleanValue(v bool) *BooleanValue {
	b := v
	return &BooleanValue{Value: &b}
}

func (*BooleanValue) Children() []Value { return []Value{} }
func (*BooleanValue) Name() string      { return "bool" }

// Type returns the boolean literal's Type — NotNullBoolean for
// concrete TRUE/FALSE; NullableBoolean when Value is nil (the
// SQL UNKNOWN-at-Value-layer case).
func (b *BooleanValue) Type() Type {
	if b.Value == nil {
		return NullableBoolean
	}
	return NotNullBoolean
}

func (b *BooleanValue) Evaluate(any) (any, error) {
	if b.Value == nil {
		return nil, nil
	}
	return *b.Value, nil
}
