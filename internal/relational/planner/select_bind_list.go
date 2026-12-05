// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, SemanticAnalyzer.java, ExpressionVisitor.java,
// and others),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/relapi"
)

// A block's SELECT list is classified from the nodes the block's AST holds for its items:
// what an item is (a star, an aggregate, a column, a computed expression), its names,
// its alias, the aggregates it wraps and the columns it reads are all read off the AST.
// The planner's lists still carry parse-tree contexts (an item's expression, an
// aggregate's call and operand), so each item is paired with the element of the parse
// tree at its position and each node an aggregate column keeps is paired with the
// context it spans; an item or a node that does not pair is the planner's own defect
// and fails the plan (errNoAST). The classification keeps the order of the old one, so
// its diagnostics keep their order: nested aggregates, then what the later clauses find.

// listNode is the AST of one projection item: its expression, and the element of the
// parse tree that holds it. Items that are not computed have neither.
type listNode struct {
	node ast.Expr
	elem *antlrgen.SelectExpressionElementContext
}

// listBinder classifies one block's SELECT list into the classifier's lists.
type listBinder struct {
	st *selectClassifier
	// state is the tree the elements are in: the block's, or the statement's that a
	// RETURNING list was grafted from. q is the block of the AST, nil for the latter.
	state *astState
	q     *ast.SelectQuery
	src   astSource
	elems []antlrgen.ISelectElementContext
	items []ast.SelectItem
	// slotItems is the item each of st.slots came from.
	slotItems []ast.SelectItem
	// nodes is the AST of each of st.projItems.
	nodes []listNode
	ctxs  map[*antlrgen.SelectExpressionElementContext]*elementCtxs
}

// elementCtxs are the contexts of one element's expression by the node of the AST each spans.
type elementCtxs struct {
	expr map[ast.Expr]antlrgen.IExpressionContext
	awf  map[ast.Expr]*antlrgen.AggregateWindowedFunctionContext
}

// bindSelectList classifies the SELECT list of the block into st.
func (st *selectClassifier) bindSelectList(simpleTable *antlrgen.SimpleTableContext) error {
	if simpleTable.SelectElements() == nil {
		return nil
	}
	lb, err := newListBinder(st, simpleTable)
	if err != nil {
		return err
	}
	if st.slots, err = lb.outputSlots(); err != nil {
		return err
	}
	return lb.classify()
}

func newListBinder(st *selectClassifier, simpleTable *antlrgen.SimpleTableContext) (*listBinder, error) {
	bb, err := st.block.get()
	if err != nil {
		return nil, err
	}
	state, q := bb.state, bb.block.Query
	elems := simpleTable.SelectElements().AllSelectElement()
	items := q.Items()
	if len(elems) > 0 && astStateOf(elems[0]) != state {
		// The list was grafted into the block from the statement it belongs to (a RETURNING
		// list), and is the AST of that statement's.
		state, q = astStateOf(elems[0]), nil
		if state == nil {
			return nil, unpaired(simpleTable)
		}
		if items = returningItems(state, elems); items == nil {
			return nil, unpaired(simpleTable)
		}
	}
	if len(elems) != len(items) {
		return nil, unpaired(simpleTable)
	}
	toks := state.doc.tokensOf()
	if toks == nil {
		return nil, errNoAST("the tokens of a block")
	}
	return &listBinder{
		st: st, state: state, q: q, src: newASTSource(toks, state.table()), elems: elems, items: items,
		ctxs: map[*antlrgen.SelectExpressionElementContext]*elementCtxs{},
	}, nil
}

// returningItems is the RETURNING list of the UPDATE or DELETE of the tree s that the
// elements pair with, nil when there is none.
func returningItems(s *astState, elems []antlrgen.ISelectElementContext) []ast.SelectItem {
	root := s.doc.load()
	if root == nil {
		return nil
	}
	var found []ast.SelectItem
	ast.Inspect(root, func(n ast.Node) bool {
		if found != nil {
			return false
		}
		var items []ast.SelectItem
		switch st := n.(type) {
		case *ast.UpdateStmt:
			items = st.Returning()
		case *ast.DeleteStmt:
			items = st.Returning()
		}
		if len(items) == len(elems) && itemsPair(s, elems, items) {
			found = items
		}
		return found == nil
	})
	return found
}

// itemsPair reports whether each element is the item of the AST at its position.
func itemsPair(s *astState, elems []antlrgen.ISelectElementContext, items []ast.SelectItem) bool {
	for i, el := range elems {
		if !elementPairs(s, el, items[i]) {
			return false
		}
	}
	return true
}

