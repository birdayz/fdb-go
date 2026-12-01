// Portions derived from FoundationDB Record Layer (ExpressionVisitor.java,
// SemanticAnalyzer.java, SemanticException.java, BaseVisitor.java,
// and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package expr

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/relapi"
)

// refuseUntypedEmptyArrayElement is the INTERNAL_ERROR Java raises for an
// array literal with an element of type NONE: the untyped empty array `[]` as
// an element (ExpressionVisitor.handleArray, then ArrayFn's injectPromotions
// calling None.withNullability(true), whose Verify fails; ExceptionUtil maps the
// VerifyException to INTERNAL_ERROR).
func refuseUntypedEmptyArrayElement(children []values.Value) error {
	for _, c := range children {
		if isNoneType(c.Type()) {
			return untypedEmptyArrayElementError()
		}
	}
	return nil
}

// foldElementType is one step of the array literal's element type fold, Java's
// Type.maximumType of the type so far and the next element's. Where Java's
// maximumType throws on its Verify of an unresolved side (the untyped empty
// array's NONE, met outside its NONE arms), the literal is INTERNAL_ERROR
// (XX000); where it has no result, SemanticException INCOMPATIBLE_TYPE,
// CANNOT_CONVERT_TYPE.
func foldElementType(a, b values.Type) (values.Type, error) {
	if maximumThrows(a, b) {
		return nil, untypedEmptyArrayElementError()
	}
	if next := values.MaximumType(a, b); next != nil {
		return next, nil
	}
	return nil, api.NewErrorf(api.ErrCodeCannotConvertType,
		"could not resolve a common element type for the array literal")
}

// maximumThrows reports whether Java's Type.maximumType of a and b throws on
// the Verify of an unresolved NONE side, following its recursion:
//   - NONE beside an ARRAY is its NONE arm, a result; NONE beside anything else,
//     NONE included (Java has no NONE-to-NONE promotion), reaches the Verify;
//   - two non-erased arrays recurse into their element types;
//   - two records of one arity recurse field by field, in order, and stop at the
//     first field pair without a maximum (Java returns null there).
//
// Different codes otherwise return null or promote without reaching NONE.
func maximumThrows(a, b values.Type) bool {
	if a == nil || b == nil {
		return false
	}
	if isNoneType(a) || isNoneType(b) {
		other := b
		if isNoneType(b) {
			other = a
		}
		return isNoneType(other) || other.Code() != values.TypeCodeArray
	}
	if a.Code() != b.Code() {
		return false
	}
	switch a.Code() {
	case values.TypeCodeArray:
		aa, ok1 := a.(*values.ArrayType)
		ab, ok2 := b.(*values.ArrayType)
		return ok1 && ok2 && !aa.IsErased() && !ab.IsErased() && maximumThrows(aa.ElementType, ab.ElementType)
	case values.TypeCodeRecord:
		ra, ok1 := a.(*values.RecordType)
		rb, ok2 := b.(*values.RecordType)
		if !ok1 || !ok2 || len(ra.Fields) != len(rb.Fields) {
			return false
		}
		for i := range ra.Fields {
			fa, fb := ra.Fields[i].FieldType, rb.Fields[i].FieldType
			if maximumThrows(fa, fb) {
				return true
			}
			if values.MaximumType(fa, fb) == nil {
				return false
			}
		}
	}
	return false
}

func isNoneType(t values.Type) bool { return t != nil && t.Code() == values.TypeCodeNone }

func untypedEmptyArrayElementError() error {
	return api.NewError(api.ErrCodeInternalError, "an untyped empty array cannot be an element of an array literal")
}
