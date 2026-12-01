package compiler

import (
	"fmt"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/relapi"
)

// The guards and readers of the DDL compiler, which still reads ANTLR parse
// trees of a statement: the expression walker no longer does.

// rejectWindowedAggregate is the front-end pre-pass every surface that lowers a
// parse tree into a logical plan must run. It exists as one function rather
// than as an `if` repeated per call site because the OVER clause is destroyed
// by lowering: a surface that forgets the check cannot recover the distinction
// later, it can only produce a silently wrong plan. Index DDL is exactly that
// case — `CREATE INDEX i AS SELECT SUM(v) OVER (PARTITION BY g) FROM t` used to
// drop the OVER and PERSIST a global SUM index whose semantics are unrelated to
// the declaration.
func rejectWindowedAggregate(node antlr.Tree) error {
	if err := validateArrayAggCalls(node); err != nil {
		return err
	}
	if windowedAggregateInTree(node) {
		return api.NewError(api.ErrCodeUnsupportedQuery,
			"windowed aggregate (aggregate function with an OVER clause) is not supported")
	}
	return nil
}

// validateArrayAggCalls applies Java's visitAggregateWindowedFunction checks
// that precede argument resolution: aggregator, OVER, LIMIT.
func validateArrayAggCalls(node antlr.Tree) error {
	if node == nil {
		return nil
	}
	if awf, ok := node.(*antlrgen.AggregateWindowedFunctionContext); ok && awf.ARRAY_AGG() != nil {
		if awf.DISTINCT() != nil {
			return api.NewError(api.ErrCodeUnsupportedQuery, "aggregator DISTINCT is not supported")
		}
		if awf.OverClause() != nil {
			return api.NewError(api.ErrCodeUnsupportedQuery, "an OVER clause is not supported for ARRAY_AGG()")
		}
		if err := validateArrayAggOptions(awf); err != nil {
			return err
		}
	}
	for i := 0; i < node.GetChildCount(); i++ {
		if err := validateArrayAggCalls(node.GetChild(i)); err != nil {
			return err
		}
	}
	return nil
}

// validateArrayAggOptions checks ARRAY_AGG's in-call LIMIT, a literal in
// [0, Integer.MAX_VALUE].
func validateArrayAggOptions(awf *antlrgen.AggregateWindowedFunctionContext) error {
	if lc, ok := awf.AggregateLimitClause().(*antlrgen.AggregateLimitClauseContext); ok && lc != nil {
		if _, err := expr.ArrayAggLimit(lc.GetLimit().GetText()); err != nil {
			return err
		}
	}
	return nil
}

// rejectArrayAggOrderBy runs after the logical build, because Java resolves
// the arguments before refusing an in-call ORDER BY.
func rejectArrayAggOrderBy(node antlr.Tree) error {
	if node == nil {
		return nil
	}
	if awf, ok := node.(*antlrgen.AggregateWindowedFunctionContext); ok && awf.ARRAY_AGG() != nil && awf.OrderByClause() != nil {
		return api.NewError(api.ErrCodeUnsupportedQuery, "an ORDER BY clause is not supported for ARRAY_AGG()")
	}
	for i := 0; i < node.GetChildCount(); i++ {
		if err := rejectArrayAggOrderBy(node.GetChild(i)); err != nil {
			return err
		}
	}
	return nil
}

// windowedAggregateInTree reports whether the parse tree contains an aggregate
// function with an OVER clause (a windowed aggregate, e.g. `SUM(v) OVER (PARTITION
// BY g)`). General window functions are unsupported (Java has no general window
// operator either — only the vector ROW_NUMBER QUALIFY case works). Without this
// check the aggregate planner silently DROPS the OVER clause and computes a bare
// aggregate, returning WRONG results (a single SUM instead of per-partition
// window values), so the query is rejected up front.
func windowedAggregateInTree(node antlr.Tree) bool {
	if node == nil {
		return false
	}
	if awf, ok := node.(*antlrgen.AggregateWindowedFunctionContext); ok && awf.OverClause() != nil {
		return true
	}
	for i := 0; i < node.GetChildCount(); i++ {
		if windowedAggregateInTree(node.GetChild(i)) {
			return true
		}
	}
	return false
}

// comparisonOpFromCtx reads the terminal tokens on a ComparisonOperator context
// to identify the operator. Mirrors the grammar:
//
//	= | > | < | >= | <= | <> | != | IS [NOT] DISTINCT FROM
func comparisonOpFromCtx(op antlrgen.IComparisonOperatorContext) (predicates.ComparisonType, error) {
	if op == nil {
		return predicates.ComparisonEquals, fmt.Errorf("comparisonOpFromCtx: nil operator")
	}
	c, ok := op.(*antlrgen.ComparisonOperatorContext)
	if !ok {
		return predicates.ComparisonEquals, fmt.Errorf("comparisonOpFromCtx: unexpected ctx %T", op)
	}
	hasEq := c.EQUAL_SYMBOL() != nil
	hasGt := c.GREATER_SYMBOL() != nil
	hasLt := c.LESS_SYMBOL() != nil
	hasNot := c.EXCLAMATION_SYMBOL() != nil
	// Token order matters — the grammar emits <= as '<' '=', not '=' '<'.
	if c.IS() != nil && c.DISTINCT() != nil && c.FROM() != nil {
		if c.NOT() != nil {
			return predicates.ComparisonNotDistinctFrom, nil
		}
		return predicates.ComparisonIsDistinctFrom, nil
	}
	switch {
	case hasEq && !hasGt && !hasLt && !hasNot:
		return predicates.ComparisonEquals, nil
	case hasNot && hasEq:
		return predicates.ComparisonNotEquals, nil
	case hasLt && hasGt: // <>
		return predicates.ComparisonNotEquals, nil
	case hasLt && hasEq:
		return predicates.ComparisonLessThanOrEq, nil
	case hasGt && hasEq:
		return predicates.ComparisonGreaterThanEq, nil
	case hasLt:
		return predicates.ComparisonLessThan, nil
	case hasGt:
		return predicates.ComparisonGreaterThan, nil
	}
	return predicates.ComparisonEquals, &expr.UnsupportedExpressionShapeError{
		Shape: "ComparisonOperator: " + c.GetText(),
	}
}