// elementPairs reports whether the element of the parse tree is the item of the AST: the
// same star, or the same expression.
func elementPairs(s *astState, element antlrgen.ISelectElementContext, item ast.SelectItem) bool {
	switch e := element.(type) {
	case *antlrgen.SelectStarElementContext:
		star, ok := item.(*ast.SelectStar)
		return ok && starElementPairs(e, star)
	case *antlrgen.SelectQualifierStarElementContext:
		star, ok := item.(*ast.SelectStar)
		return ok && starElementPairs(e, star)
	case *antlrgen.SelectExpressionElementContext:
		se, ok := item.(*ast.SelectExpr)
		return ok && pairedExpr(s, e.Expression()) == se.Expr()
	}
	return false
}

// pair checks that the element of the parse tree is the item of the AST at its position.
func (lb *listBinder) pair(element antlrgen.ISelectElementContext, item ast.SelectItem) error {
	switch e := element.(type) {
	case *antlrgen.SelectQualifierStarElementContext:
		if e.Uid() == nil {
			return api.NewError(api.ErrCodeUnsupportedOperation, "SELECT <qualifier>.* missing qualifier")
		}
	case *antlrgen.SelectStarElementContext, *antlrgen.SelectExpressionElementContext:
	default:
		return api.NewErrorf(api.ErrCodeUnsupportedOperation, "unsupported SELECT element type %T", element)
	}
	if !elementPairs(lb.state, element, item) {
		return unpaired(element)
	}
	return nil
}

// outputSlots is the visible positions of the list: an expanded star is one slot per
// column it names, any other item one slot.
func (lb *listBinder) outputSlots() ([]selectOutputSlot, error) {
	var slots []selectOutputSlot
	for i, element := range lb.elems {
		item := lb.items[i]
		if err := lb.pair(element, item); err != nil {
			return nil, err
		}
		slot := selectOutputSlot{element: element, source: element}
		qualifier, star := "", false
		switch it := item.(type) {
		case *ast.SelectStar:
			if q, ok := it.Qualifier(); ok {
				qualifier = q.Normalized()
			}
			star = true
		case *ast.SelectExpr:
			slot.alias = lb.src.selectOutputAlias(it, lb.q)
			name, err := lb.src.columnNameFromExprAST(it.Expr(), "SELECT expression")
			if err != nil {
				name = lb.src.canonicalText(it.Expr())
			}
			slot.name = name
		}
		if star && lb.st.expandStar != nil {
			if columns, ok := lb.st.expandStar(qualifier); ok {
				for _, col := range columns {
					slots = append(slots, selectOutputSlot{column: &col, name: col.name, alias: col.bare, source: element})
					lb.slotItems = append(lb.slotItems, item)
				}
				continue
			}
		}
		// Parse-only callers without exact source attributes retain their star
		// placeholder. They cannot validate its positional width.
		slots = append(slots, slot)
		lb.slotItems = append(lb.slotItems, item)
	}
	return slots, nil
}

// classify classifies every slot into projItems / aggCols, promotes aggregate-wrapping
// expressions, snapshots the alias arrays and demotes plain columns that sit beside
// aggregates.
func (lb *listBinder) classify() error {
	st := lb.st
	for selectIdx, slot := range st.slots {
		if err := lb.classifySlot(slot, lb.slotItems[selectIdx], selectIdx); err != nil {
			return err
		}
	}
	if err := lb.promoteWrappedAggregates(); err != nil {
		return err
	}
	// Snapshot the original SELECT list before any reclassification clears it.
	st.selectItemsSnapshot = append([]projItem(nil), st.projItems...)
	return lb.demoteProjColsToGroupRefs()
}

// addItem appends a projection item and the node it was read from.
func (lb *listBinder) addItem(item projItem, ln listNode) {
	lb.st.projItems = append(lb.st.projItems, item)
	lb.nodes = append(lb.nodes, ln)
}

