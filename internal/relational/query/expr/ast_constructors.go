package expr

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/relapi"
)

// walkBinaryAtomAST is walkMathExpression and walkBitExpression: an arithmetic
// or a bitwise operator over two atoms, each walked in a boolean context, left
// before right. The tree is the grammar's, so its precedence is the ANTLR
// walker's.
func (r *Resolver) walkBinaryAtomAST(b *ast.BinaryExpr, pos walkPos) (values.Value, error) {
	r.hit(famArithmetic, pos)
	op, name, ok := arithmeticOpAST(b.Op())
	if !ok {
		return nil, unsupportedShape(b)
	}
	left, err := r.walkAtomAST(b.Left())
	if err != nil {
		return nil, err
	}
	right, err := r.walkAtomAST(b.Right())
	if err != nil {
		return nil, err
	}
	if name == "" {
		return r.ResolveArithmetic(op, left, right)
	}
	// The shifts are scalar functions with a declared result type.
	typ, ok := values.ScalarFunctionDeclaredResultType(name)
	if !ok {
		return nil, &UnsupportedExpressionShapeError{Shape: "uncatalogued BitExpressionAtom function " + name}
	}
	return values.NewScalarFunctionValue(name, typ, left, right), nil
}

// arithmeticOpAST maps an AST operator to the arithmetic operation, or for the
// two shifts to the name of their scalar function. DIV is OpDiv and MOD is
// OpMod, as in arithmeticOpFromCtx.
func arithmeticOpAST(op ast.BinaryOp) (values.ArithmeticOp, string, bool) {
	switch op {
	case ast.OpAdd:
		return values.OpAdd, "", true
	case ast.OpSub:
		return values.OpSub, "", true
	case ast.OpMul:
		return values.OpMul, "", true
	case ast.OpDiv, ast.OpIntDiv:
		return values.OpDiv, "", true
	case ast.OpMod, ast.OpModWord:
		return values.OpMod, "", true
	case ast.OpBitAnd:
		return values.OpBitAnd, "", true
	case ast.OpBitOr:
		return values.OpBitOr, "", true
	case ast.OpBitXor:
		return values.OpBitXor, "", true
	case ast.OpShiftLeft:
		return values.OpAdd, "BITSHL", true
	case ast.OpShiftRight:
		return values.OpAdd, "BITSHR", true
	}
	return values.OpAdd, "", false
}

// walkSubscriptAST is walkSubscript. The index is walked before the base, as
// the ANTLR walker does.
func (r *Resolver) walkSubscriptAST(s *ast.SubscriptExpr, pos walkPos) (values.Value, error) {
	r.hit(famSubscript, pos)
	index, err := r.walkAtomAST(s.Index())
	if err != nil {
		return nil, err
	}
	base, err := r.walkAtomAST(s.Base())
	if err != nil {
		return nil, err
	}
	if it := index.Type(); it != nil && it.Code() != values.TypeCodeUnknown && it.Code() != values.TypeCodeNull {
		if values.MaximumType(it, values.NotNullInt) == nil {
			return nil, api.NewError(api.ErrCodeCannotConvertType,
				"A value cannot be assigned to a variable because the type of the value does not match the type of the variable and cannot be promoted to the type of the variable.")
		}
	}
	if !values.IsArray(base.Type()) {
		return nil, api.NewError(api.ErrCodeInternalError, "subscript base is not an array")
	}
	elem := values.Type(values.UnknownType)
	if at, ok := base.Type().(*values.ArrayType); ok && at.ElementType != nil {
		elem = values.WithNullability(at.ElementType, true)
	}
	return values.NewSubscriptValue(base, index, elem), nil
}

