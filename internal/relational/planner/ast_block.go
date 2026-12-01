package planner

import (
	"slices"
	"sync"

	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/binder"
	"fdb.dev/internal/relational/query/expr"
)

// The planner still builds a SELECT block from its parse tree: its FROM joins,
// GROUP BY keys, HAVING and QUALIFY are ANTLR contexts. The binder reads the same
// clauses off the block's AST. A block is located once, through its simple table
// context, and each legacy clause is paired with the node of the AST at that
// clause, so that a clause that moves onto the AST walks the very node its
// context spans. A block or a clause with no counterpart is the planner's own
// defect: it is reported and fails the plan (errNoAST). The pairing dies when the
// binder builds these lists itself.

// selectOf is the AST SELECT block lowered from st, nil when there is none. The
// block spans exactly its simple table: a WITH, a set operation or parentheses
// around it make a larger query.
func (s *astState) selectOf(st *antlrgen.SimpleTableContext) *ast.SelectQuery {
	s.doc.index()
	k, ok := spanOfCtx(st)
	if !ok {
		return nil
	}
	q, _ := s.doc.queries[k].(*ast.SelectQuery)
	return q
}

// boundBlock is a located block and the state of the tree it was located in.
type boundBlock struct {
	state *astState
	block *binder.Block
}

// blockRef locates the AST of a simple table the first time a build needs it. A
// block that needs none (no ON, GROUP BY, aggregate or HAVING) never locates.
type blockRef struct {
	ctx   *antlrgen.SimpleTableContext
	once  sync.Once
	bound *boundBlock
	err   error
}

func newBlockRef(ctx *antlrgen.SimpleTableContext) *blockRef { return &blockRef{ctx: ctx} }

// get locates the block, and tells the observer of the outcome.
func (b *blockRef) get() (*boundBlock, error) {
	b.once.Do(func() {
		var q *ast.SelectQuery
		s := astStateOf(b.ctx)
		if s != nil {
			q = s.selectOf(b.ctx)
		}
		if q == nil {
			expr.ReportUnlocated(expr.WalkKindBlock, b.ctx)
			b.err = errNoAST("a block")
			return
		}
		expr.ReportBlock(b.ctx, q)
		b.bound = &boundBlock{state: s, block: binder.Bind(q)}
	})
	return b.bound, b.err
}

// needsBinding reports whether the block has a clause the planner walks over its
// AST: an ON condition (a USING join's is synthesized text, which is no clause of
// the block), GROUP BY, an aggregate or HAVING.
func needsBinding(sq *selectQuery) bool {
	if len(sq.groupBy) > 0 || len(sq.aggCols) > 0 || sq.havingExpr != nil {
		return true
	}
	for _, j := range sq.joins {
		if j.onExpr != nil && len(j.usingColTexts) == 0 {
			return true
		}
	}
	return false
}

// bindBlock locates sq's block and pairs its clauses with the AST's. A selectQuery
// that no classification made has no block to locate and is left as it is.
func bindBlock(sq *selectQuery) error {
	if sq.block == nil {
		return nil
	}
	bb, err := sq.block.get()
	if err != nil {
		return err
	}
	if err := pairBlock(bb.state, sq, bb.block); err != nil {
		return err
	}
	sq.bound = bb
	return nil
}

// pairBlock checks that each clause of sq pairs with the node of b at that
// clause.
func pairBlock(s *astState, sq *selectQuery, b *binder.Block) error {
	if err := pairJoins(s, sq, b); err != nil {
		return err
	}
	if err := pairGroupBy(s, sq, b); err != nil {
		return err
	}
	return pairHaving(s, sq, b)
}

// unpaired reports the legacy clause site, which has no counterpart in the
// block, and fails the plan.
func unpaired(site any) error {
	expr.ReportUnlocated(expr.WalkKindBlock, site)
	return errNoAST("a clause of a block")
}

