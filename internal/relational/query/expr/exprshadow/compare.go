package exprshadow

import (
	"errors"
	"fmt"
	"strings"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/expr"
	api "fdb.dev/internal/relational/relapi"
)

// ShadowMismatchError reports that the AST walker's result for one walk
// differs from the ANTLR walker's. Legacy and AST are the two renderings; the
// comparison itself was exact, so equal renderings can still differ in a field
// the rendering omits.
type ShadowMismatchError struct {
	SQL    string
	Clause string
	Legacy string
	AST    string
}

func (e *ShadowMismatchError) Error() string {
	return fmt.Sprintf("expr shadow mismatch in %s\n  sql:    %s\n  legacy: %s\n  ast:    %s",
		e.Clause, e.SQL, e.Legacy, e.AST)
}

// ComparePredicates returns nil when legacy and got are structurally equal:
// the same predicate types in the same order with equal operands. It uses
// predicates.StructurallyEqual, which keeps conjunct order and compares each
// operand with values.ValuesStructurallyEqual, not the alias-map semantic
// equality or the order-insensitive predicates.PredicateEquals. Otherwise it
// returns a *ShadowMismatchError for clause of sql.
func ComparePredicates(sql, clause string, legacy, got predicates.QueryPredicate) error {
	if predicates.StructurallyEqual(legacy, got) {
		return nil
	}
	return &ShadowMismatchError{SQL: sql, Clause: clause, Legacy: renderPredicate(legacy), AST: renderPredicate(got)}
}

// CompareValues returns nil when legacy and got have the same length and
// values.ValuesStructurallyEqual holds element by element (a nil entry equals
// only a nil entry). Otherwise it returns a *ShadowMismatchError.
func CompareValues(sql, clause string, legacy, got []values.Value) error {
	if len(legacy) == len(got) {
		equal := true
		for i := range legacy {
			if !values.ValuesStructurallyEqual(legacy[i], got[i]) {
				equal = false
				break
			}
		}
		if equal {
			return nil
		}
	}
	return &ShadowMismatchError{SQL: sql, Clause: clause, Legacy: renderValues(legacy), AST: renderValues(got)}
}

// CompareErrors returns nil when both errors are nil, or both match by key. A
// relational error (*api.Error) is keyed by its code and message. Any other
// error is keyed by the types along its Unwrap chain and its text, except that
// an error whose chain holds an *expr.UnsupportedExpressionShapeError is keyed
// by the types alone: its Shape names the ANTLR context type and is not part of
// the contract. A nil and a non-nil error never match. Otherwise it returns a
// *ShadowMismatchError.
func CompareErrors(sql, clause string, legacy, got error) error {
	l, g := errorKey(legacy), errorKey(got)
	if l == g {
		return nil
	}
	return &ShadowMismatchError{SQL: sql, Clause: clause, Legacy: l, AST: g}
}

func renderPredicate(p predicates.QueryPredicate) string {
	if p == nil {
		return "<nil>"
	}
	return p.Explain()
}

func renderValues(vs []values.Value) string {
	parts := make([]string, len(vs))
	for i, v := range vs {
		if v == nil {
			parts[i] = "<nil>"
		} else {
			parts[i] = values.ExplainValue(v)
		}
	}
	return "[" + strings.Join(parts, ", ") + "]"
}

func errorKey(err error) string {
	if err == nil {
		return "<no error>"
	}
	var re *api.Error
	if errors.As(err, &re) {
		return fmt.Sprintf("code=%s message=%q", re.Code, re.Message)
	}
	var chain []string
	for e := err; e != nil; e = errors.Unwrap(e) {
		chain = append(chain, fmt.Sprintf("%T", e))
	}
	key := strings.Join(chain, ">")
	var shape *expr.UnsupportedExpressionShapeError
	if errors.As(err, &shape) {
		return key
	}
	return fmt.Sprintf("%s %q", key, err.Error())
}
