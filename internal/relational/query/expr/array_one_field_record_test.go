package expr_test

import (
	"errors"
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/relapi"
)

// `[(c)]` is an ARRAY of a one-field RECORD. Every function argument is
// flattened (SqlFunctionCatalog.flattenRecordWithOneField), and the flatten
// recurses through the array: it collapses the record element to the scalar c
// and then rebuilds the array, whose element type is still the record. Java's
// LightArrayConstructorValue.withChildren cannot promote a scalar to a record
// (PromoteValue.inject), so the query fails with SemanticException
// INCOMPATIBLE_TYPE, 22000 "A value cannot be assigned to a variable …".
// Go's rebuild used to fail with a nil Value that walkFunctionOperand passed on
// as (nil, nil), and the predicate lift dereferenced it.
//
// Measured against the live JVM in
// conformance/array_one_field_record_java_probe_test.go.
const incompatibleTypeMessage = "A value cannot be assigned to a variable because the type of the value " +
	"does not match the type of the variable and cannot be promoted to the type of the variable."

func TestWalkPredicate_ArrayOfOneFieldRecord_FlattenedArgumentIsIncompatibleType(t *testing.T) {
	t.Parallel()
	for _, where := range []string{
		// Operands of the comparison family.
		"[(id)] = [(id)]",
		"[(id)] = [(1)]",
		"[(id)] = [id]",
		"[id] = [(id)]",
		"[(id)] < [(id)]",
		"[(id)] IS NULL",
		"[(id)] IS NOT DISTINCT FROM [(id)]",
		"[(id)] BETWEEN [(id)] AND [(id)]",
		"[(id)] IN ([(id)])",
		"id IN ([(id)], [(id)])",
		// Logical operators, whose operand is the array itself or a predicate over it.
		"NOT [(id)]",
		"[(id)] AND id = 1",
		"id = 1 OR [(id)]",
		"id = 1 AND [(id)] = [(id)]",
		"id = 1 OR [(id)] = [(id)]",
		// Arithmetic, a subscript base and a function argument.
		"[(id)] + 1 = 2",
		"[(id)][1] = 1",
		"([(id)])[1] = 1",
		"ABS([(id)]) = 1",
		"COALESCE([(id)], [(id)]) = [(id)]",
		// A parenthesised condition is read as the condition (Go-only,
		// DIVERGENCES.md "Parenthesized WHERE condition"), so it flattens.
		"([(id)])",
		"(([(id)]))",
		"NOT ([(id)])",
		// The rebuild of a PromoteValue over the collapsed element is refused too.
		"[(1), (2.5)] = [(1), (2.5)]",
		"NOT [(1), (2.5)]",
		"([(1), (2.5)])",
		// Every operand is walked before the flatten of the first is reported
		// in Java; Go flattens as it walks (DIVERGENCES.md), so the unresolved
		// name does not come first.
		"[(id)] = nosuch",
	} {
		t.Run(where, func(t *testing.T) {
			t.Parallel()
			a, s := buildScope(t)
			r := expr.New(a, s)
			ctx := parseFirstWhereExpr(t, "SELECT * FROM users WHERE "+where)

			pred, err := walkPredicateCtx(r, ctx)
			if pred != nil {
				t.Fatalf("a flattened array of a one-field record cannot yield a predicate, got %v", pred)
			}
			assertAPIError(t, err, api.ErrCodeCannotConvertType, incompatibleTypeMessage)
		})
	}
}