func pairJoins(s *astState, sq *selectQuery, b *binder.Block) error {
	if len(sq.joins) != len(b.Joins) {
		return unpaired(sq.block.ctx)
	}
	for i, j := range sq.joins {
		bj := b.Joins[i]
		var site any = sq.block.ctx
		if j.onExpr != nil {
			site = j.onExpr
		}
		if !joinTypesAgree(j.joinType, bj.Type) || j.fromComma != bj.Comma || !joinConditionPairs(s, j, bj) {
			return unpaired(site)
		}
	}
	return nil
}

func joinTypesAgree(legacy joinType, t ast.JoinType) bool {
	switch legacy {
	case joinTypeInner:
		return t == ast.JoinInner || t == ast.JoinCross
	case joinTypeLeft:
		return t == ast.JoinLeft
	case joinTypeRight:
		return t == ast.JoinRight
	case joinTypeFull:
		return t == ast.JoinFull
	}
	return false
}

// joinConditionPairs checks the condition of a join. A USING join's ON is
// synthesized text parsed on its own, so it pairs with the USING list; the
// other ONs pair with the node they span.
func joinConditionPairs(s *astState, j joinClause, bj binder.Join) bool {
	switch {
	case len(j.usingColTexts) > 0:
		return bj.On == nil && len(bj.Using) == len(j.usingColTexts)
	case j.onExpr != nil:
		return bj.On != nil && s.exprOf(j.onExpr) == bj.On
	}
	return bj.On == nil && len(bj.Using) == 0
}

func pairGroupBy(s *astState, sq *selectQuery, b *binder.Block) error {
	if len(sq.groupBy) != len(b.GroupBy) {
		return unpaired(sq.block.ctx)
	}
	for i, k := range sq.groupBy {
		item := b.GroupBy[i].Expr()
		switch {
		case k.expr == nil:
			if !bareKeyPairs(k, item) {
				return unpaired(sq.block.ctx)
			}
		case !exprKeyPairs(s, k.expr, item, b.Query):
			return unpaired(k.expr)
		}
	}
	return nil
}

// bareKeyPairs checks a key with no expression: a column reference that spells
// the key's segments, or a position, whose key is the SELECT item's.
func bareKeyPairs(k groupKeyRef, item ast.Expr) bool {
	if isPosition(item) {
		return true
	}
	c, ok := item.(*ast.ColumnRefExpr)
	return ok && (len(k.segs) == 0 || slices.Equal(c.Name().NormalizedParts(), k.segs))
}

func isPosition(e ast.Expr) bool {
	l, ok := e.(*ast.LiteralExpr)
	return ok && l.Kind() == ast.LitInt
}

// exprKeyPairs checks a key with an expression: the expression of the GROUP BY
// item, or, for a position or a reference to a SELECT alias, the expression of
// the SELECT item it names.
func exprKeyPairs(s *astState, ctx antlrgen.IExpressionContext, item ast.Expr, q *ast.SelectQuery) bool {
	node := s.exprOf(ctx)
	if node == nil {
		return false
	}
	if node == item {
		return true
	}
	if _, column := item.(*ast.ColumnRefExpr); !column && !isPosition(item) {
		return false
	}
	for _, it := range q.Items() {
		if se, ok := it.(*ast.SelectExpr); ok && se.Expr() == node {
			return true
		}
	}
	return false
}

// pairHaving pairs HAVING and QUALIFY. An aggregated block without a HAVING keeps
// its QUALIFY in havingExpr (havingIsQualify), and one with both keeps it in
// qualifyAfterAggregate.
func pairHaving(s *astState, sq *selectQuery, b *binder.Block) error {
	having, qualify := sq.havingExpr, sq.qualifyExpr
	if sq.havingIsQualify {
		having, qualify = nil, sq.havingExpr
	} else if sq.qualifyAfterAggregate != nil {
		qualify = sq.qualifyAfterAggregate
	}
	for _, c := range []struct {
		legacy antlrgen.IExpressionContext
		node   ast.Expr
	}{{having, b.Having}, {qualify, b.Qualify}} {
		if (c.legacy == nil) != (c.node == nil) || (c.legacy != nil && s.exprOf(c.legacy) != c.node) {
			if c.legacy == nil {
				return unpaired(sq.block.ctx)
			}
			return unpaired(c.legacy)
		}
	}
	return nil
}
