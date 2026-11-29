// Portions derived from FoundationDB Record Layer (FieldValue.java,
// CastValue.java, ArithmeticValue.java, PromoteValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2024 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package values

import (
	"fmt"
)

// --- QuantifiedObjectValue -----------------------------------------

// QuantifiedObjectValue is the sealed read view of one correlation-bearing
// whole object. Its flowed type is an immutable exact snapshot, not a mutable
// ordinary Type graph retained from the caller.
type QuantifiedObjectValue interface {
	Value
	Correlation() CorrelationIdentifier
	FlowedType() Type
	isQuantifiedObjectValueView()
}

type quantifiedObjectValue struct {
	correlation CorrelationIdentifier
	flowed      *exactType
	// sourceLayout is physical provenance captured defensively from the
	// constructor input. It is excluded from semantic equality/hash and from
	// FlowedType; OrdinalLayout factories are its only execution consumer.
	sourceLayout *qovRecordLayout
}

// NewQuantifiedObjectValue snapshots flowed and returns an exact QOV. The
// ordinary constructor cannot mint the reserved current correlation; current
// handles belong to the checked owner-value builder.
func NewQuantifiedObjectValue(
	correlation CorrelationIdentifier,
	flowed Type,
) (QuantifiedObjectValue, error) {
	if err := checkQOVCorrelation(correlation); err != nil {
		return nil, err
	}
	prototype, err := NewQOVPrototype(flowed)
	if err != nil {
		return nil, err
	}
	return prototype.instantiate(correlation), nil
}

// QOVPrototype is what NewQuantifiedObjectValue derives from a flowed type:
// its exact snapshot and source layout. Deriving it once lets QOVs over the
// same unchanged type skip re-snapshotting it.
type QOVPrototype struct {
	flowed *exactType
	layout *qovRecordLayout
}

// NewQOVPrototype snapshots flowed as NewQuantifiedObjectValue does.
func NewQOVPrototype(flowed Type) (*QOVPrototype, error) {
	handle, err := SnapshotExactType(flowed)
	if err != nil {
		return nil, err
	}
	exact := handle.(*exactType)
	if exact.code == TypeCodeNull || exact.code == TypeCodeRelation {
		return nil, resolutionError(TypeMalformedCode, "qov.flowed", "QOV root must be an object or scalar exact type")
	}
	return &QOVPrototype{flowed: exact, layout: snapshotQOVRecordLayout(flowed)}, nil
}

// QuantifiedObjectValue is NewQuantifiedObjectValue over the prototype's type.
func (p *QOVPrototype) QuantifiedObjectValue(correlation CorrelationIdentifier) (QuantifiedObjectValue, error) {
	if err := checkQOVCorrelation(correlation); err != nil {
		return nil, err
	}
	return p.instantiate(correlation), nil
}

func (p *QOVPrototype) instantiate(correlation CorrelationIdentifier) QuantifiedObjectValue {
	return &quantifiedObjectValue{correlation: correlation, flowed: p.flowed, sourceLayout: p.layout}
}

func checkQOVCorrelation(correlation CorrelationIdentifier) error {
	if correlation.IsZero() {
		return resolutionError(CorrelationZero, "qov.correlation", "correlation is zero")
	}
	if correlation.isCurrent() {
		return resolutionError(CorrelationKindMismatch, "qov.correlation", "current is owner-scoped")
	}
	return nil
}

// AsQuantifiedObjectValue exact-recognizes the package-owned concrete node.
func AsQuantifiedObjectValue(value Value) (QuantifiedObjectValue, bool) {
	qov, ok := value.(*quantifiedObjectValue)
	if !ok || qov == nil || qov.flowed == nil || qov.correlation.IsZero() {
		return nil, false
	}
	return qov, true
}

func (*quantifiedObjectValue) isQuantifiedObjectValueView() {}

func (q *quantifiedObjectValue) Correlation() CorrelationIdentifier {
	return q.correlation
}

func (q *quantifiedObjectValue) FlowedType() Type {
	if q == nil || q.flowed == nil {
		return nil
	}
	return q.flowed.thawShared()
}

