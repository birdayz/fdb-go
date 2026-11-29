// Portions derived from FoundationDB Record Layer (FieldValue.java,
// CastValue.java, ArithmeticValue.java, PromoteValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2024 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

// Package values is the Value-tier of the Go Cascades planner port —
// scalar / row-context expressions that compose into predicates,
// projections, and join keys. Mirrors Java's
// `com.apple.foundationdb.record.query.plan.cascades.values` package.
//
// Contents:
//
//   - Value interface (Children, Type, Name, Evaluate) + concrete
//     subtypes: Constant, Field, Arithmetic, Boolean, Cast, Null,
//     Aggregate, QuantifiedObject, Promote, RecordConstructor,
//     Parameter, ScalarFunction, Not.
//   - ExplainValue — SQL-ish renderer used by plan-cache keying and
//     EXPLAIN output.
//   - SimplifyValue — standalone constant-fold over a Value tree
//     (free function; the rule-driven equivalent lives in cascades's
//     `Simplify`).
//   - LiteralValue / ToInt64 / ToFloat64 — coercion helpers
//     promoted from comparisons.go (RFC-025 Phase 1) so both values/
//     and predicates/ can call them without a layering cycle.
//   - CorrelationIdentifier + Correlated — Quantifier-tracking
//     surface used by Values to declare which upstream Quantifier
//     they depend on; rewrite rules consult this when checking
//     correlation-shape preservation.
//   - The Type hierarchy (`type.go`, `type_record.go`, `type_structured.go`,
//     `type_vector.go`, `type_promotion.go`, `type_repository.go`) — the rich `Type`
//     interface + `TypeCode` enum + concrete impls (`PrimitiveType`,
//     `RecordType`, `ArrayType`, `EnumType`, `RelationType`),
//     canonical singletons for every primitive (incl. UUID, VERSION,
//     None, Any), `TypeRepository`, `WithNullability`, the
//     `IsPromotable` / `MaximumType` / `MaximumTypeOfMany`
//     promotion lattice (with structural recursion through ARRAY /
//     RECORD / ENUM / RELATION), and shape predicates (`IsNull`,
//     `IsArray`, …). Every Value impl's `Type()`
//     returns the rich `Type` directly — the legacy `ValueType`
//     enum + `FromValueType` / `ToValueType` bridges are retired.
//
// Imports: nothing else from `internal/recordlayer/query/plan/cascades/...`.
// `predicates/`, `matching/`, and root `cascades` all import this
// package; the dependency arrow points inward to keep cycles out.
package values

// Canonical ISO 8601 layouts of the text every DATE and TIMESTAMP value
// carries: UTC, to the second, fixed width, most significant field first, so
// within the years 0000-9999 text order is instant order.
const (
	timestampLayout = "2006-01-02 15:04:05"
	dateLayout      = "2006-01-02"
)

// The legacy `ValueType` enum (TypeUnknown / TypeInt / TypeString / TypeBool /
// TypeFloat) is retired — every Value impl's Type() returns the rich Type
// directly. Only the members whose NAME MATCHES THEIR VALUE remain as bridge
// vars; TypeString is NullableString and TypeBool is NullableBoolean, so
// neither can mislead.
//
// TypeInt and TypeFloat are gone. Both named one type and were another —
// TypeInt was NullableLong, TypeFloat was NullableDouble — and between them
// they produced eight tests that read as coverage for the type in their name
// while asserting the other one's behaviour, plus a live wrong-rows bug where
// the walker routed `CAST(x AS FLOAT)` through the DOUBLE-coded alias so the
// cast never rounded to binary32. Every use of both meant the wider type and
// now says so. Name the type you mean: NullableInt / NullableLong /
// NullableFloat / NullableDouble.
//
// Legacy bridge retirement: RFC-025.
var (
	// TypeUnknown is the placeholder for "type not yet inferred".
	// Maps to the canonical UnknownType singleton.
	TypeUnknown Type = UnknownType
	// TypeString is the legacy name for STRING — bridged to
	// NullableString.
	TypeString Type = NullableString
	// TypeBool is the legacy name for BOOLEAN — bridged to
	// NullableBoolean. Note BooleanValue's Type() returns
	// NotNullBoolean (literals are NOT NULL); compare via
	// `.Code() != TypeCodeBoolean` when nullability is irrelevant.
	TypeBool Type = NullableBoolean
)

