package expr

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/functions"
	"fdb.dev/internal/relational/relapi"
)

// MacroShapeFamily is the family the hits of the macro body walk's own shapes
// are tallied under; the position of such a hit is the shape (the MacroShape
// constants). A body that is no macro shape is the ordinary projection walk and
// is tallied as MacroShapePlain. Test and harness API: exprshadow floors the
// shapes a lane's macros reach.
const MacroShapeFamily = "macro-shape"

// The shapes of a macro body WalkMacroBodyAST builds itself, which the test
// harness tallies and its floors require.
const (
	MacroShapePlain    = "plain"
	MacroShapeAnd      = "and"
	MacroShapeOr       = "or"
	MacroShapeXor      = "xor"
	MacroShapeNot      = "not"
	MacroShapeExists   = "exists"
	MacroShapeCompare  = "comparison"
	MacroShapeIsNull   = "is-null"
	MacroShapeIsBool   = "is-boolean"
	MacroShapeInList   = "in-list"
	MacroShapeInColumn = "in-column"
	MacroShapeInParam  = "in-parameter"
	MacroShapeInQuery  = "in-subquery"
	MacroShapeLike     = "like"
	MacroShapeBetween  = "between"
	MacroShapeCase     = "case"
	MacroShapeParen    = "parenthesised"
)

// MacroShapes are the shapes a macro body can take, in the order of the walk.
// Test and harness API, with MacroShapeFamily.
func MacroShapes() []string {
	return []string{
		MacroShapePlain, MacroShapeAnd, MacroShapeOr, MacroShapeXor, MacroShapeNot, MacroShapeExists, MacroShapeCompare,
		MacroShapeIsNull, MacroShapeIsBool, MacroShapeInList, MacroShapeInColumn, MacroShapeInParam, MacroShapeInQuery,
		MacroShapeLike, MacroShapeBetween, MacroShapeCase, MacroShapeParen,
	}
}

// macroHit reports a shape of the macro body walk to the observed walk that
// traces it.
func (r *Resolver) macroHit(shape string) {
	if r.trace != nil {
		r.trace(Hit{Family: MacroShapeFamily, Pos: shape})
	}
}

// WalkMacroBodyAST walks a macro body: a body that is a
// boolean shape is built as the Value tree Java's ExpressionVisitor builds (a
// RelOpValue over its operands as written, AndOrValue, NotValue, InOpValue,
// LikeOperatorValue, a PickValue over a ConditionSelectorValue), and any other
// body is the ordinary projection walk.
func (r *Resolver) WalkMacroBodyAST(e ast.Expr) (values.Value, error) {
	if isMacroBooleanShapeAST(e) {
		return r.macroValueAST(e)
	}
	r.macroHit(MacroShapePlain)
	return r.walkExpressionInnerAST(e, posProjection)
}

// isMacroBooleanShapeAST: an expression WalkMacroBody
// builds itself. A comparison, a searched CASE and a parenthesised boolean
// shape are among them.
func isMacroBooleanShapeAST(e ast.Expr) bool {
	switch c := e.(type) {
	case *ast.UnaryExpr, *ast.ExistsExpr, *ast.IsExpr, *ast.InExpr, *ast.LikeExpr, *ast.BetweenExpr:
		return true
	case *ast.BinaryExpr:
		return isLogicOp(c.Op()) || isComparisonOp(c.Op())
	case *ast.CaseExpr:
		return c.Subject() == nil
	case *ast.ParenExpr:
		return isMacroBooleanShapeAST(c.Inner())
	}
	return false
}

// macroValueAST walks an expression of a macro body to the Value tree Java persists for it.
func (r *Resolver) macroValueAST(e ast.Expr) (values.Value, error) {
	switch c := e.(type) {
	case *ast.BinaryExpr:
		if isLogicOp(c.Op()) {
			return r.macroLogicalAST(c)
		}
		return r.macroAtomAST(e)
	case *ast.ExistsExpr:
		// Java stores ExistsValue over the subquery's quantifier but not the
		// subquery, which the function's plan fragment drops: the stored body
		// cannot be called.
		r.macroHit(MacroShapeExists)
		return nil, macroUnsupported("EXISTS")
	case *ast.UnaryExpr:
		r.macroHit(MacroShapeNot)
		child, err := r.macroOperandAST(c.Operand())
		if err != nil {
			return nil, err
		}
		return values.NewNotValue(child), nil
	case *ast.IsExpr, *ast.InExpr, *ast.LikeExpr, *ast.BetweenExpr:
		operand, err := r.macroAtomAST(macroPredicateSubject(e))
		if err != nil {
			return nil, err
		}
		return r.macroPredicateAST(operand, e)
	case *ast.CaseExpr, *ast.ParenExpr:
		return r.macroAtomAST(e)
	}
	return r.walkExpressionInnerAST(e, posProjection)
}