// A bare array is nobody's function argument, so nothing flattens it and Java's
// answer is the boolean-typing error, not the promotion failure.
func TestWalkPredicate_ArrayOfOneFieldRecord_BareIsNotBoolean(t *testing.T) {
	t.Parallel()
	for _, where := range []string{"[(id)]", "[(1), (2.5)]", "[((id))]"} {
		t.Run(where, func(t *testing.T) {
			t.Parallel()
			a, s := buildScope(t)
			r := expr.New(a, s)
			ctx := parseFirstWhereExpr(t, "SELECT * FROM users WHERE "+where)

			pred, err := walkPredicateCtx(r, ctx)
			if pred != nil {
				t.Fatalf("a bare array is not a predicate, got %v", pred)
			}
			var apiErr *api.Error
			if !errors.As(err, &apiErr) || apiErr.Code != api.ErrCodeDatatypeMismatch {
				t.Fatalf("want %s, got %v", api.ErrCodeDatatypeMismatch, err)
			}
		})
	}
}

// A CASE condition is no operand of NOT, AND or OR, so a bare array there is
// not flattened either: it is not a boolean, and the value walk that follows
// the failed predicate walk reports the first failure (walkCaseCondition).
func TestWalkExpression_ArrayOfOneFieldRecord_CaseCondition(t *testing.T) {
	t.Parallel()
	a, s := buildScope(t)
	r := expr.New(a, s)
	v, err := walkExpressionCtx(r, parseFirstWhereExpr(t, "SELECT * FROM users WHERE CASE WHEN [(id)] THEN 1 END"))
	if v != nil {
		t.Fatalf("got a value %v", v)
	}
	var apiErr *api.Error
	if !errors.As(err, &apiErr) || apiErr.Code != api.ErrCodeDatatypeMismatch {
		t.Fatalf("want %s, got %v", api.ErrCodeDatatypeMismatch, err)
	}
}

// The value walk has the same flatten: a function argument over the array fails
// with the same verdict, and the projection of the array alone is untouched.
func TestWalkExpression_ArrayOfOneFieldRecord(t *testing.T) {
	t.Parallel()
	a, s := buildScope(t)
	r := expr.New(a, s)

	for _, e := range []string{"ABS([(id)])", "[(id)] + 1", "[(id)][1]"} {
		v, err := walkExpressionCtx(r, parseFirstWhereExpr(t, "SELECT * FROM users WHERE "+e))
		if v != nil {
			t.Fatalf("%s: got a value %v", e, v)
		}
		assertAPIError(t, err, api.ErrCodeCannotConvertType, incompatibleTypeMessage)
	}

	v, err := walkExpressionCtx(r, parseFirstWhereExpr(t, "SELECT * FROM users WHERE [(id)]"))
	if err != nil {
		t.Fatalf("a projected array of a one-field record has no argument to flatten: %v", err)
	}
	arr, ok := v.(*values.ArrayConstructorValue)
	if !ok {
		t.Fatalf("got %T, want the array constructor", v)
	}
	if _, isRecord := arr.Elements[0].(*values.RecordConstructorValue); !isRecord {
		t.Fatalf("the element must stay a one-field record, got %T", arr.Elements[0])
	}
}

// Controls: an array of scalars and an array of a TWO-field record flatten to
// themselves, so the verdicts above come from the one-field collapse alone.
func TestWalkPredicate_ArrayControls_Succeed(t *testing.T) {
	t.Parallel()
	for _, where := range []string{
		"[id] = [id]",
		"[(id, id)] = [(id, id)]",
		"[id][1] = 1",
	} {
		t.Run(where, func(t *testing.T) {
			t.Parallel()
			a, s := buildScope(t)
			r := expr.New(a, s)
			pred, err := walkPredicateCtx(r, parseFirstWhereExpr(t, "SELECT * FROM users WHERE "+where))
			if err != nil || pred == nil {
				t.Fatalf("control must walk: pred=%v err=%v", pred, err)
			}
		})
	}
}

func assertAPIError(t *testing.T, err error, code api.ErrorCode, message string) {
	t.Helper()
	var apiErr *api.Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("want *api.Error %s, got %T %v", code, err, err)
	}
	if apiErr.Code != code || apiErr.Message != message {
		t.Fatalf("got %s %q, want %s %q", apiErr.Code, apiErr.Message, code, message)
	}
}
