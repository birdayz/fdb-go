package expr

import (
	"fmt"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
)

// walkWindowAST is walkNonAggregateWindowedFunction: only ROW_NUMBER over an
// inline window is walked. The PARTITION BY columns, then the ORDER BY
// expressions, then the OPTIONS values are read in that order, and the sort
// check comes after all of them.
func (r *Resolver) walkWindowAST(f *ast.FuncCallExpr) (values.Value, error) {
	if f.Name().Name != "ROW_NUMBER" {
		return nil, &UnsupportedExpressionShapeError{
			Shape: fmt.Sprintf("window function %q (only ROW_NUMBER is supported)", f.Name().Name),
		}
	}
	spec, ok := f.Over()
	if !ok {
		return nil, &UnsupportedExpressionShapeError{Shape: "ROW_NUMBER requires an OVER clause"}
	}
	// OVER w names a window; the window name inside OVER (w ...) is not read.
	if _, named := spec.WindowName(); named && !spec.HasParens() {
		return nil, &UnsupportedExpressionShapeError{Shape: "named window functions not supported"}
	}
	var partitions []values.Value
	for _, name := range spec.PartitionBy() {
		pv, err := r.walkFullIDAST(name)
		if err != nil {
			return nil, err
		}
		partitions = append(partitions, pv)
	}
	// Java requires ascending (or unspecified) sort.
	var ordering []values.WindowOrderingPart
	unsupportedSort := false
	for _, item := range spec.OrderBy() {
		part := values.WindowOrderingPart{}
		if desc, last := item.Dir() == ast.SortDesc, item.Nulls() == ast.NullsLast; desc || last {
			unsupportedSort = true
			part.Descending, part.NullsLast = desc, last
		}
		av, err := r.walkExpressionInnerAST(item.Expr(), posPredicate)
		if err != nil {
			return nil, err
		}
		part.Value = av
		ordering = append(ordering, part)
	}
	var options []any
	for _, text := range spec.EfSearch() {
		raw, err := ParseDecimal(text)
		if err != nil {
			return nil, err
		}
		options = append(options, raw)
	}
	return rowNumberValue(partitions, ordering, options, unsupportedSort)
}