// classifySlot classifies one SELECT output slot.
func (lb *listBinder) classifySlot(slot selectOutputSlot, item ast.SelectItem, selectIdx int) error {
	st := lb.st
	selectOrdinal := selectIdx + 1
	if slot.column != nil {
		col := *slot.column
		col.selectOrdinal = selectOrdinal
		lb.addItem(columnItem(col, slot.alias), listNode{})
		return nil
	}
	switch it := item.(type) {
	case *ast.SelectStar:
		qualifier, qualified := it.Qualifier()
		switch {
		case !qualified:
			if len(st.slots) > 1 {
				lb.addItem(starItem(projCol{selectOrdinal: selectOrdinal}, ""), listNode{})
			}
			// A sole SELECT * preserves the complete visible source row.
		case len(st.slots) == 1:
			st.projQualifier = qualifier.Normalized()
		default:
			// Mixed with named columns: a star item, expanded against the FROM sources.
			lb.addItem(starItem(projCol{selectOrdinal: selectOrdinal}, qualifier.Normalized()), listNode{})
		}
		return nil
	case *ast.SelectExpr:
		return lb.classifySelectExpression(slot.element.(*antlrgen.SelectExpressionElementContext), it, selectOrdinal)
	}
	return api.NewErrorf(api.ErrCodeUnsupportedOperation, "unsupported SELECT element type %T", slot.element)
}

// classifySelectExpression classifies a SELECT expression element as COUNT(*), an
// aggregate, a computed expression or a plain column.
func (lb *listBinder) classifySelectExpression(e *antlrgen.SelectExpressionElementContext, se *ast.SelectExpr, selectOrdinal int) error {
	st := lb.st
	if checkCountStarAST(se) && len(st.slots) == 1 {
		st.countStar = true
		st.countStarAlias = lb.src.selectOutputAlias(se, lb.q)
		return nil
	}
	if fields, ok := lb.src.extractAggFuncAST(se, lb.q); ok {
		if selectItemHasNestedAggregateAST(se, fields.argExpr) {
			return api.NewError(api.ErrCodeUnsupportedOperation, "unsupported nested aggregate(s)")
		}
		call, _ := lb.src.aggColFromCallAST(selectItemAggregateAST(se))
		ac, err := lb.aggColOf(lb.ctxsOf(e), call)
		if err != nil {
			return err
		}
		ac.outName = fields.outName
		ac.outputAliased = lb.src.selectOutputAlias(se, lb.q) != ""
		ac.selectOrdinal = selectOrdinal
		ac.visible = true
		st.aggCols = append(st.aggCols, ac)
		return nil
	}
	colName, alias, nameErr := lb.src.selectExprToColumnNameAST(se, lb.q)
	var expr antlrgen.IExpressionContext
	var node ast.Expr
	if nameErr != nil {
		// Not a plain column name: a computed expression. Its internal column name is
		// the user's AS alias or the expression's text, and alias stays empty when the
		// user gave none, which is how downstream tells a name the user chose from one
		// the planner made up (the JDBC name layer emits "_N" for those).
		alias = lb.src.selectOutputAlias(se, lb.q)
		if alias != "" {
			colName = alias
		} else {
			colName = lb.src.canonicalText(se.Expr())
		}
		expr, node = e.Expression(), se.Expr()
	}
	return lb.classifyNonAggregateSelectElement(e, se, selectOrdinal, colName, alias, expr, node)
}

