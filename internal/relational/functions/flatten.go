// Portions derived from FoundationDB Record Layer (SqlFunctionCatalog.java,
// SemanticAnalyzer.java, BaseVisitor.java, ExpressionVisitor.java,
// and others),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package functions

import (
	"errors"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/relapi"
)

// FlattenRecordWithOneField is Java's
// SqlFunctionCatalog.flattenRecordWithOneField (SqlFunctionCatalog.java:98-108).
//
// WHY IT EXISTS. SQL's grammar gives `(expr)` and a one-element record literal
// the SAME parse: there is no one-tuple literal syntax to tell them apart, so
// the parser cannot decide. Java resolves the ambiguity by POSITION instead of
// by parse, and the split is the whole design:
//
//   - the record constructor ALWAYS builds a record — ExpressionVisitor's
//     visitRecordConstructor (ExpressionVisitor.java:918-925) goes straight to
//     RecordConstructorValue.ofColumns with no one-element unwrap, which is why
//     `SELECT (1 + 2)` is a one-field STRUCT and `SELECT ((1 + 2))` nests twice;
//   - every FUNCTION ARGUMENT is then flattened back down by this function, which
//     is why `(3 + 4) * 5` multiplies by the scalar 7 and not by a record. Java
//     states the precedence outright: when a value can be read as a single-item
//     record or as the value itself, "the precedence is always given to the
//     latter" (SqlFunctionCatalog.java:88-92).
//
// So a parenthesised scalar survives as a record only where nothing consumes it
// as an argument — projection position. That is not a quirk to be normalised
// away; it is the observable difference between the two positions.
//
// WHERE IT APPLIES. Java hangs it off resolveScalarFunction's argument mapping
// (SemanticAnalyzer.java:991-994, :1109, :1121, :1166), and BaseVisitor's
// resolveFunction (BaseVisitor.java:253-261) defaults flattenSingleItemRecords
// to true. Because ExpressionVisitor routes arithmetic (:731), comparison
// (:699), bitwise (:691), logical (:509), NOT (:501), IS NULL (:581), LIKE
// (:615), IN (:627) and BETWEEN (:716-722) all through resolveFunction, every
// one of those operand positions flattens.
//
// THE ONE OPT-OUT is flattenSingleItemRecords=false, passed only to the
// `__internal_array` that builds the row list of the VALUES and inline-table
// paths (QueryVisitor.java:720 and :802). There a one-column row MUST stay a
// row: flattening it would turn `VALUES (1), (2)` into a bare element list and
// destroy the row structure the explode depends on. Callers on that path must
// therefore NOT call this function.
//
// The recursion has two arms, exactly as Java does: a one-field record collapses
// to its single element and is re-examined (so nested parens peel completely),
// and any other node rebuilds itself with flattened children (so a record buried
// under an array or a cast is still reached).
//
// THE REBUILD CAN FAIL, and the failure is Java's: an array constructor keeps its
// element type, so collapsing `[(id)]`'s record element to the scalar id makes
// LightArrayConstructorValue.withChildren promote a scalar to a record, and
// PromoteValue.inject refuses (SemanticException INCOMPATIBLE_TYPE, 22000 "A value
// cannot be assigned to a variable …"; measured in
// conformance/array_one_field_record_java_probe_test.go). That is returned as an
// error, never as a nil Value: a caller that receives (nil, nil) has nothing to
// distinguish it from "no value".
func FlattenRecordWithOneField(v values.Value) (values.Value, error) {
	if v == nil {
		return nil, nil
	}
	if rc, ok := v.(*values.RecordConstructorValue); ok && len(rc.Fields) == 1 {
		return FlattenRecordWithOneField(rc.Fields[0].Value)
	}
	children := v.Children()
	if len(children) == 0 {
		return v, nil
	}
	newChildren := make([]values.Value, len(children))
	changed := false
	for i, c := range children {
		flat, err := FlattenRecordWithOneField(c)
		if err != nil {
			return nil, err
		}
		newChildren[i] = flat
		if flat != c {
			changed = true
		}
	}
	// Returning v untouched when nothing moved is not just an allocation
	// saving: values.WithChildren returns the node with its ORIGINAL children
	// for any concrete type its switch does not recognise, so rebuilding
	// unconditionally would silently drop nothing here but would make the
	// no-op case depend on that switch's completeness.
	if !changed {
		return v, nil
	}
	rebuilt, err := values.WithChildrenChecked(v, newChildren)
	if err != nil {
		return nil, flattenRebuildError(err)
	}
	if rebuilt == nil {
		return nil, api.NewError(api.ErrCodeInternalError,
			"flattening a one-field record produced no value")
	}
	return rebuilt, nil
}

// incompatibleTypeMessage is Java's SemanticException INCOMPATIBLE_TYPE text.
const incompatibleTypeMessage = "A value cannot be assigned to a variable because the type of the value does not match the type of the variable and cannot be promoted to the type of the variable."

// flattenRebuildError is the verdict for a node that cannot be rebuilt around
// its flattened children. A result type the new children cannot be promoted to
// is Java's INCOMPATIBLE_TYPE: an array constructor refuses an element
// (ReanchorResultTypeMismatch) and a PromoteValue refuses its new child
// (*values.PromotionError), as PromoteValue.inject does. On this rebuild path a
// PromotionError can only come from NewPromoteValueChecked over a non-nil
// flattened child, so in practice it is a type refusal; its other, internal
// reasons are not expected here. Anything else is not a user error.
func flattenRebuildError(err error) error {
	var res *values.ResolutionError
	var promotion *values.PromotionError
	if (errors.As(err, &res) && res.Code() == values.ReanchorResultTypeMismatch) || errors.As(err, &promotion) {
		return api.WrapError(api.ErrCodeCannotConvertType, incompatibleTypeMessage, err)
	}
	return api.WrapError(api.ErrCodeInternalError, "internal error", err)
}
