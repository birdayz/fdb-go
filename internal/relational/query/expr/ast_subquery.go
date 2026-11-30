package expr

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
)

// ASTSubqueryPlanner is SubqueryPlanner for the AST walker: the callback that
// plans the query of an EXISTS or of a scalar subquery and returns what the
// ANTLR walker's planner returns for it.
type ASTSubqueryPlanner interface {
	BuildExists(query ast.QueryExpr) (alias values.CorrelationIdentifier, flowed values.Type, err error)
	BuildScalar(query ast.QueryExpr) (alias values.CorrelationIdentifier, typ values.Type, err error)
}

// SetASTSubqueryPlanner installs the callback the AST walker plans subqueries
// with. With none, a subquery declines with an UnsupportedExpressionShapeError.
func (r *Resolver) SetASTSubqueryPlanner(p ASTSubqueryPlanner) {
	r.astSubqueryPlanner = p
}

// walkScalarSubqueryAST is walkScalarSubquery.
func (r *Resolver) walkScalarSubqueryAST(s *ast.SubqueryExpr, pos walkPos) (values.Value, error) {
	r.hit(famSubquery, pos)
	if r.astSubqueryPlanner == nil {
		return nil, &UnsupportedExpressionShapeError{Shape: "scalar subquery (no SubqueryPlanner)"}
	}
	alias, typ, err := r.astSubqueryPlanner.BuildScalar(s.Query())
	if err != nil {
		return nil, err
	}
	return values.NewScalarSubqueryValue(alias, typ), nil
}

// buildExistsAST is the planner call both EXISTS walks share.
func (r *Resolver) buildExistsAST(e *ast.ExistsExpr, pos walkPos) (*values.ExistsValue, error) {
	r.hit(famSubquery, pos)
	if r.astSubqueryPlanner == nil {
		return nil, &UnsupportedExpressionShapeError{Shape: "EXISTS (no SubqueryPlanner)"}
	}
	alias, flowed, err := r.astSubqueryPlanner.BuildExists(e.Query())
	if err != nil {
		return nil, err
	}
	return values.NewExistsValue(alias, flowed)
}

// walkExistsPredicateAST is walkExistsPredicate.
func (r *Resolver) walkExistsPredicateAST(e *ast.ExistsExpr, pos walkPos) (predicates.QueryPredicate, error) {
	exists, err := r.buildExistsAST(e, pos)
	if err != nil {
		return nil, err
	}
	return predicates.ExistsValueToQueryPredicate(exists), nil
}

// walkExistsValueAST is walkExistsValue: the EXISTS of a SELECT item, a column
// value that reads the existential binding.
func (r *Resolver) walkExistsValueAST(e *ast.ExistsExpr, pos walkPos) (values.Value, error) {
	exists, err := r.buildExistsAST(e, pos)
	if err != nil {
		return nil, err
	}
	return exists, nil
}