// SharedFlowedType is FlowedType WITHOUT the defensive copy, for readers that
// only ask the graph a question and never retain or mutate it.
//
// THE DEFENSIVE COPY IS DELIBERATE AND PINNED (a getter that leaks a mutable
// graph lets a caller rename the carrier's own fields under it), so it stays
// the default and this is the deliberate opt-out — named so a reader has to
// mean it. The opt-out exists because the executor asks the same question once
// per ROW: does this row's shape equal the carrier's. Answering it by
// rebuilding the whole graph made a 20k-row scan allocate ~4M objects
// reconstructing a value that is a pure function of an immutable handle.
//
// Callers must treat the result as READ-ONLY. Use FlowedType anywhere the graph
// is stored, handed onward, or modified.
func SharedFlowedType(value QuantifiedObjectValue) Type {
	exact, ok := value.(*quantifiedObjectValue)
	if !ok || exact == nil || exact.flowed == nil {
		return nil
	}
	return exact.flowed.thawShared()
}

// SharedExactType is SharedFlowedType for a bare exact handle: the thawed
// graph WITHOUT the defensive copy, for readers that only ask it a question.
// Same read-only contract, same reason — see SharedFlowedType.
func SharedExactType(handle ExactTypeHandle) Type {
	exact, ok := handle.(*exactType)
	if !ok || exact == nil {
		return nil
	}
	return exact.thawShared()
}

// FlowedTypesEqual reports whether two quantified object values flow the same
// row type. It is what `left.FlowedType().Equals(right.FlowedType())` asks,
// answered from the immutable exact handles, building NEITHER graph.
//
// The spelling it replaces allocates two complete Type graphs to produce one
// bool, and thaw was the single largest allocator in the planner because of it.
// The handles are already there: a quantified object value IS an exact handle
// plus a correlation, and comparing two handles is a pointer test, then a hash,
// then one bytes.Equal over a canonical encoding.
//
// It is `exactTypesEqual` and NOT handle pointer identity, and the difference is
// the whole reason this function exists rather than being written inline at each
// call site. Identity is strictly STRICTER than Type.Equals: the intern table
// keys on the record and enum NAME, while RecordType.Equals and EnumType.Equals
// deliberately ignore it to match Java. Two Equals-equal rows can therefore hold
// two handles, and an identity test would call them different — a false
// negative, in the direction that changes plans. The canonical encoding
// exact_type.go builds excludes the name precisely because Equals does, which is
// what makes this substitution equal by construction rather than by an argument
// about interning. exact_type_equality_differential_test.go sweeps every ordered
// pair of a type corpus to keep it that way, and fails on 22 pairs if anyone
// "simplifies" this to `==`.
//
// A value that cannot state a flowed row answers FALSE rather than panicking, as
// the expression it replaces did when the LEFT side was unusable — and answered
// false, inconsistently, when the right side was. Every caller here is asking
// whether two rows are the same, and "cannot tell" and "not the same" lead to
// the same fail-safe branch: rebuild, refuse the rewrite, miss the lookup.
func FlowedTypesEqual(left, right QuantifiedObjectValue) bool {
	l, lok := left.(*quantifiedObjectValue)
	r, rok := right.(*quantifiedObjectValue)
	if !lok || !rok || l == nil || r == nil {
		return false
	}
	// The HANDLES are checked separately from the wrappers, and that is not
	// belt-and-braces. exactTypesEqual answers `left == right` for two nils —
	// correct for it, since it is asked whether two handles denote one type and
	// two absences are the same absence. It is the wrong answer HERE, where the
	// question is whether two VALUES flow the same row: a value that cannot
	// state a row has not thereby agreed with another that also cannot.
	// Forwarding without this check made the pair answer TRUE, which is the one
	// direction this API promises never to take.
	if l.flowed == nil || r.flowed == nil {
		return false
	}
	return exactTypesEqual(l.flowed, r.flowed)
}

// FlowedTypeEquals reports whether value flows exactly typ.
//
// The other side is an ordinary Type here — a layout's carrier, a plan's
// declared row, a query result — so there is no second handle to compare
// against and the graph has to be walked. What this avoids is BUILDING one:
// SharedFlowedType hands back the thawed graph cached on the interned handle,
// so the walk runs against a value that is allocated once per interned type for
// the life of the process instead of once per call.
//
// Argument order does not affect the answer. Every Type implementation's Equals
// type-asserts the operand to its own concrete type before comparing anything,
// so all six are symmetric, and a call site that had the ordinary type on the
// left reads the same through here. TestTypeEqualsIsSymmetricOverTheCorpus pins
// that rather than leaving it as a claim, because it is the one property that
// lets these call sites be rewritten without checking each one's orientation.
//
// The result is READ-ONLY on the value's side and this function never lets it
// escape — that is the whole reason the shared graph is safe here while
// FlowedType stays the default everywhere the graph is stored or handed onward.
func FlowedTypeEquals(value QuantifiedObjectValue, typ Type) bool {
	shared := SharedFlowedType(value)
	if shared == nil || typ == nil {
		return false
	}
	return shared.Equals(typ)
}

