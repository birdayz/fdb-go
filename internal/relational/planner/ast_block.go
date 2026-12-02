package planner

import (
	"slices"
	"strconv"
	"sync"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/functions"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/binder"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/lower"
)

// The planner still builds a SELECT block from its parse tree: its FROM joins,
// WHERE, GROUP BY keys, HAVING and QUALIFY are ANTLR contexts. The binder reads the same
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

// blockRef locates the AST of a simple table the first time a build needs it. The
// classification of the select list needs it, so every block with a list locates.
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
func bindBlock(sq *selectQuery) error { return sq.pairClauses() }

// pairClauses is bindBlock, which does nothing for a block already bound: the
// build binds the block at its ON step, and a fault check of the ONs before it
// binds it where it stands.
func (sq *selectQuery) pairClauses() error {
	if sq.block == nil || sq.bound != nil {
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

// joinOn is the ON condition of sq.joins[i], which has one: the walker of the
// statement it is in, the legacy context that is its site, and its AST. A USING
// join's condition is text the planner synthesized and parsed on its own, so it
// is located as a fragment of its own; any other is the node of the block that
// the pairing checked against the context. A block that cannot be paired (or a
// selectQuery with no block) is the planner's own defect, and fails the plan: an
// ON that is dropped is a cross product.
func (sq *selectQuery) joinOn(i int) (lower.Walker, antlrgen.IExpressionContext, ast.Expr, error) {
	j := sq.joins[i]
	if len(j.usingColTexts) > 0 {
		s, e, err := astLocate(expr.WalkKindPredicate, j.onExpr)
		if err != nil {
			return nil, nil, nil, err
		}
		return astWalker{s}, j.onExpr, e, nil
	}
	if err := sq.pairClauses(); err != nil {
		return nil, nil, nil, err
	}
	if sq.bound == nil {
		return nil, nil, nil, unpaired(j.onExpr)
	}
	return astWalker{sq.bound.state}, j.onExpr, sq.bound.block.Joins[i].On, nil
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
	if err := pairWhere(s, sq, b); err != nil {
		return err
	}
	if _, err := pairGroupBy(s, sq, b); err != nil {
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
			!sourcePairs(s, legacySource{item: j.item, derived: j.derivedQuery, inline: j.inlineValues}, bj.Right) {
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

// pairGroupBy pairs the keys and returns the node of each key that has an
// expression, nil for one that has none.
func pairGroupBy(s *astState, sq *selectQuery, b *binder.Block) ([]ast.Expr, error) {
	if len(sq.groupBy) != len(b.GroupBy) {
		return nil, unpaired(sq.block.ctx)
	}
	nodes := make([]ast.Expr, len(sq.groupBy))
	for i, k := range sq.groupBy {
		item := b.GroupBy[i].Expr()
		switch {
		case k.expr == nil:
			if !bareKeyPairs(s, sq, k, item, b.Query) {
				return nil, unpaired(sq.block.ctx)
			}
		case !exprKeyPairs(s, sq, k, item, b.Query):
			return nil, unpaired(k.expr)
		default:
			nodes[i] = pairedExpr(s, k.expr)
		}
	}
	return nodes, nil
}

// groupKeys is the walker of sq's GROUP BY keys and the first n of them, each with
// the node of the AST its expression is: for a key that names a position or a
// SELECT alias, the SELECT item's expression, which is the context the planner
// holds for it. Keys past sq's have no expression. A block with no key that has
// one is not located: the planner resolves its keys by name. A key the block
// cannot be paired with is the planner's own defect, and fails the plan.
func (sq *selectQuery) groupKeys(n int) (astWalker, []lower.Key, error) {
	keys := make([]lower.Key, n)
	var first antlr.ParserRuleContext
	for i := 0; i < n && i < len(sq.groupBy); i++ {
		if k := sq.groupBy[i]; k.expr != nil {
			first = k.expr
			break
		}
	}
	if first == nil {
		return astWalker{}, keys, nil
	}
	if sq.block == nil {
		return astWalker{}, nil, unpaired(first)
	}
	bb := sq.bound
	if bb == nil {
		var err error
		if bb, err = sq.block.get(); err != nil {
			return astWalker{}, nil, err
		}
	}
	nodes, err := pairGroupBy(bb.state, sq, bb.block)
	if err != nil {
		return astWalker{}, nil, err
	}
	for i := 0; i < n && i < len(nodes); i++ {
		if nodes[i] != nil {
			keys[i] = lower.Key{Site: sq.groupBy[i].expr, Expr: nodes[i]}
		}
	}
	return astWalker{bb.state}, keys, nil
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

// positionItem is the SELECT item of q that a position key names: the item at
// the place of the SELECT element the classifier took the position from, exact
// whatever number of columns a star before it expanded to, and the item must be
// that element's own (an expression of the same span, a star of the same
// qualifier). A position the classifier did not resolve to an element (a
// hand-built key) names none.
func positionItem(s *astState, sq *selectQuery, k groupKeyRef, q *ast.SelectQuery) ast.SelectItem {
	if k.element == nil || sq.block.ctx.SelectElements() == nil {
		return nil
	}
	i := slices.Index(sq.block.ctx.SelectElements().AllSelectElement(), k.element)
	items := q.Items()
	if i < 0 || i >= len(items) {
		return nil
	}
	switch it := items[i].(type) {
	case *ast.SelectStar:
		if !starElementPairs(k.element, it) {
			return nil
		}
	case *ast.SelectExpr:
		e, ok := k.element.(*antlrgen.SelectExpressionElementContext)
		if !ok || pairedExpr(s, e.Expression()) != it.Expr() {
			return nil
		}
	}
	return items[i]
}

// starElementPairs reports whether the star element of the parse tree is the
// star of the AST: both bare, or both qualified by the same name.
func starElementPairs(elem antlrgen.ISelectElementContext, star *ast.SelectStar) bool {
	q, qualified := star.Qualifier()
	switch e := elem.(type) {
	case *antlrgen.SelectStarElementContext:
		return !qualified
	case *antlrgen.SelectQualifierStarElementContext:
		return qualified && e.Uid() != nil && functions.NormalizeIdentifier(e.Uid().GetText()) == q.Normalized()
	}
	return false
}

// bareKeyPairs checks a key with no expression. A position's key is the column
// of the SELECT item it names, or none when that item is no column; any other
// key is a column reference that spells the key's segments.
func bareKeyPairs(s *astState, sq *selectQuery, k groupKeyRef, item ast.Expr, q *ast.SelectQuery) bool {
	if positionOf(item) > 0 {
		switch it := positionItem(s, sq, k, q).(type) {
		case *ast.SelectStar:
			return true
		case *ast.SelectExpr:
			if c, ok := it.Expr().(*ast.ColumnRefExpr); ok {
				return slices.Equal(c.Name().NormalizedParts(), k.segs)
			}
			return len(k.segs) == 0
		}
		return false
	}
	c, ok := item.(*ast.ColumnRefExpr)
	return ok && slices.Equal(c.Name().NormalizedParts(), k.segs)
}

// exprKeyPairs checks a key with an expression: the expression of the GROUP BY
// item; for a position, the expression of the SELECT item at that position; for
// a name, the expression of the first SELECT item that carries it as its output
// name (the classifier redirects a name to the first output name it matches, an
// alias or the name of a record constructor).
func exprKeyPairs(s *astState, sq *selectQuery, k groupKeyRef, item ast.Expr, q *ast.SelectQuery) bool {
	node := pairedExpr(s, k.expr)
	if node == nil {
		return false
	}
	if node == item {
		return true
	}
	if positionOf(item) > 0 {
		se, ok := positionItem(s, sq, k, q).(*ast.SelectExpr)
		return ok && se.Expr() == node
	}
	c, ok := item.(*ast.ColumnRefExpr)
	if !ok {
		return false
	}
	parts := c.Name().NormalizedParts()
	toks := s.doc.tokensOf()
	if len(parts) != 1 || toks == nil {
		return false
	}
	names := newASTSource(toks, nil)
	for _, it := range q.Items() {
		if se, ok := it.(*ast.SelectExpr); ok && names.selectOutputAlias(se, q) == parts[0] {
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

// legacySource is a FROM source as the planner's lists hold it: the item of the
// parse tree it was parsed from, and the derived query or inline source the
// lists carry beside it. The name fields of the lists are not read: the planner
// rewrites them after the block is classified (the template qualifier of a
// source it builds apart, an enclosing alias), while the item is what the text
// wrote.
type legacySource struct {
	item    antlrgen.ITableSourceItemContext
	derived antlrgen.IQueryContext
	inline  antlrgen.ITableSourceItemContext
}

// pairPrimary pairs the primary source. A block with no FROM has none.
func pairPrimary(s *astState, sq *selectQuery, b *binder.Block) error {
	src := legacySource{item: sq.tableItem, derived: sq.derivedQuery, inline: sq.inlineValues}
	if b.Primary == nil {
		if src.item != nil || src.derived != nil || src.inline != nil {
			return unpaired(sq.block.ctx)
		}
		return nil
	}
	if !sourcePairs(s, src, b.Primary) {
		return unpaired(sq.block.ctx)
	}
	return nil
}

// sourcePairs checks a FROM source against the node of the AST at that position.
// The item's kind says what the lists must carry: a derived table the item's
// query, an inline source the item itself, a table neither. A derived query is
// the node's query, an inline source the node it spans, and a table the node that
// names the same segments with the same aliases.
func sourcePairs(s *astState, src legacySource, t ast.TableExpr) bool {
	if src.item == nil || astStateOf(src.item) != s {
		return false
	}
	switch it := src.item.(type) {
	case *antlrgen.SubqueryTableItemContext:
		sub, ok := t.(*ast.SubqueryTable)
		return ok && src.derived == it.Query() && src.inline == nil && s.nodeOf(it.Query()) == ast.Node(sub.Query()) &&
			it.GetAlias() != nil && sub.HasAlias() && sub.Alias().Normalized() == itemAlias(it.GetAlias())
	case *antlrgen.AtomTableItemContext:
		ref, ok := t.(*ast.TableRef)
		return ok && src.derived == nil && src.inline == nil && slices.Equal(ref.Name().NormalizedParts(), uidSegments(it.TableName())) &&
			ref.HasAlias() == (it.GetAlias() != nil) && (!ref.HasAlias() || ref.Alias().Normalized() == itemAlias(it.GetAlias())) &&
			ref.HasAtAlias() == (atAliasOf(it) != "") && (!ref.HasAtAlias() || ref.AtAlias().Normalized() == atAliasOf(it))
	}
	return isInlineSourceItem(src.item) && src.derived == nil && src.inline == src.item && s.tableOf(src.item) == t
}

// itemAlias is the normalized alias a FROM item names.
func itemAlias(alias antlrgen.IUidContext) string {
	return functions.NormalizeIdentifier(alias.GetText())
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