// Value is the root of the Value hierarchy.
// Concrete Values implement Children / Type / Name / Evaluate;
// matchers downcast via type switches / type assertions on the
// concrete Go type.
//
// Java equivalent: `Value extends Correlated<Value>, TreeLike<Value>,
// Typed, ...`. The initial port keeps Children + Type + Name + a
// simple Evaluate since those are the surfaces rules touch. The
// `Correlated.GetCorrelatedTo` contract is declared separately (see
// correlation.go) and implemented by those Values that reference a
// Quantifier; leaf values opt out.
type Value interface {
	// Children returns the immediate sub-Values of this node.
	// Leaf Values return an empty slice (never nil — keeps matcher
	// code free of nil checks).
	Children() []Value
	// Type is the rich result Type of evaluating this Value
	// (the legacy ValueType enum is retired; Type() returns the
	// rich Type directly). Never nil —
	// implementations return UnknownType when the type genuinely
	// isn't known yet.
	Type() Type
	// Name is a debug string for error messages + explain output.
	// Not part of the matcher DSL.
	Name() string
	// Evaluate produces the Go-native value this Value represents
	// against an eval context. Leaf ConstantValue ignores the
	// context; FieldValue looks up its column; ArithmeticValue
	// recurses. The context is opaque (`any`) so different
	// subsystems can pass their own row shape — tests use
	// `map[string]any`.
	//
	// Returns (value, nil) on success — (nil, nil) is SQL NULL.
	// (nil, err) signals a data-dependent runtime error (arithmetic
	// overflow, division by zero, invalid cast, type mismatch);
	// callers propagate it instead of recovering a panic.
	Evaluate(evalCtx any) (any, error)
}

// valueChildren answers v's children without allocating for the SINGLE-child
// shapes, writing the answer into caller-owned scratch.
//
// Children() has to return a slice, so a one-child node allocates one to say so —
// and the package's own recursive walks (WalkValue, ValueSize,
// SemanticEqualsUnderAliasMap, writeSemanticHash) call it on every node of every
// value tree they visit. Measured over a 200-plan IN-list sweep, fieldValue's
// one-element slice alone was 3,277 allocations per plan, and a fused FieldValue
// path is the commonest interior node in a planner value tree.
//
// The returned slice ALIASES scratch, so it is valid only until the caller reuses
// that storage, and a caller that needs to RETAIN the children must ask
// Children() for a slice it owns.
//
// What makes the aliasing safe under recursion is the LENGTH, not per-frame
// storage: the scratch-backed answer is always exactly ONE element, so a `range`
// over it copies that element out before the body can run at all, and a
// recursive call that overwrites the storage cannot change which child the
// caller is holding. A shared scratch was tried as a mutation and every walk
// still visited every node exactly once. That argument expires the moment an arm
// below writes a SECOND element, so the arms are one-child kinds only and
// scratch is a [1]Value rather than a wider array — the type is the guard.
func valueChildren(v Value, scratch *[1]Value) []Value {
	switch typed := v.(type) {
	case *fieldValue:
		if typed.Child == nil {
			return nil
		}
		scratch[0] = typed.Child
		return scratch[:]
	case *CastValue:
		scratch[0] = typed.Child
		return scratch[:]
	case *PromoteValue:
		scratch[0] = typed.Child
		return scratch[:]
	}
	return v.Children()
}

// WalkValue applies visit to every node in v's subtree, pre-order.
// If visit returns false, descent into that node's children is
// skipped (siblings + ancestors continue). Rule authors use this
// for tree-wide searches — e.g. "does any sub-expression reference
// this correlation?" or "does this Value tree contain an aggregate?".
//
// Safe on nil: returns immediately. Mirrors WalkPredicate over the
// Value side of the hierarchy.
func WalkValue(v Value, visit func(Value) bool) {
	if v == nil {
		return
	}
	if !visit(v) {
		return
	}
	var scratch [1]Value
	for _, c := range valueChildren(v, &scratch) {
		WalkValue(c, visit)
	}
}

// ValueSize returns the total node count in v (v + all
// descendants). Counterpart to PredicateSize for the Value tree.
// Rule authors use this to gate expensive rewrites that would
// otherwise explode tree size.
func ValueSize(v Value) int {
	if v == nil {
		return 0
	}
	n := 1
	var scratch [1]Value
	for _, c := range valueChildren(v, &scratch) {
		n += ValueSize(c)
	}
	return n
}

// IsConstantValue reports whether v's Evaluate is row-context-
// independent — its value is known at plan time. True for
// ConstantValue, NullValue, BooleanValue, and any composite whose
// children are all constants (`1 + 2`, `CAST(5 AS STRING)`). False
// for FieldValue / QuantifiedObjectValue / AggregateValue and any
// composite containing them.
//
// Used by code that only acts on fully-foldable operands (e.g. range
// enclosure's compile-time comparand).
func IsConstantValue(v Value) bool {
	return isConstantValue(v, false)
}