// FlowedExactType returns value's flowed row as its exact handle, or nil when
// the value cannot state one.
//
// It is the cheap replacement for `value.FlowedType()` at every site that only
// interrogates the row — is there one, what code is it, is it nullable — rather
// than needing an ordinary graph. FlowedType builds that graph, recursively, and
// those sites then read one field off it and drop it.
//
// The nil is an UNTYPED nil, deliberately. Returning the (*exactType)(nil) that
// a bad value carries would give callers a non-nil interface wrapping a nil
// pointer, so the `!= nil` test every one of these sites performs would answer
// TRUE for a value with no row — silently inverting the guard it replaced.
func FlowedExactType(value QuantifiedObjectValue) ExactTypeHandle {
	exact, ok := value.(*quantifiedObjectValue)
	if !ok || exact == nil || exact.flowed == nil {
		return nil
	}
	return exact.flowed
}

// QuantifierFlowsAScalarRow reports whether value is a quantified object value
// whose flowed row is NOT a record — the shape an UNNEST leg over a scalar array
// produces, where the quantifier's "row" is one bare value rather than a struct.
//
// It exists because both callers were spelling the same three-part test inline
// (is it a QOV, can it state a row, is that row a non-record) and the middle
// part is only there to make the third safe. Naming the question keeps the guard
// from being read as redundant and dropped, which would turn "cannot state a
// row" into "flows a scalar row" — the wrong answer, and a silently wrong output
// LABEL rather than a crash.
func QuantifierFlowsAScalarRow(value Value) bool {
	qov, ok := AsQuantifiedObjectValue(value)
	if !ok {
		return false
	}
	// No nil test on the handle: AsQuantifiedObjectValue refuses a value
	// that cannot state a row, so accepting one implies it has a handle.
	// TestAcceptedQuantifiersAlwaysStateARow pins that pairing, because it is
	// an invariant spanning two functions and nothing else observes it.
	return FlowedExactType(qov).Code() != TypeCodeRecord
}

// FlowedRowShapesAgree reports whether two quantified object values denote the
// SAME BOUND ROW, answered from the exact handles. It is
// QuantifiedRowShapesAgree's question — see that function for why the top-level
// nullable bit is excluded from a row's shape and why one alias legitimately
// carries two QOVs differing only there — with neither graph built.
//
// Same relation, not an approximation of it: exactRowShapesAgree is the
// handle-side twin, and every ordered pair of a type corpus is swept in
// exact_type_equality_differential_test.go to keep the two answering alike.
func FlowedRowShapesAgree(left, right QuantifiedObjectValue) bool {
	l, lok := left.(*quantifiedObjectValue)
	r, rok := right.(*quantifiedObjectValue)
	if !lok || !rok || l == nil || r == nil {
		return false
	}
	// Two absent handles are not one row — see FlowedTypesEqual for why the
	// handle check cannot be left to exactRowShapesAgree.
	if l.flowed == nil || r.flowed == nil {
		return false
	}
	return exactRowShapesAgree(l.flowed, r.flowed)
}

// FlowedRowShapeEquals is FlowedRowShapesAgree against an ordinary Type — a
// declared row an executor binding carries, say — where there is no second
// handle to compare with.
//
// It routes the quantifier's side through the SHARED thawed graph, so the walk
// runs against a graph allocated once per interned type rather than once per
// call. That is the whole saving available on this shape; see FlowedTypeEquals.
func FlowedRowShapeEquals(value QuantifiedObjectValue, typ Type) bool {
	shared := SharedFlowedType(value)
	if shared == nil || typ == nil {
		return false
	}
	return QuantifiedRowShapesAgree(shared, typ)
}

// ExactTypesEqual reports whether two exact handles denote the same type. It is
// FlowedTypesEqual for callers that hold bare handles rather than quantifiers —
// an expression's snapshotted target or result type, say — and it exists for the
// same reason: `left.Type().Equals(right.Type())` builds two whole graphs to
// answer a boolean, and both operands were already immutable identities.
//
// Read its contract off exactTypesEqual, not off pointer identity: two handles
// can denote one type and still be two objects, because interning keys on the
// record and enum name that Type.Equals ignores.
//
// Two absent handles are NOT equal, matching FlowedTypesEqual. `Type()` on a nil
// handle yields a nil Type and the comparison it replaces panicked there, so
// there is no prior answer to preserve — and "neither side can state a type" is
// not evidence that they state the same one.
func ExactTypesEqual(left, right ExactTypeHandle) bool {
	l, lok := left.(*exactType)
	r, rok := right.(*exactType)
	if !lok || !rok || l == nil || r == nil {
		return false
	}
	return exactTypesEqual(l, r)
}

