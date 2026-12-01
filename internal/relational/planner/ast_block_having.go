package planner

import (
	"fdb.dev/internal/relational/query/lower"
)

// havingClauses is the walker of sq's HAVING and of the QUALIFY that follows its
// aggregate, each with the node of the AST its context is paired with: an
// aggregated block with no HAVING keeps its QUALIFY as its havingExpr, and the
// block's own QUALIFY node is that one; with both, qualifyAfterAggregate is the
// QUALIFY. The second key has no expression when there is no QUALIFY to follow. A
// block that cannot be paired is the planner's own defect, and fails the plan.
func (sq *selectQuery) havingClauses() (astWalker, lower.Key, lower.Key, error) {
	var none lower.Key
	if err := sq.pairClauses(); err != nil {
		return astWalker{}, none, none, err
	}
	if sq.bound == nil {
		return astWalker{}, none, none, unpaired(sq.havingExpr)
	}
	b := sq.bound.block
	having := lower.Key{Site: sq.havingExpr, Expr: b.Having}
	if sq.havingIsQualify {
		having.Expr = b.Qualify
	}
	var qualify lower.Key
	if sq.qualifyAfterAggregate != nil {
		qualify = lower.Key{Site: sq.qualifyAfterAggregate, Expr: b.Qualify}
	}
	return astWalker{sq.bound.state}, having, qualify, nil
}
