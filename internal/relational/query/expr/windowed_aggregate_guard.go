package expr

import (
	"github.com/antlr4-go/antlr/v4"

	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/relapi"
)

// RejectWindowedAggregate is the front-end pre-pass every surface that lowers a
// parse tree into a logical plan must run. It exists as one function rather
// than as an `if` repeated per call site because the OVER clause is destroyed
// by lowering: a surface that forgets the check cannot recover the distinction
// later, it can only produce a silently wrong plan. Index DDL is exactly that
// case — `CREATE INDEX i AS SELECT SUM(v) OVER (PARTITION BY g) FROM t` used to
// drop the OVER and PERSIST a global SUM index whose semantics are unrelated to
// the declaration.
func RejectWindowedAggregate(node antlr.Tree) error {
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
		if _, _, err := ArrayAggOptions(awf); err != nil {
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

// RejectArrayAggOrderBy runs after the logical build, because Java resolves
// the arguments before refusing an in-call ORDER BY.
func RejectArrayAggOrderBy(node antlr.Tree) error {
	if node == nil {
		return nil
	}
	if awf, ok := node.(*antlrgen.AggregateWindowedFunctionContext); ok && awf.ARRAY_AGG() != nil && awf.OrderByClause() != nil {
		return api.NewError(api.ErrCodeUnsupportedQuery, "an ORDER BY clause is not supported for ARRAY_AGG()")
	}
	for i := 0; i < node.GetChildCount(); i++ {
		if err := RejectArrayAggOrderBy(node.GetChild(i)); err != nil {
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