// Children returns an empty slice — the quantifier is a leaf in
// the Value tree, with its correlation link being external metadata
// (not a child Value).
func (*quantifiedObjectValue) Children() []Value { return []Value{} }

// Type returns the SHARED thawed graph, read-only. Nullability widening is
// performed once at the quantifier edge, not unconditionally here.
//
// It used to return a fresh copy on every call, defensively, and that copy was
// the largest single object allocation in the planner: `exactType.thaw` at
// 175.7M objects per planner sweep, 11.52% of everything allocated, of which
// this accessor and its two siblings were 73%. Sharing removed 128.9M of them.
//
// The defence it provided was a permission no production code exercised — a
// go/types census over 103 packages found 21 writes into a Type field and every
// one is into a graph its own function had just constructed. What DOES mutate a
// Type is test code, at 60 sites, which is why the immutability gate covers test
// files and not only production sources. RFC-234 carries the census and the
// measurement.
//
// CALLERS MUST TREAT THE RESULT AS READ-ONLY. The graph is cached on an INTERNED
// handle, so a mutation does not corrupt one caller's copy — it corrupts every
// value that flows that shape, process-wide, including across parallel tests.
// That failure mode is not hypothetical: flipping this accessor with the old
// tests in place made one test's mutation reach two unrelated tests through the
// intern table.
//
// FlowedType is the same graph under the name that says which type it is.
func (q *quantifiedObjectValue) Type() Type { return q.FlowedType() }

// Name returns the debug-print kind.
func (*quantifiedObjectValue) Name() string { return "quantifier" }

// Evaluate extracts the row bound to this quantifier's correlation. The
// ordinal row is the sole runtime row; the eval-context shapes this handles:
//
//   - *RowEvalContext — a correlation binding for q.Correlation (an outer
//     quantifier), else the frontier Positional row; nil if neither.
//   - OrdinalRow — a bare frontier PositionalRow IS this quantifier's object.
//   - CorrelationBinder — the row bound to q.Correlation (nil if unbound).
//   - anything else — nil.
//
// Downstream FieldValue / nested-field resolvers then read a specific column off
// the returned row by ordinal.
func (q *quantifiedObjectValue) Evaluate(evalCtx any) (any, error) {
	if evalCtx == nil {
		return nil, nil
	}
	switch ctx := evalCtx.(type) {
	case *RowEvalContext:
		if ctx.Objects != nil {
			value, present, err := ctx.Objects.GetQuantifiedBinding(q)
			if err != nil {
				return nil, err
			}
			if !present {
				return nil, resolutionError(UnboundCorrelation, "qov.binding",
					fmt.Sprintf("exact QOV %q (%s) has no declared runtime binding", q.correlation.Name(), q.FlowedType()))
			}
			return value, nil
		}
		if ctx.Correlations != nil {
			if val, ok := ctx.Correlations.GetCorrelationBinding(q.correlation); ok {
				return val, nil
			}
		}
		// A bare QOV whole-row read resolves to the ordinal Positional row
		// on the frontier (downstream FieldValue reads it by ordinal). No
		// name-keyed fallback exists.
		if ctx.Positional != nil {
			return ctx.Positional, nil
		}
		return nil, nil
	case OrdinalRow:
		// A bare frontier PositionalRow (the posNeedsCtx-false fast path in
		// frontierRowContext flows the ordinal row directly, not wrapped in a
		// RowEvalContext) IS this quantifier's object — the same resolution the
		// *RowEvalContext Positional fallback gives, so a QOV-child FieldValue
		// (`c2.name`) reads its column by ordinal against it.
		return ctx, nil
	case QuantifiedObjectBinder:
		value, present, err := ctx.GetQuantifiedBinding(q)
		if err != nil {
			return nil, err
		}
		if !present {
			return nil, resolutionError(UnboundCorrelation, "qov.binding",
				fmt.Sprintf("exact QOV %q (%s) has no declared runtime binding", q.correlation.Name(), q.FlowedType()))
		}
		return value, nil
	case CorrelationBinder:
		val, ok := ctx.GetCorrelationBinding(q.correlation)
		if !ok {
			return nil, nil
		}
		return val, nil
	}
	return nil, nil
}

// GetCorrelatedTo implements the Correlated interface — returns
// a set containing this quantifier's correlation.
func (q *quantifiedObjectValue) GetCorrelatedTo() map[CorrelationIdentifier]struct{} {
	return map[CorrelationIdentifier]struct{}{q.correlation: {}}
}