// IsConstantExpression also admits statement-pool references: row-independent,
// but their value is known only at execution.
func IsConstantExpression(v Value) bool {
	return isConstantValue(v, true)
}

func isConstantValue(v Value, includeBindings bool) bool {
	if v == nil {
		return false
	}
	switch v.(type) {
	case *ConstantValue, *NullValue, *BooleanValue:
		return true
	case *ConstantObjectValue:
		return includeBindings
	case *fieldValue, *quantifiedObjectValue, *AggregateValue, *ParameterValue,
		*QuantifiedRecordValue, *ExistsValue, *ScalarSubqueryValue,
		*ObjectValue, *UnmatchedAggregateValue,
		*IndexEntryObjectValue, *ParameterObjectValue:
		return false
	}
	// Composite: all children must be constant.
	children := v.Children()
	if len(children) == 0 {
		// Unknown leaf — conservatively not constant.
		return false
	}
	for _, c := range children {
		if !isConstantValue(c, includeBindings) {
			return false
		}
	}
	return true
}

// EvaluateConstant attempts to fold v to a concrete literal at plan
// time. Returns (literal, true) when v is constant (per
// IsConstantValue); (nil, false) otherwise. Safe on nil (returns
// (nil, false)). Useful for rules that want to pre-compute a
// constant sub-expression without writing an `if isConstant { eval
// and wrap }` dance every time.
//
// A data-dependent runtime error from Evaluate (arithmetic overflow,
// division by zero, invalid cast, type mismatch) is reported as "not
// foldable" — (nil, false). This is the plan-time decline-to-fold
// path: the typed runtime-error family now returns via the error
// channel, so the error is swallowed here (leave the node) rather
// than surfacing a query error from the planner.
//
// Genuinely programmer-invariant panics (e.g. an AggregateValue buried
// inside a constant tree that IsConstantValue should have excluded) are
// planner bugs and now surface rather than being silently swallowed —
// the residual recover that masked them has been collapsed.
func EvaluateConstant(v Value) (out any, ok bool) {
	if v == nil || !IsConstantValue(v) {
		return nil, false
	}
	result, err := v.Evaluate(nil)
	if err != nil {
		return nil, false
	}
	return result, true
}

// ContainsAggregate reports whether v has any AggregateValue in its
// subtree. Common gate for rules that only apply to scalar
// expressions — aggregates need the accumulator path, not per-row
// Evaluate.
func ContainsAggregate(v Value) bool {
	found := false
	WalkValue(v, func(n Value) bool {
		if _, ok := n.(*AggregateValue); ok {
			found = true
			return false // stop descent
		}
		return true
	})
	return found
}

// NonEvaluable is the Go-side counterpart to Java's
// `Value.NonEvaluableValue` interface marker. Any Value that
// can't be evaluated at runtime (plan-time-only placeholders like
// AggregateValue, IndexOnlyAggregateValue) implements this marker.
//
// Planner / matcher code can type-assert against this to refuse to
// pass non-evaluable Values to runtime evaluators.
//
// Java's NonEvaluableValue is a true marker interface (no methods);
// the Go equivalent uses one method whose presence (and the implied
// `true` return) IS the marker.
type NonEvaluable interface {
	Value
	IsNonEvaluable() bool
}

// IsNonEvaluable is a helper that any Value can call to check
// whether v is plan-time-only. Avoids type-assertion boilerplate
// in callers.
func IsNonEvaluable(v Value) bool {
	if ne, ok := v.(NonEvaluable); ok {
		return ne.IsNonEvaluable()
	}
	return false
}

// IndexOnly is the Go-side counterpart to Java's
// `Value.IndexOnlyValue` interface marker. Any Value whose result
// can ONLY be produced by an index scan (vs a streaming
// aggregator over the base records) implements this marker.
//
// Used by: RowNumberValue, DistanceRowNumberValue, IndexOnlyAggregateValue.
//
// Planner / matcher code can type-assert against this to refuse to
// optimise paths that would require running the value over a base-
// record scan — they MUST be matched against an index, otherwise
// the plan fails to compile.
type IndexOnly interface {
	Value
	IsIndexOnly() bool
}

// IsIndexOnly is a helper that any Value can call to check whether
// v requires an index scan to produce its result.
func IsIndexOnly(v Value) bool {
	if io, ok := v.(IndexOnly); ok {
		return io.IsIndexOnly()
	}
	return false
}