// classifyNonAggregateSelectElement routes a non-aggregate SELECT expression either
// into aggCols (mixed aggregate query) or into projItems.
func (lb *listBinder) classifyNonAggregateSelectElement(e *antlrgen.SelectExpressionElementContext, se *ast.SelectExpr, selectOrdinal int, colName, alias string, expr antlrgen.IExpressionContext, node ast.Expr) error {
	st := lb.st
	if len(st.aggCols) == 0 {
		pc := projCol{name: colName, selectOrdinal: selectOrdinal}
		if expr == nil {
			// Plain column reference: the AST's segments.
			pc.bare, pc.qualifier, pc.qualified, pc.segs = splitColumnRefAST(se.Expr())
		}
		lb.addItem(newProjItem(pc, alias, expr), listNode{node: node, elem: e}) // computed only when expr is non-nil
		return nil
	}
	// Mixed aggregate query. Three classifications for the trailing SELECT element based
	// on what the expression references:
	//   - wraps aggregates: harvest any novel inner aggregates (as non-visible
	//     accumulators) and route the expression itself to outExpr.
	//   - constant-only (no columns): outExpr, emitted once per group like SUM does.
	//   - a bare column, or an expression of columns: a group-by reference, or outExpr,
	//     evaluated post-aggregation against the rowMap (Java permits it when the
	//     columns are all in GROUP BY, constant per group).
	outName := alias
	if outName == "" {
		outName = colName
	}
	if expr == nil {
		gcBare, gcQual, gcQualified, gcSegs := splitColumnRefAST(se.Expr())
		if gcBare == "" {
			gcBare = colName
		}
		st.aggCols = append(st.aggCols, aggSelectCol{outName: outName, selectOrdinal: selectOrdinal, groupCol: colName, outputInheritedName: gcBare, groupColBare: gcBare, groupColQualifier: gcQual, groupColQualified: gcQualified, groupColSegs: gcSegs, outputAliased: alias != "", visible: true})
		return nil
	}
	harvested := lb.src.harvestAggregatesAST(node)
	tapAgg(siteHarvestClassification, expr, aggRead{harvested: harvested})
	if len(harvested) > 0 {
		// SELECT SUM(a), SUM(b)+1: SUM(a) is already in aggCols, SUM(b) is novel and is
		// added as non-visible so the rowMap has it for outExpr. Dedup by outName.
		existingNames := make(map[string]struct{}, len(st.aggCols))
		for _, ac := range st.aggCols {
			existingNames[ac.outName] = struct{}{}
		}
		ec := lb.ctxsOf(e)
		for _, h := range harvested {
			if _, seen := existingNames[h.outName]; seen {
				continue
			}
			ac, err := lb.aggColOf(ec, h)
			if err != nil {
				return err
			}
			st.aggCols = append(st.aggCols, ac)
			existingNames[h.outName] = struct{}{}
		}
	}
	st.aggCols = append(st.aggCols, aggSelectCol{outName: outName, selectOrdinal: selectOrdinal, outExpr: expr, selectExprHasAggregate: len(harvested) > 0, outputAliased: alias != "", visible: true})
	return nil
}

// promoteWrappedAggregates promotes the items that wrap aggregate calls (SUM(a) + SUM(b),
// COALESCE(SUM(v), 0), CASE WHEN COUNT(*) > 0 ...), which are not an aggregate at the top
// level, from projItems to aggCols: each becomes an aggSelectCol with an outExpr
// (evaluated post-aggregation against the rowMap), with the aggregates it references
// harvested as non-visible accumulators. It has to happen before the plain-column
// reclassification, so that those slots are not treated as group-by references.
func (lb *listBinder) promoteWrappedAggregates() error {
	st := lb.st
	if len(st.projItems) == 0 {
		return nil
	}
	var newItems []projItem
	var newNodes []listNode
	var promoted []aggSelectCol
	existing := make(map[string]struct{}, len(st.aggCols))
	for _, ac := range st.aggCols {
		existing[ac.outName] = struct{}{}
	}
	for i, item := range st.projItems {
		ln := lb.nodes[i]
		var harvested []astAggCol
		if item.expr != nil {
			harvested = lb.src.harvestAggregatesAST(ln.node)
			tapAgg(siteHarvestClassification, item.expr, aggRead{harvested: harvested})
		}
		if len(harvested) == 0 {
			newItems = append(newItems, item)
			newNodes = append(newNodes, ln)
			continue
		}
		ec := lb.ctxsOf(ln.elem)
		for _, h := range harvested {
			if _, seen := existing[h.outName]; seen {
				continue
			}
			existing[h.outName] = struct{}{}
			ac, err := lb.aggColOf(ec, h)
			if err != nil {
				return err
			}
			promoted = append(promoted, ac)
		}
		outName := item.alias
		if outName == "" {
			outName = item.col.name
		}
		promoted = append(promoted, aggSelectCol{
			outName:                outName,
			selectOrdinal:          item.col.selectOrdinal,
			outExpr:                item.expr,
			selectExprHasAggregate: true,
			outputAliased:          item.alias != "",
			visible:                true,
		})
	}
	if len(promoted) > 0 {
		st.projItems, lb.nodes = newItems, newNodes
		st.aggCols = append(st.aggCols, promoted...)
	}
	return nil
}