// walkArrayConstructorAST is walkArrayConstructor.
func (r *Resolver) walkArrayConstructorAST(ac *ast.ArrayConstructorExpr, mode walkMode) (values.Value, error) {
	r.hit(famArray, mode.pos)
	allowNullElements := mode.allowNullArrayElements
	elems := ac.Elements()
	if len(elems) == 0 {
		return values.NewArrayConstructorValue(values.NoneType, nil), nil
	}
	children := make([]values.Value, 0, len(elems))
	var elemType values.Type
	for _, e := range elems {
		v, err := r.walkExpressionInnerAST(e, posPredicate)
		if err != nil {
			return nil, err
		}
		// An ARRAY element is never NULL: a NULL-typed element is refused here, a
		// nullable one when it evaluates to NULL.
		if !allowNullElements && v.Type() != nil && v.Type().Code() == values.TypeCodeNull {
			return nil, api.NewError(api.ErrCodeUnsupportedOperation, "An ARRAY value cannot have NULL elements")
		}
		vt := v.Type()
		if elemType == nil {
			elemType = vt
		} else if elemType = values.MaximumType(elemType, vt); elemType == nil {
			return nil, api.NewErrorf(api.ErrCodeCannotConvertType,
				"could not resolve a common element type for the array literal")
		}
		children = append(children, v)
	}
	// The untyped empty array `[]` has the type NONE, which has no nullable form.
	// Java's injectPromotions takes child.getResultType().nullable() of every
	// element, so an element of type NONE, alone (`[[]]`) or next to typed ones
	// (`[[], [1]]`), fails Verify, and the VerifyException surfaces as
	// INTERNAL_ERROR (XX000). It is that error here, not a panic of the promotion.
	if err := refuseUntypedEmptyArrayElement(children); err != nil {
		return nil, err
	}
	// injectPromotions, with nullability normalized away; an unresolved element
	// type skips it.
	if elemType != nil && elemType.Code() != values.TypeCodeUnknown && elemType.Code() != values.TypeCodeNull {
		if !allowNullElements {
			elemType = values.WithNullability(elemType, false)
		}
		nullableElem := values.WithNullability(elemType, true)
		for i, c := range children {
			ct := c.Type()
			if ct == nil || !values.WithNullability(ct, true).Equals(nullableElem) {
				children[i] = values.NewPromoteValue(c, elemType)
			}
		}
	}
	return values.NewArrayConstructorValue(elemType, children), nil
}

// walkRecordConstructorAST is walkRecordConstructorInner for every record
// constructor but the parenthesised one (walkParenValueAST): STRUCT, named
// fields, several fields and the star forms.
func (r *Resolver) walkRecordConstructorAST(rc *ast.RecordConstructorExpr, pos walkPos) (values.Value, error) {
	r.hit(famRecord, pos)
	caseSensitive := r.analyzer.CaseSensitive()
	if rc.Star() {
		var qualifier *semantic.Identifier
		if q, ok := rc.StarQualifier(); ok {
			id := semantic.FromIdent(q, caseSensitive)
			qualifier = &id
		}
		return r.expandStarRecord(qualifier)
	}
	exprs := rc.Fields()
	if len(exprs) == 0 {
		return nil, &UnsupportedExpressionShapeError{Shape: "RecordConstructor with no elements"}
	}
	fields := make([]values.RecordConstructorField, 0, len(exprs))
	names := make([]string, 0, len(exprs))
	counts := map[string]int{}
	for _, e := range exprs {
		// Elements resolve in the caller's position.
		v, err := r.walkExpressionInnerAST(e.Expr(), pos)
		if err != nil {
			return nil, err
		}
		name := inherentElementNameAST(e, caseSensitive)
		if name != "" {
			counts[name]++
		}
		names = append(names, name)
		fields = append(fields, values.RecordConstructorField{Value: v})
	}
	// An element keeps its name only when no other element has it.
	for i, name := range names {
		if name == "" || counts[name] > 1 {
			name = values.OrdinalFieldName(i)
		}
		fields[i].Name = name
	}
	rcv := values.NewRecordConstructorValue(fields...)
	if typeName, ok := rc.TypeName(); ok {
		rcv.SetTypeName(typeName.Normalized())
	}
	return rcv, nil
}

// inherentElementNameAST is inherentElementName: the AS alias, else a column
// reference's own (last) name, else none.
func inherentElementNameAST(e ast.NamedExpr, caseSensitive bool) string {
	if e.HasAlias() {
		return semantic.FromIdent(e.Alias(), caseSensitive).Name()
	}
	col, ok := e.Expr().(*ast.ColumnRefExpr)
	if !ok || col.Name().Len() == 0 {
		return ""
	}
	return semantic.FromIdent(col.Name().Part(col.Name().Len()-1), caseSensitive).Name()
}