// macroPredicateSubject is the atom a grammar predicate modifies.
func macroPredicateSubject(p ast.Expr) ast.Expr {
	switch c := p.(type) {
	case *ast.IsExpr:
		return c.Expr()
	case *ast.InExpr:
		return c.Expr()
	case *ast.LikeExpr:
		return c.Expr()
	case *ast.BetweenExpr:
		return c.Expr()
	}
	return nil
}

// macroLogicalAST walks AND, OR and XOR of a macro body: both operands are
// built before the operator is looked at, so XOR is refused after them.
func (r *Resolver) macroLogicalAST(b *ast.BinaryExpr) (values.Value, error) {
	left, err := r.macroOperandAST(b.Left())
	if err != nil {
		return nil, err
	}
	right, err := r.macroOperandAST(b.Right())
	if err != nil {
		return nil, err
	}
	switch b.Op() {
	case ast.OpAnd:
		r.macroHit(MacroShapeAnd)
		return values.NewAndOrValue(values.AndOrAnd, left, right), nil
	case ast.OpOr:
		r.macroHit(MacroShapeOr)
		return values.NewAndOrValue(values.AndOrOr, left, right), nil
	}
	r.macroHit(MacroShapeXor)
	return nil, macroUnsupported("XOR")
}

// macroOperandAST: an argument of a built-in, which
// resolveFunction flattens when it is a single-item record
// (BaseVisitor.java:253-261).
func (r *Resolver) macroOperandAST(e ast.Expr) (values.Value, error) {
	var v values.Value
	var err error
	if isMacroBooleanShapeAST(e) {
		v, err = r.macroValueAST(e)
	} else {
		v, err = r.walkExpressionInnerAST(e, posOperand)
	}
	if err != nil {
		return nil, err
	}
	return functions.FlattenRecordWithOneField(v)
}

func (r *Resolver) macroAtomOperandAST(a ast.Expr) (values.Value, error) {
	v, err := r.macroAtomAST(a)
	if err != nil {
		return nil, err
	}
	return functions.FlattenRecordWithOneField(v)
}

// macroAtomAST walks an atom of a macro body.
func (r *Resolver) macroAtomAST(a ast.Expr) (values.Value, error) {
	switch c := a.(type) {
	case *ast.BinaryExpr:
		if isComparisonOp(c.Op()) {
			r.macroHit(MacroShapeCompare)
			op := comparisonTypeOfAST(c.Op())
			left, err := r.macroAtomOperandAST(c.Left())
			if err != nil {
				return nil, err
			}
			right, err := r.macroAtomOperandAST(c.Right())
			if err != nil {
				return nil, err
			}
			return relOp(relOpComparisons[op], left, right)
		}
	case *ast.CaseExpr:
		if c.Subject() == nil {
			return r.macroCaseAST(c)
		}
	case *ast.ParenExpr:
		if isMacroBooleanShapeAST(c.Inner()) {
			r.macroHit(MacroShapeParen)
			return r.macroValueAST(c.Inner())
		}
	}
	return r.walkAtomInnerAST(a, walkMode{pos: posOperand})
}

// macroCaseAST walks a searched CASE of a macro body to a PickValue over a ConditionSelectorValue.
func (r *Resolver) macroCaseAST(c *ast.CaseExpr) (values.Value, error) {
	r.macroHit(MacroShapeCase)
	var implications, alternatives []values.Value
	for _, w := range c.Whens() {
		cond, err := r.macroOperandAST(w.Cond())
		if err != nil {
			return nil, err
		}
		if t := cond.Type(); t == nil || t.Code() != values.TypeCodeBoolean {
			return nil, api.NewError(api.ErrCodeDatatypeMismatch, "argument of case when must be of boolean type")
		}
		cons, err := r.macroOperandAST(w.Then())
		if err != nil {
			return nil, err
		}
		implications = append(implications, cond)
		alternatives = append(alternatives, cons)
	}
	if c.Else() != nil {
		def, err := r.macroOperandAST(c.Else())
		if err != nil {
			return nil, err
		}
		implications = append(implications, values.TautologicalValue{})
		alternatives = append(alternatives, def)
	}
	pick, err := values.NewJavaPickValue(values.NewConditionSelectorValue(implications), alternatives)
	if err != nil {
		return nil, incompatible(err)
	}
	return pick, nil
}
