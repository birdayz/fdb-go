package expr

import (
	"errors"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/functions"
	"fdb.dev/internal/relational/relapi"
)

// walkCaseAST is walkCaseFunctionCall and walkSimpleCaseFunctionCall: the
// alternatives walk in source order, each a condition and then its consequent,
// and the ELSE comes last. The two forms differ in how an arm is read, as in the
// ANTLR walker.
func (r *Resolver) walkCaseAST(c *ast.CaseExpr, pos walkPos) (values.Value, error) {
	r.hit(famCase, pos)
	whens := c.Whens()
	implications := make([]values.Value, 0, len(whens)+1)
	alternatives := make([]values.Value, 0, len(whens)+1)
	var err error
	if c.Subject() != nil {
		implications, alternatives, err = r.walkSimpleCaseArmsAST(c, implications, alternatives)
	} else {
		implications, alternatives, err = r.walkSearchedCaseArmsAST(c, implications, alternatives)
	}
	if err != nil {
		return nil, err
	}
	selector := values.NewConditionSelectorValue(implications)
	typ := caseResultType(alternatives)
	return values.NewPickValue(selector, promoteTemporalBranches(alternatives, typ), typ), nil
}

// walkSearchedCaseArmsAST walks CASE WHEN cond THEN val ... [ELSE val]: a
// condition is a predicate, an arm a function argument.
func (r *Resolver) walkSearchedCaseArmsAST(c *ast.CaseExpr, implications, alternatives []values.Value) ([]values.Value, []values.Value, error) {
	for _, w := range c.Whens() {
		cond, err := r.walkCaseConditionAST(w.Cond())
		if err != nil {
			return nil, nil, err
		}
		implications = append(implications, cond)
		cons, err := r.walkCaseConsequentAST(w.Then())
		if err != nil {
			return nil, nil, err
		}
		alternatives = append(alternatives, cons)
	}
	if c.Else() != nil {
		implications = append(implications, values.NewBooleanValue(true))
		elseVal, err := r.walkCaseConsequentAST(c.Else())
		if err != nil {
			return nil, nil, err
		}
		alternatives = append(alternatives, elseVal)
	}
	return implications, alternatives, nil
}

// walkSimpleCaseArmsAST walks CASE subject WHEN val THEN res ... [ELSE res]:
// the subject first, each WHEN compared with it for equality as it is walked,
// and every operand a function argument.
func (r *Resolver) walkSimpleCaseArmsAST(c *ast.CaseExpr, implications, alternatives []values.Value) ([]values.Value, []values.Value, error) {
	discriminator, err := r.flattenedExpressionAST(c.Subject())
	if err != nil {
		return nil, nil, err
	}
	for _, w := range c.Whens() {
		whenVal, err := r.flattenedExpressionAST(w.Cond())
		if err != nil {
			return nil, nil, err
		}
		eqPred, err := r.ResolveComparison(predicates.ComparisonEquals, discriminator, whenVal)
		if err != nil {
			return nil, nil, err
		}
		implications = append(implications, &predicateValue{pred: eqPred})
		cons, err := r.flattenedExpressionAST(w.Then())
		if err != nil {
			return nil, nil, err
		}
		alternatives = append(alternatives, cons)
	}
	if c.Else() != nil {
		implications = append(implications, values.NewBooleanValue(true))
		elseVal, err := r.flattenedExpressionAST(c.Else())
		if err != nil {
			return nil, nil, err
		}
		alternatives = append(alternatives, elseVal)
	}
	return implications, alternatives, nil
}

// walkCaseConsequentAST is walkCaseConsequent.
func (r *Resolver) walkCaseConsequentAST(e ast.Expr) (values.Value, error) {
	v, err := r.walkExpressionInnerAST(e, posOperand)
	if err != nil {
		return nil, err
	}
	return functions.FlattenRecordWithOneField(v)
}

// flattenedExpressionAST is flattenedExpression.
func (r *Resolver) flattenedExpressionAST(e ast.Expr) (values.Value, error) {
	v, err := r.walkExpressionInnerAST(e, posPredicate)
	if err != nil {
		return nil, err
	}
	return functions.FlattenRecordWithOneField(v)
}

// walkCaseConditionAST is walkCaseCondition: the condition of a searched CASE is
// read as a predicate first, and as a value only when the predicate walk
// declines. A DATATYPE_MISMATCH is an answer, not a decline, and the error of a
// value walk that fails too is the predicate walk's.
func (r *Resolver) walkCaseConditionAST(e ast.Expr) (values.Value, error) {
	pred, predErr := r.walkPredicateAST(e)
	if predErr == nil {
		return &predicateValue{pred: pred}, nil
	}
	var apiErr *api.Error
	if errors.As(predErr, &apiErr) && apiErr.Code == api.ErrCodeDatatypeMismatch {
		return nil, predErr
	}
	v, err := r.walkExpressionInnerAST(e, posPredicate)
	if err != nil {
		return nil, predErr
	}
	return v, nil
}
