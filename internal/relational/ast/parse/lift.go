package parse

import "fdb.dev/internal/relational/ast"

// The lift helpers forward a concrete-pointer lowering result as an interface
// without ever returning a typed-nil interface value alongside an error.

func liftExpr[T ast.Expr](v T, err error) (ast.Expr, error) {
	if err != nil {
		return nil, err
	}
	return v, nil
}

func liftStmt[T ast.Statement](v T, err error) (ast.Statement, error) {
	if err != nil {
		return nil, err
	}
	return v, nil
}

func liftDDL[T ast.DDLStatement](v T, err error) (ast.DDLStatement, error) {
	if err != nil {
		return nil, err
	}
	return v, nil
}

func liftTable[T ast.TableExpr](v T, err error) (ast.TableExpr, error) {
	if err != nil {
		return nil, err
	}
	return v, nil
}

func liftQuery[T ast.QueryExpr](v T, err error) (ast.QueryExpr, error) {
	if err != nil {
		return nil, err
	}
	return v, nil
}

func liftTemplate[T ast.TemplateClause](v T, err error) (ast.TemplateClause, error) {
	if err != nil {
		return nil, err
	}
	return v, nil
}

func liftSelectItem[T ast.SelectItem](v T, err error) (ast.SelectItem, error) {
	if err != nil {
		return nil, err
	}
	return v, nil
}