// demoteProjColsToGroupRefs reclassifies the plain items that sit before the first
// aggregate. Bare columns become group-by references, and expressions (constants such as
// SELECT 1, SUM(v), or expressions of columns) become outExpr slots, emitted once per
// group without a GROUP BY or a field-descriptor lookup. Star slots can be neither. The
// GROUP BY and HAVING have not been classified yet, so a groupCol cannot be redirected
// to a GROUP BY expression here: the HAVING harvest does that once sq.groupBy is set.
func (lb *listBinder) demoteProjColsToGroupRefs() error {
	st := lb.st
	if len(st.aggCols) == 0 || len(st.projItems) == 0 {
		return nil
	}
	for _, item := range st.projItems {
		if item.isStar() {
			return api.NewError(api.ErrCodeUnsupportedOperation,
				"cannot mix qualifier.* with aggregate functions in SELECT list")
		}
	}
	extra := make([]aggSelectCol, len(st.projItems))
	for i, item := range st.projItems {
		c := item.col
		out := item.alias
		if out == "" {
			out = c.name
		}
		if lb.nodes[i].node != nil {
			// Constants only, or columns with no aggregates (all in GROUP BY, Java permits
			// it): evaluated post-aggregation, as the in-list case does.
			extra[i] = aggSelectCol{outName: out, selectOrdinal: c.selectOrdinal, outExpr: item.expr, outputAliased: item.alias != "", visible: true}
			continue
		}
		extra[i] = aggSelectCol{outName: out, selectOrdinal: c.selectOrdinal, groupCol: c.name, groupColValue: c.bound, outputInheritedName: colBareOrName(c), groupColBare: colBareOrName(c), groupColQualifier: c.qualifier, groupColQualified: c.qualified, groupColSegs: c.segs, outputAliased: item.alias != "", visible: true}
	}
	st.aggCols = append(extra, st.aggCols...)
	st.projItems = nil
	return nil
}

// aggColOf is aggColFromAwf for a call of the AST: the column of an aggregate call, with
// the contexts of the parse tree that the call, its operand and ARRAY_AGG's ORDER BY
// items span.
func (lb *listBinder) aggColOf(ec *elementCtxs, c astAggCol) (aggSelectCol, error) {
	return aggColOfCall(ec, c)
}

// aggColOfCall is the column of an aggregate call of the AST, with the contexts of the
// parse tree that the call, its operand and ARRAY_AGG's ORDER BY items span.
func aggColOfCall(ec *elementCtxs, c astAggCol) (aggSelectCol, error) {
	call := ec.awf[c.call]
	if call == nil {
		return aggSelectCol{}, unpaired(c.call)
	}
	ac := aggSelectCol{
		aggCall:         call,
		outName:         c.outName,
		aggIgnoreNulls:  c.ignoreNulls,
		aggLimit:        c.limit,
		aggFunc:         c.funcName,
		aggArg:          c.argCol,
		aggOperand:      c.argOperand,
		aggDistinct:     c.distinct,
		aggArgQualified: c.argQualified,
		aggArgBare:      c.argBare,
		aggArgQualifier: c.argQualifier,
		aggArgSegs:      c.argSegs,
	}
	if c.argExpr != nil {
		if ac.aggExpr = ec.expr[c.argExpr]; ac.aggExpr == nil {
			return aggSelectCol{}, unpaired(c.argExpr)
		}
	}
	for _, ob := range c.orderBy {
		ctx := ec.expr[ob]
		if ctx == nil {
			return aggSelectCol{}, unpaired(ob)
		}
		ac.aggOrderBy = append(ac.aggOrderBy, ctx)
	}
	return ac, nil
}

// ctxsOf is the contexts of the element's expression by the node each spans: the outermost
// expression context of a span, as the AST's own index keeps its outermost node.
func (lb *listBinder) ctxsOf(e *antlrgen.SelectExpressionElementContext) *elementCtxs {
	if c, ok := lb.ctxs[e]; ok {
		return c
	}
	c := ctxsOfTree(lb.state, e.Expression())
	lb.ctxs[e] = c
	return c
}

// ctxsOfTree is the contexts of the parse tree root, of the statement state, by the node
// of the AST each spans.
func ctxsOfTree(state *astState, root antlr.Tree) *elementCtxs {
	c := &elementCtxs{expr: map[ast.Expr]antlrgen.IExpressionContext{}, awf: map[ast.Expr]*antlrgen.AggregateWindowedFunctionContext{}}
	var visit func(t antlr.Tree)
	visit = func(t antlr.Tree) {
		switch x := t.(type) {
		case antlrgen.IExpressionContext:
			if n := state.exprOf(x); n != nil {
				if _, dup := c.expr[n]; !dup {
					c.expr[n] = x
				}
			}
		case *antlrgen.AggregateWindowedFunctionContext:
			if n := state.exprOf(x); n != nil {
				if _, dup := c.awf[n]; !dup {
					c.awf[n] = x
				}
			}
		}
		for i := range t.GetChildCount() {
			visit(t.GetChild(i))
		}
	}
	visit(root)
	return c
}
