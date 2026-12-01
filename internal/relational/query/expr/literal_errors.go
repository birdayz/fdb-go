// Portions derived from FoundationDB Record Layer (ExpressionVisitor.java,
// SemanticAnalyzer.java, SemanticException.java, BaseVisitor.java,
// and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package expr

import (
	"fmt"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/relapi"
)

// ResolveDecimalText types one decimal literal token as Java's
// ParseHelpers.parseDecimal does (ParseDecimal). An L suffix PINS the width:
// `2L` is LONG, never re-narrowed; INT operands ride the int32-bounded
// arithmetic lane (ADD_II overflow → 22003) where LONG operands return the
// wide value.
func (r *Resolver) ResolveDecimalText(text string) (values.Value, error) {
	lit, err := ParseDecimal(text)
	if err != nil {
		return nil, err
	}
	if v, ok := lit.(int64); ok {
		return &values.ConstantValue{Value: v, Typ: values.NullableLong}, nil
	}
	return r.ResolveConstant(lit)
}

// isNullConstant reports an IN item refused while the list is built: a
// NULL-TYPED item (a parenthesised NULL) or a bound NULL. A NULL of a declared
// type -- `CAST(NULL AS BIGINT)`, which CastValue.inject makes a typed
// NullValue -- is a nullable element, refused only when the list is evaluated,
// as Java's handleArray does (ExpressionVisitor.java:1186-1203), so an empty
// table answers.
func isNullConstant(v values.Value) bool {
	if nv, isNull := v.(*values.NullValue); isNull {
		return nv.Typ == nil || nv.Typ.Code() == values.TypeCodeNull || nv.Typ.Code() == values.TypeCodeUnknown
	}
	cv, isCon := v.(*values.ConstantValue)
	return isCon && cv.Value == nil
}

// errNullArrayElement is Java's SemanticException for a NULL array element
// (the IN list is an array).
func errNullArrayElement() error {
	return api.NewError(api.ErrCodeUnsupportedOperation,
		"The action is currently unsupported An ARRAY value cannot have NULL elements")
}

// InvalidBinaryLiteralError signals a malformed hex or base64 byte
// literal. Should be mapped to SQLSTATE 22F03
// INVALID_BINARY_REPRESENTATION by the caller.
type InvalidBinaryLiteralError struct {
	Text   string
	Reason string
}

func (e *InvalidBinaryLiteralError) Error() string {
	return fmt.Sprintf("invalid binary literal %q: %s", e.Text, e.Reason)
}
