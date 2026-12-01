package planner

import (
	"slices"
	"strconv"
	"sync"

	"github.com/antlr4-go/antlr/v4"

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
	if err := pairPrimary(s, sq, b); err != nil {
		return err
	}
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
		if !joinTypesAgree(j.joinType, bj.Type) || j.fromComma != bj.Comma || !joinConditionPairs(s, j, bj) ||
			!sourcePairs(s, legacySource{
				segments: j.segments, alias: j.alias, aliasExplicit: j.aliasExplicit, atAlias: j.atAlias,
				derived: j.derivedQuery, inline: j.inlineValues,
			}, bj.Right) {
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
		return bj.On != nil && pairedExpr(s, j.onExpr) == bj.On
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
			if !bareKeyPairs(k, item, b.Query) {
				return unpaired(sq.block.ctx)
			}
		case !exprKeyPairs(s, k.expr, item, b.Query):
			return unpaired(k.expr)
		}
	}
	return nil
}

// positionOf is the position a GROUP BY item names, 0 when it names none: a
// positive integer literal, as the classifier reads it.
func positionOf(e ast.Expr) int {
	l, ok := e.(*ast.LiteralExpr)
	if !ok || l.Kind() != ast.LitInt {
		return 0
	}
	n, err := strconv.Atoi(l.NumText())
	if err != nil || n < 1 {
		return 0
	}
	return n
}

// positionPairs reports whether the nth output position of q is an item that
// match accepts. With no star before an item, its position is exactly its place
// in the list. A star expands to any number of columns, none included (SELECT *
// with no FROM), so an item after one is at least as far as the expressions
// before it and no further. A star stands for the columns it expands to, which
// only a key with no expression of its own (starOK) can name.
func positionPairs(q *ast.SelectQuery, n int, match func(*ast.SelectExpr) bool, starOK bool) bool {
	expressions, stars := 0, 0
	for _, item := range q.Items() {
		_, star := item.(*ast.SelectStar)
		switch it := item.(type) {
		case *ast.SelectStar:
			if starOK && expressions+1 <= n {
				return true
			}
		case *ast.SelectExpr:
			if (stars == 0 && expressions+1 == n || stars > 0 && expressions+1 <= n) && match(it) {
				return true
			}
		}
		if star {
			stars++
		} else {
			expressions++
		}
	}
	return false
}

// bareKeyPairs checks a key with no expression. A position's key is the column
// of the SELECT item it names, or none when that item is no column; any other
// key is a column reference that spells the key's segments.
func bareKeyPairs(k groupKeyRef, item ast.Expr, q *ast.SelectQuery) bool {
	if n := positionOf(item); n > 0 {
		return positionPairs(q, n, func(se *ast.SelectExpr) bool {
			if c, ok := se.Expr().(*ast.ColumnRefExpr); ok {
				return slices.Equal(c.Name().NormalizedParts(), k.segs)
			}
			return len(k.segs) == 0
		}, true)
	}
	c, ok := item.(*ast.ColumnRefExpr)
	return ok && slices.Equal(c.Name().NormalizedParts(), k.segs)
}

// exprKeyPairs checks a key with an expression: the expression of the GROUP BY
// item; for a position, the expression of the SELECT item at that position; for
// a name, the expression of the first SELECT item that carries it as its alias
// (the classifier redirects a name to the first alias it matches).
func exprKeyPairs(s *astState, ctx antlrgen.IExpressionContext, item ast.Expr, q *ast.SelectQuery) bool {
	node := pairedExpr(s, ctx)
	if node == nil {
		return false
	}
	if node == item {
		return true
	}
	if n := positionOf(item); n > 0 {
		return positionPairs(q, n, func(se *ast.SelectExpr) bool { return se.Expr() == node }, false)
	}
	c, ok := item.(*ast.ColumnRefExpr)
	if !ok {
		return false
	}
	parts := c.Name().NormalizedParts()
	if len(parts) != 1 {
		return false
	}
	for _, it := range q.Items() {
		if se, ok := it.(*ast.SelectExpr); ok && se.HasAlias() && se.Alias().Normalized() == parts[0] {
			return se.Expr() == node
		}
	}
	return false
}

// pairedExpr is the AST expression ctx spans, nil when ctx is not in the tree s
// belongs to: the same span in another tree of the same text is not its node.
func pairedExpr(s *astState, ctx antlr.ParserRuleContext) ast.Expr {
	if astStateOf(ctx) != s {
		return nil
	}
	return s.exprOf(ctx)
}

// legacySource is a FROM source as the planner's lists hold it: a table by its
// segments, a derived query, or an inline source by its context.
type legacySource struct {
	segments      []string
	alias         string
	aliasExplicit bool
	atAlias       string
	derived       antlrgen.IQueryContext
	inline        antlrgen.ITableSourceItemContext
}

// pairPrimary pairs the primary source. A block with no FROM has none.
func pairPrimary(s *astState, sq *selectQuery, b *binder.Block) error {
	src := legacySource{
		segments: sq.sourceSegments, alias: sq.tableAlias, aliasExplicit: sq.tableAliasExplicit, atAlias: sq.tableAtAlias,
		derived: sq.derivedQuery, inline: sq.inlineValues,
	}
	if b.Primary == nil {
		if len(src.segments) > 0 || src.derived != nil || src.inline != nil {
			return unpaired(sq.block.ctx)
		}
		return nil
	}
	if !sourcePairs(s, src, b.Primary) {
		return unpaired(sq.block.ctx)
	}
	return nil
}

// sourcePairs checks a FROM source against the node of the AST at that position:
// a derived query is the node's query, an inline source the node it spans, and a
// table the node that names the same segments with the same aliases.
func sourcePairs(s *astState, src legacySource, t ast.TableExpr) bool {
	switch {
	case src.derived != nil:
		sub, ok := t.(*ast.SubqueryTable)
		return ok && astStateOf(src.derived) == s && s.nodeOf(src.derived) == ast.Node(sub.Query()) &&
			sub.HasAlias() && sub.Alias().Normalized() == src.alias
	case src.inline != nil:
		return astStateOf(src.inline) == s && s.tableOf(src.inline) == t
	}
	ref, ok := t.(*ast.TableRef)
	return ok && slices.Equal(ref.Name().NormalizedParts(), src.segments) &&
		ref.HasAlias() == src.aliasExplicit && (!ref.HasAlias() || ref.Alias().Normalized() == src.alias) &&
		ref.HasAtAlias() == (src.atAlias != "") && (!ref.HasAtAlias() || ref.AtAlias().Normalized() == src.atAlias)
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
		if (c.legacy == nil) != (c.node == nil) || (c.legacy != nil && pairedExpr(s, c.legacy) != c.node) {
			if c.legacy == nil {
				return unpaired(sq.block.ctx)
			}
			return unpaired(c.legacy)
		}
	}
	return nil
}
