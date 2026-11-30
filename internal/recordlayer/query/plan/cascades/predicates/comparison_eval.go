// Portions derived from FoundationDB Record Layer (Comparisons.java,
// RelOpValue.java, MessageHelpers.java, SemanticException.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package predicates

import (
	"bytes"
	"fmt"
	"strings"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// EvalAgainst is the pure dispatch: given already-evaluated LHS and
// RHS Go-natives, return the Kleene truth value. ComparisonPredicate
// evaluates both sides against the row's eval context and calls
// EvalAgainst — separating eval from dispatch is what lets a
// non-constant RHS (`a = b + 1`) work row-by-row.
func (c Comparison) EvalAgainst(left, right any) (TriBool, error) {
	if c.Type.IsText() {
		return c.evalText(left, right)
	}
	// IS NULL / IS NOT NULL are SQL 2VL: they resolve definitively
	// even when the LHS is NULL, and ignore Operand entirely.
	switch c.Type {
	case ComparisonIsNull:
		if left == nil {
			return TriTrue, nil
		}
		return TriFalse, nil
	case ComparisonIsNotNull:
		if left == nil {
			return TriFalse, nil
		}
		return TriTrue, nil
	}
	switch c.Type {
	case ComparisonIsDistinctFrom, ComparisonNotDistinctFrom:
		return evalDistinctFrom(c.Type, left, right)
	}
	if c.Type == ComparisonIn {
		return evalInList(left, right)
	}
	// DistanceRank comparisons are vector K-NN index predicates: they MUST be
	// lowered to a vector index scan during planning (RowNumberValue
	// transformComparisonMaybe → VectorIndexScanMatchCandidate), never
	// evaluated row-by-row. Reaching here means the planner failed to match the
	// vector index — fail loud rather than silently returning UNKNOWN (which
	// would drop every row and make a broken K-NN query pass green). Loud is
	// an ERROR through Eval's error channel (fails the query and surfaces the
	// diagnosis), not a process panic: an executable plan always has the K-NN
	// lowered (logical_qualify.go rejects un-lowerable K-NN at build time), so
	// reaching here is a planner bug — which must kill the query, not the
	// process — see RFC-087.
	switch c.Type {
	case ComparisonDistanceRankEquals, ComparisonDistanceRankLessThan, ComparisonDistanceRankLessThanOrEq:
		return TriUnknown, fmt.Errorf("DistanceRank comparison %v reached row evaluation: "+
			"vector K-NN predicate was not lowered to a vector index scan during planning (planner bug; malformed plan)", c.Type)
	}
	if left == nil || right == nil {
		return TriUnknown, nil
	}
	// STARTS_WITH needs string LHS + string RHS; typed-mismatch
	// degrades to UNKNOWN per SQL 3VL like the numeric comparators.
	if c.Type == ComparisonStartsWith {
		return evalStartsWith(left, right)
	}
	// LIKE: Java's compareLike (Comparisons.java:284-295) over the pattern
	// record the PatternForLikeValue operand evaluated to.
	if c.Type == ComparisonLike {
		match, err := values.LikeOperation(left, right)
		if err != nil || match == nil {
			return TriUnknown, err
		}
		if match.(bool) {
			return TriTrue, nil
		}
		return TriFalse, nil
	}
	// ARRAY (and record) equality — the EQ/NEQ_ARRAY_ARRAY physical
	// operators (RelOpValue.java:1149-1150): two-valued once both
	// operands are non-NULL (the null check above already returned
	// UNKNOWN otherwise). Only the equality family is defined over
	// composites — ordering over arrays was rejected at plan time, so
	// an ordering op that still meets one here degrades to UNKNOWN
	// exactly as the cmpAny type-mismatch path always did.
	if isCompositeOperand(left) || isCompositeOperand(right) {
		return evalCompositeEquality(c.Type, left, right)
	}
	return evalOrdered(c.Type, left, right)
}

// evalDistinctFrom is IS [NOT] DISTINCT FROM: SQL null-safe (in)equality.
func evalDistinctFrom(t ComparisonType, left, right any) (TriBool, error) {
	// IS [NOT] DISTINCT FROM: SQL null-safe (in)equality — always
	// resolves to TRUE/FALSE, even with NULL on either side. Two
	// NULLs are NOT DISTINCT. One NULL + one non-NULL is DISTINCT.
	bothNull := left == nil && right == nil
	distinct := true
	if bothNull {
		distinct = false
	} else if left != nil && right != nil {
		if isCompositeOperand(left) || isCompositeOperand(right) {
			// ARRAY / record operands: Java's IS_DISTINCT_FROM_ARRAY_ARRAY
			// and NOT_DISTINCT_FROM_ARRAY_ARRAY delegate to the same list
			// equality as EQ (RelOpValue.java:1151-1152).
			distinct = !deepValueEqual(left, right)
		} else if cmp, ok := cmpAny(left, right); ok && cmp == 0 {
			distinct = false
		}
		// Type mismatch keeps distinct=true (they're not equal).
	}
	if t == ComparisonIsDistinctFrom {
		if distinct {
			return TriTrue, nil
		}
		return TriFalse, nil
	}
	if distinct {
		return TriFalse, nil
	}
	return TriTrue, nil
}

// evalInList is IN over a list RHS.
func evalInList(left, right any) (TriBool, error) {
	// IN accepts a list RHS; NULL LHS still degrades to UNKNOWN per
	// SQL 3VL. Empty list never matches. One NULL element + no other
	// match returns UNKNOWN (SQL: `x IN (1, NULL)` → UNKNOWN when
	// x != 1) — covers the common "membership-checked against
	// possibly-NULL-containing set" case.
	if left == nil {
		return TriUnknown, nil
	}
	list, ok := right.([]any)
	if !ok {
		return TriUnknown, nil
	}
	sawNull := false
	for _, elem := range list {
		if elem == nil {
			sawNull = true
			continue
		}
		// A record or array element compares by ordinal
		// (MessageHelpers.compareMessageEquals), as `=` does.
		if _, isMsg := asProtoMessage(left); isMsg || isCompositeOperand(left) {
			if deepValueEqual(left, elem) {
				return TriTrue, nil
			}
			continue
		}
		cmp, ok := cmpAny(left, elem)
		if !ok {
			if isNumericStringMismatch(left, elem) {
				return TriUnknown, &TypeMismatchError{Left: left, Right: elem}
			}
			continue
		}
		if cmp == 0 {
			return TriTrue, nil
		}
	}
	if sawNull {
		return TriUnknown, nil
	}
	return TriFalse, nil
}

// evalStartsWith is STARTS_WITH over string operands.
func evalStartsWith(left, right any) (TriBool, error) {
	ls, lok := left.(string)
	rs, rok := right.(string)
	if !lok || !rok {
		return TriUnknown, nil
	}
	if strings.HasPrefix(ls, rs) {
		return TriTrue, nil
	}
	return TriFalse, nil
}

// evalCompositeEquality is the equality family over ARRAY / record operands.
func evalCompositeEquality(t ComparisonType, left, right any) (TriBool, error) {
	switch t {
	case ComparisonEquals:
		if deepValueEqual(left, right) {
			return TriTrue, nil
		}
		return TriFalse, nil
	case ComparisonNotEquals:
		if deepValueEqual(left, right) {
			return TriFalse, nil
		}
		return TriTrue, nil
	}
	return TriUnknown, nil
}

// evalOrdered is the ordered comparison of two non-NULL scalar operands.
func evalOrdered(t ComparisonType, left, right any) (TriBool, error) {
	cmp, ok := cmpAny(left, right)
	if !ok {
		if isNumericStringMismatch(left, right) {
			return TriUnknown, &TypeMismatchError{Left: left, Right: right}
		}
		return TriUnknown, nil
	}
	var matches bool
	switch t {
	case ComparisonEquals:
		matches = cmp == 0
	case ComparisonNotEquals:
		matches = cmp != 0
	case ComparisonLessThan:
		matches = cmp < 0
	case ComparisonLessThanOrEq:
		matches = cmp <= 0
	case ComparisonGreaterThan:
		matches = cmp > 0
	case ComparisonGreaterThanEq:
		matches = cmp >= 0
	default:
		return TriUnknown, nil
	}
	if matches {
		return TriTrue, nil
	}
	return TriFalse, nil
}

// cmpAny is a total-order comparator over the primitive types the
// predicates exercise: signed-int{8,16,32,64}, int, float{32,64},
// string. Returns (cmp, ok); ok=false signals a genuine type
// mismatch (int vs string, bool, etc.) — the caller degrades to
// UNKNOWN per SQL 3VL.
//
// Numeric promotion matches Java's `functions.CompareValues`: any
// two numeric operands compare by promoting both to int64 (when all
// integral) or float64 (when either side is floating). Keeps the
// common WHERE `int32_col > 18` case from degrading to UNKNOWN just
// because the literal arrived as int64.
func cmpAny(a, b any) (int, bool) {
	if af, bf, ok := promoteFloat(a, b); ok {
		// PREDICATE numeric comparison (=, !=, <, >, <=, >=): SQL/IEEE numeric
		// equality treats -0.0 == +0.0, so `-0.0 >= 0.0` KEEPS the -0.0 row. Go
		// deliberately keeps that row where Java's Double.compare-based `>=` drops
		// it — a documented Go-correct-vs-Java-wrong divergence (RFC-082,
		// double_negative_zero_ge_predicate). This is why the SORT comparator
		// (executor compareValues, which uses values.CompareFloat64 with
		// -0.0 < 0.0 to match FDB tuple / index order) and this PREDICATE comparator
		// MUST differ on signed zero. Check IEEE equality first:
		if af == bf {
			return 0, true // normal-equal AND -0.0 == +0.0 (== is false for NaN)
		}
		// Not IEEE-equal, or a NaN is involved (== is false for NaN). Fall to the
		// Double.compare total order (NaN greatest) so `NaN = x` is not-equal — the
		// fix for cmpAny previously reporting every NaN pair as EQUAL via native
		// `<`/`>`. NaN vs NaN resolves to 0 here (matching Java Double.equals).
		return values.CompareFloat64(af, bf), true
	}
	if c, ok := values.CompareExactInts(a, b); ok {
		return c, true
	}
	if av, ok := a.(string); ok {
		if bv, ok2 := b.(string); ok2 {
			switch {
			case av < bv:
				return -1, true
			case av > bv:
				return 1, true
			default:
				return 0, true
			}
		}
		return 0, false
	}
	// Bool equality: FALSE < TRUE (following SQL's TRUE > FALSE
	// convention). Used by `x = TRUE` / `x = FALSE` from the
	// expression resolver's IS TRUE / IS FALSE desugar.
	if av, ok := a.(bool); ok {
		bv, ok2 := b.(bool)
		if !ok2 {
			return 0, false
		}
		switch {
		case av == bv:
			return 0, true
		case !av && bv: // false < true
			return -1, true
		default: // av && !bv: true > false
			return 1, true
		}
	}
	// Bytes comparison is lexicographic — matches SQL's BINARY / VARBINARY
	// collation and proto `bytes` semantics. Mixed bytes/string degrades
	// to UNKNOWN (type mismatch) on purpose: "abc" (STRING) and
	// []byte{0x61,0x62,0x63} (BYTES) are not interchangeable in SQL.
	if av, ok := a.([]byte); ok {
		bv, ok2 := b.([]byte)
		if !ok2 {
			return 0, false
		}
		return bytes.Compare(av, bv), true
	}
	// UUID comparison. A UUID flows through the value layer as a neutral
	// 16-byte array ([16]byte — matches Java's java.util.UUID; no `tuple`
	// import keeps this package wire-agnostic). Both the record-read path
	// (protoFieldToGo) and the index-entry-read path (normalized off the
	// executor's tuple.UUID) hand us [16]byte, and a promoted comparand
	// (PromoteValue string→UUID) evaluates to [16]byte too. Compare
	// lexicographically — bytes.Compare gives the same unsigned big-endian
	// order the tuple UUID wire encoding uses, so filter-path ordering
	// agrees with index-scan-range ordering.
	if av, ok := a.([16]byte); ok {
		bv, ok2 := b.([16]byte)
		if !ok2 {
			return 0, false
		}
		return bytes.Compare(av[:], bv[:]), true
	}
	return 0, false
}

// isCompositeOperand reports whether an evaluated operand is a
// composite — an ARRAY ([]any) or a record (map[string]any) — i.e. a
// value whose comparison must go through deepValueEqual rather than
// the scalar total-order comparator cmpAny.
func isCompositeOperand(v any) bool {
	switch v.(type) {
	case []any, map[string]any:
		return true
	}
	return false
}

// deepValueEqual is the ARRAY (and nested-record) equality — the Go
// analogue of Java's Comparisons.compareListEquals /
// compareListStartsWith (Comparisons.java:301-333), which back the
// EQ/NEQ/IS_DISTINCT/NOT_DISTINCT _ARRAY_ARRAY physical operators
// (RelOpValue.java:1149-1152). Two-valued by design: once both
// OPERANDS are non-NULL the answer is TRUE or FALSE — element NULLs
// do not propagate UNKNOWN outward (both-NULL elements are EQUAL,
// one-NULL is UNEQUAL, exactly compareListStartsWith's arms).
//
//   - []any (arrays, and array elements that are themselves arrays)
//     compare by length then pairwise recursion — size mismatch is
//     FALSE (compareListEquals's size check), order is significant.
//   - A proto message element — the STAMPED form of a
//     RecordConstructorValue, i.e. an array of tuples on the plan path —
//     compares field-wise by ordinal. Java reaches the same place: the
//     EQ_ARRAY_ARRAY operator (RelOpValue.java:1149) delegates to
//     Comparisons.evalComparison → compareEquals (Comparisons.java:242),
//     whose `toClassWithRealEquals` applies to the two top-level LISTS
//     only and returns them unchanged (the `instanceof List` arm), so
//     the elements are compared by plain Object.equals — which for the
//     DynamicMessage a tuple evaluates to is protobuf's structural
//     AbstractMessage.equals. Go compares structurally for the same
//     reason, and deliberately does not require descriptor IDENTITY the
//     way proto equality does: two structurally identical tuple types
//     can be baked against distinct descriptor instances here. That
//     relaxation is Java's own, not an invention — MessageHelpers
//     .compareMessageEquals:185-203 uses reference equality on the
//     descriptors only as a FAST PATH, and otherwise falls back to a
//     field-by-field loop keyed on ORDINAL, exactly as below.
//     Go is deliberately WIDER than that fallback in one respect: Java
//     verifies the ordinal loop never sees a repeated, map or nested
//     message field (:197-198) and throws if it does, because it only
//     ever reaches that loop for a flat top-level record. Go recurses
//     instead, so a struct element holding a nested array or a nested
//     record compares by the same rules as everywhere else. Wire format
//     is untouched by this — it is a read-side comparison only.
//     Presence is honoured, so a field that is NULL (absent — a nil child
//     is left unset by buildRecordMessage) does not compare equal to one
//     explicitly set to the zero value.
//   - map[string]any (an UNSTAMPED RecordConstructorValue: constant
//     folding before any plan exists, and hand-built test values)
//     compares by key set and pairwise recursion.
//   - Scalar leaves delegate to cmpAny — the same comparator scalar
//     predicates use — so numeric width noise (int32 vs int64 carriers
//     of the same INTEGER element) cannot fabricate inequality. Java
//     uses strict equals here, but its plan-time gate (ported to
//     ResolveComparison) guarantees equal element types, so on
//     reachable inputs the two agree.
func deepValueEqual(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	if av, ok := a.([]any); ok {
		bv, ok2 := b.([]any)
		if !ok2 || len(av) != len(bv) {
			return false
		}
		for i := range av {
			if !deepValueEqual(av[i], bv[i]) {
				return false
			}
		}
		return true
	}
	if av, ok := a.(map[string]any); ok {
		bv, ok2 := b.(map[string]any)
		if !ok2 || len(av) != len(bv) {
			return false
		}
		for k, ae := range av {
			be, present := bv[k]
			if !present || !deepValueEqual(ae, be) {
				return false
			}
		}
		return true
	}
	if am, ok := asProtoMessage(a); ok {
		bm, ok2 := asProtoMessage(b)
		if !ok2 {
			return false
		}
		return recordMessageEqual(am, bm)
	}
	cmp, ok := cmpAny(a, b)
	return ok && cmp == 0
}

// asProtoMessage views a row value as a proto message when it is one. A
// stamped RecordConstructorValue evaluates to a dynamicpb message, and a
// nested non-UUID message field stays raw through ProtoFieldToRowValue, so
// both reach deepValueEqual in this form.
//
// A TYPED-nil message is rejected rather than dereferenced: the interface is
// non-nil so the caller's `a == nil` guard does not catch it, and reading a
// descriptor off it would panic. Rejecting drops such a value to the scalar
// comparator, which declines it — the same not-equal answer this arm gave
// before it existed, and never a crash in library code.
func asProtoMessage(v any) (protoreflect.Message, bool) {
	m, ok := v.(proto.Message)
	if !ok || m == nil {
		return nil, false
	}
	refl := m.ProtoReflect()
	if !refl.IsValid() {
		return nil, false
	}
	return refl, true
}

// recordMessageEqual is structural, presence-aware equality over two record
// messages, compared by ORDINAL. Ordinal is the only sound key here for the
// same reason buildRecordMessage binds positionally: the descriptor's field
// names are the ESCAPED forms, so a name-keyed match would miss any field
// whose identifier the escaper rewrote.
//
// Field values are converted through the same ProtoFieldToRowValue every other
// read uses and then compared by deepValueEqual, so a nested array, a nested
// record and a scalar leaf all follow the rules already established above
// rather than a second, drifting set.
func recordMessageEqual(a, b protoreflect.Message) bool {
	af, bf := a.Descriptor().Fields(), b.Descriptor().Fields()
	if af.Len() != bf.Len() {
		return false
	}
	for i := 0; i < af.Len(); i++ {
		av, aSet := messageFieldRowValue(a, af.Get(i))
		bv, bSet := messageFieldRowValue(b, bf.Get(i))
		if aSet != bSet {
			return false
		}
		if aSet && !deepValueEqual(av, bv) {
			return false
		}
	}
	return true
}

// messageFieldRowValue reads one field as a row value, reporting whether it is
// present at all. A REPEATED field is read before the presence test — an empty
// repeated field is the empty array, not absence — which is the same
// repeated-first rule the row builder applies (Java's
// MessageHelpers.getFieldOnMessage:125).
func messageFieldRowValue(m protoreflect.Message, fd protoreflect.FieldDescriptor) (any, bool) {
	if !fd.IsList() && !fd.IsMap() && !m.Has(fd) {
		return nil, false
	}
	return values.ProtoFieldToRowValue(fd, m.Get(fd)), true
}

// promoteFloat returns (a,b) as float64 when at least one side is
// floating and the other is floating or integral. Pure-integral
// pairs return ok=false so the caller prefers the exact int path.
func promoteFloat(a, b any) (float64, float64, bool) {
	af, aFloat, aNum := values.ToFloat64(a)
	if !aNum {
		return 0, 0, false
	}
	bf, bFloat, bNum := values.ToFloat64(b)
	if !bNum {
		return 0, 0, false
	}
	if !aFloat && !bFloat {
		return 0, 0, false
	}
	return af, bf, true
}
