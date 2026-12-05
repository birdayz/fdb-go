package planner

import (
	"strings"
	"sync/atomic"

	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/unicode15"
)

// An ORDER BY key that is not a position or a resolved alias binds to an output slot
// of the block's select list, or to a group key, when it is the same expression as
// the select item or the GROUP BY key: when the two have one identity, which is the
// identity of exprIdentityText over the text the build gave each of them. The text is
// read off the node the block's AST holds for the expression (its source text; the
// name the classifier gives a column reference or an aggregate call), and off the
// strip of a derived table's or a single source's qualifier that the build applied to
// the names it wrote (outputStrip). Two unnamed ? markers are one identity whatever is
// bound to them (TODO.md).

// sortIdentity is the identity of an expression, see above.
type sortIdentity string

func sortIdentityOf(text string) sortIdentity { return sortIdentity(exprIdentityText(text)) }

// sortStrip is the qualifiers a block's build removed from the names of its output
// slots and group keys: that of a derived table, which every name loses, and that of
// the single source's alias, which the visitor's build removes from the names of an
// aggregate's output and of its keys only.
type sortStrip struct{ derived, alias string }

// strip is the text without the leading qualifier the build removed.
func (p sortStrip) strip(text string, withAlias bool) string {
	upper := unicode15.ToUpperString(text)
	if p.derived != "" && strings.HasPrefix(upper, p.derived) {
		return text[len(p.derived):]
	}
	if withAlias && p.alias != "" && strings.HasPrefix(upper, p.alias) {
		return text[len(p.alias):]
	}
	return text
}

// sortSlot is what an output slot of a block's select list answers to: its name, which
// a plain select list's item has (an alias, or its column's name), and the expression
// of its item.
type sortSlot struct {
	name       sortIdentity
	hasName    bool
	expression sortIdentity
	has        bool
}

// sortScope is the identities an ORDER BY key is compared with: those of each slot of
// the block's select list and of each of its group keys, in the order of the
// operators' own.
type sortScope struct {
	slots  []sortSlot
	groups []sortIdentity
	hasKey []bool
}

// sourceText is the source text of the expression ctx of the planner's lists, through
// the node of the AST that pairs with it.
func (sq *selectQuery) sourceText(ctx antlrgen.IExpressionContext) (string, error) {
	s, n, err := sq.outputItem(ctx)
	if err != nil {
		return "", err
	}
	return nodeSourceText(s, n), nil
}

// nodeSourceText is the source text of n, a node of the tree of state's document.
func nodeSourceText(s *astState, n ast.Expr) string {
	toks := s.doc.tokensOf()
	if toks == nil {
		return ""
	}
	return newASTSource(toks, nil).canonicalText(n)
}

// keyText is the text of the node of an ORDER BY key: the name the classifier gives a
// column reference or an aggregate call, the source text of any other expression.
func keyText(s *astState, n ast.Expr) string {
	toks := s.doc.tokensOf()
	if toks == nil {
		return ""
	}
	names := newASTSource(toks, s.table())
	switch astShapeOf(n) {
	case shapeColumn:
		return astFullIDName(n.(*ast.ColumnRefExpr).Name())
	case shapeAggregate:
		if f, ok := names.extractAwfFieldsAST(n.(*ast.FuncCallExpr)); ok {
			return f.outName
		}
	}
	return names.canonicalText(n)
}

// operandText is the text of the operand of an aggregate column, before its qualifier
// strip: its bare-column argument, else its expression's text with the constants it
// bound written as pool references, else "*". The expression is the node of the call
// the column was taken from.
func (sq *selectQuery) operandText(ac aggSelectCol) (string, error) {
	arg := ac.aggArg
	if arg == "" && ac.aggExpr != nil {
		bb, err := sq.locatedBlock(ac.aggExpr)
		if err != nil {
			return "", err
		}
		node, _, ok := pairAggregate(bb.state, ac, blockAggregateCalls(bb.block), keyAliases(bb.state, sq, bb.block))
		if !ok {
			return "", unpaired(ac.aggExpr)
		}
		if toks := bb.state.doc.tokensOf(); toks != nil {
			arg = newASTSource(toks, bb.state.table()).operandText(node)
		}
	}
	if arg == "" {
		arg = "*"
	}
	return arg, nil
}

// groupKeyText is the display of a group key as the build wrote it: the text of its
// expression, or its column's name, without the qualifier the build stripped.
func (sq *selectQuery) groupKeyText(k groupKeyRef, withAlias bool) (string, error) {
	text := k.display
	if k.expr != nil {
		var err error
		if text, err = sq.sourceText(k.expr); err != nil {
			return "", err
		}
	}
	stripped := sq.outputStrip.strip(text, withAlias)
	if stripped == text {
		return text, nil
	}
	gk := logicalGroupKeys([]groupKeyRef{k})[0]
	gk.Display = text
	return stripGroupKeyLeadingSegments(gk, stripped).Display, nil
}

// projectionSlot is the slot of the select list's item.
func (sq *selectQuery) projectionSlot(item projItem) (sortSlot, error) {
	if item.isStar() {
		return sortSlot{}, nil
	}
	if item.expr == nil {
		return sortSlot{
			name: sortIdentityOf(item.col.name), hasName: true,
			expression: sortIdentityOf(sq.outputStrip.strip(item.col.name, false)), has: true,
		}, nil
	}
	text, err := sq.sourceText(item.expr)
	if err != nil {
		return sortSlot{}, err
	}
	slot := sortSlot{name: sortIdentityOf(text), hasName: true, expression: sortIdentityOf(text), has: true}
	if item.alias != "" {
		slot.name = sortIdentityOf(item.alias)
	}
	return slot, nil
}

// aggregateSlot is the slot of the column of the post-aggregate projection.
func (sq *selectQuery) aggregateSlot(ac aggSelectCol) (sortSlot, error) {
	switch {
	case ac.outExpr != nil && ac.aggFunc == "":
		text, err := sq.sourceText(ac.outExpr)
		return sortSlot{expression: sortIdentityOf(text), has: true}, err
	case ac.aggFunc != "":
		operand, err := sq.operandText(ac)
		return sortSlot{expression: sortIdentityOf(ac.aggFunc + "(" + sq.outputStrip.strip(operand, true) + ")"), has: true}, err
	case ac.groupCol != "":
		return sortSlot{expression: sortIdentityOf(sq.outputStrip.strip(ac.groupCol, true)), has: true}, nil
	}
	return sortSlot{}, nil
}

// sortScope is the identities of the slots of proj and of the group keys of agg.
func (sq *selectQuery) sortScope(proj *logical.LogicalProject, agg *logical.LogicalAggregate) (*sortScope, error) {
	scope := &sortScope{}
	if proj != nil {
		switch {
		case len(sq.projItems) > 0 && len(sq.projItems) == len(proj.Projections):
			for _, item := range sq.projItems {
				slot, err := sq.projectionSlot(item)
				if err != nil {
					return nil, err
				}
				scope.slots = append(scope.slots, slot)
			}
		case len(sq.postAggSlotCols) > 0 && len(sq.postAggSlotCols) == len(proj.Projections):
			for _, ac := range sq.postAggSlotCols {
				slot, err := sq.aggregateSlot(ac)
				if err != nil {
					return nil, err
				}
				scope.slots = append(scope.slots, slot)
			}
		}
	}
	if agg != nil && len(agg.GroupKeys) > 0 && len(agg.GroupKeys) == len(sq.groupBy) {
		for i, k := range sq.groupBy {
			text, err := sq.groupKeyText(k, true)
			if err != nil {
				return nil, err
			}
			scope.groups = append(scope.groups, sortIdentityOf(text))
			// A key whose Value no step has resolved is bound to no sort key.
			scope.hasKey = append(scope.hasKey, agg.GroupKeys[i].Value != nil)
		}
	}
	return scope, nil
}

// keyIdentity is the identity of the ORDER BY clause ob: of its own node, or, for a
// bare name that is the alias of a GROUP BY key, of that key.
func (sq *selectQuery) keyIdentity(ob orderByClause) (sortIdentity, bool, error) {
	if ob.rawExpr == nil {
		return "", false, nil
	}
	s, n, err := sq.orderByItem(ob)
	if err != nil {
		return "", false, err
	}
	if c, ok := n.(*ast.ColumnRefExpr); ok && c.Name().Len() == 1 && ob.pos == 0 {
		if key, _, aliased := sq.groupByAliasKey(strings.Join(c.Name().NormalizedParts(), ".")); aliased {
			text, err := sq.groupKeyText(key, false)
			return sortIdentityOf(text), err == nil, err
		}
	}
	text := keyText(s, n)
	if astShapeOf(n) == shapeColumn || astShapeOf(n) == shapeAggregate {
		text = sq.outputStrip.strip(text, false)
	}
	return sortIdentityOf(text), true, nil
}

// slotOf is the first slot the identity names: the first item whose name it is, and
// otherwise the first whose expression it is.
func (sc *sortScope) slotOf(id sortIdentity) (int, bool) {
	for i, s := range sc.slots {
		if s.hasName && s.name == id {
			return i, true
		}
	}
	for i, s := range sc.slots {
		if s.has && s.expression == id {
			return i, true
		}
	}
	return 0, false
}

// expressionSlot is the first slot whose expression the identity is.
func (sc *sortScope) expressionSlot(id sortIdentity) (int, bool) {
	for i, s := range sc.slots {
		if s.has && s.expression == id {
			return i, true
		}
	}
	return 0, false
}

// groupOf is the ordinal of the last group key with the identity.
func (sc *sortScope) groupOf(id sortIdentity) (int, bool) {
	for k := len(sc.groups) - 1; k >= 0; k-- {
		if sc.hasKey[k] && sc.groups[k] == id {
			return k, true
		}
	}
	return 0, false
}

// sortBinding is what a test that observes the binding of a block's sort keys is told
// of it: the keys before and after the binding by identity, the block, and the operators
// the keys were bound against.
type sortBinding struct {
	sort        *logical.LogicalSort
	before      []logical.SortKey
	after       []logical.SortKey
	sq          *selectQuery
	proj        *logical.LogicalProject
	agg         *logical.LogicalAggregate
	outputBound []bool
	err         error
}

// sortObserver, when set, is told of every block whose sort keys are bound by identity.
// Tests set it to hold the binding to an oracle; it is nil in production.
var sortObserver atomic.Pointer[func(sortBinding)]

// bindSortKeyIdentities binds the sort keys that name a select-list item or a group key
// by their identity.
func bindSortKeyIdentities(sort *logical.LogicalSort, sq *selectQuery, proj *logical.LogicalProject, agg *logical.LogicalAggregate, outputBound []bool) error {
	var scope *sortScope
	for i := range sort.Keys {
		// A successfully resolved output slot is the SQL binding
		// authority. Its Expr is retained only for diagnostics; matching it again
		// can select another slot when a computed SELECT item is omitted from
		// sq.projItems (for example SELECT score+0 AS id, id AS y ... ORDER BY 2).
		// Never let a later match overwrite the exact projected Value copied by
		// ordinal.
		if outputBound[i] || sort.Keys[i].Pos > 0 {
			continue
		}
		// A key that does not pair is left to the walk of the keys that follows, which
		// reports it.
		id, ok, err := sq.keyIdentity(sq.orderBy[i])
		if err != nil || !ok {
			continue
		}
		if scope == nil {
			var err error
			if scope, err = sq.sortScope(proj, agg); err != nil {
				return err
			}
		}
		if idx, ok := scope.slotOf(id); ok && proj != nil {
			bindKeyToSlot(&sort.Keys[i], proj, idx)
		}
		if !sort.Keys[i].AggregateOutputValueExact {
			if gkOrdinal, ok := scope.groupOf(id); ok {
				slot, visible := scope.expressionSlot(id)
				bindKeyToGroupKey(&sort.Keys[i], sort, proj, agg, gkOrdinal, slot, visible)
			}
		}
	}
	return nil
}

// bindKeyToSlot gives the key the exact Value INSTANCE of the projection's slot:
// ORDER BY resolves in the SELECT output namespace before the input namespace, and
// aggregate index DDL translates this pointer through OutputSlots; an independently
// constructed, type-correct input Value would make every ordered aggregate appear
// absent from its own projection list.
func bindKeyToSlot(key *logical.SortKey, proj *logical.LogicalProject, idx int) {
	if idx >= len(proj.ProjectedValues) || proj.ProjectedValues[idx] == nil {
		return
	}
	key.Value = proj.ProjectedValues[idx]
	if len(proj.AggregateOutputOrdinals) == len(proj.Projections) {
		key.AggregateOutputValueExact = true
	}
}

// bindKeyToGroupKey reads the key off the aggregate's group key of that ordinal.
func bindKeyToGroupKey(key *logical.SortKey, sort *logical.LogicalSort, proj *logical.LogicalProject, agg *logical.LogicalAggregate, gkOrdinal, slot int, visible bool) {
	// The name is spelled FROM the ordinal, off the key the ordinal names.
	explain := aggregateNativeOutputName(agg, gkOrdinal)
	// The sort reads the row ABOVE the outermost operator. Directly over the
	// aggregate that is the AGGREGATE output name; with a visible PROJECTION in
	// between (mixed aliased/uneliased select list) the sort key must read the
	// PROJECTION's OUTPUT column for the same underlying group key, since the
	// aggregate-output bare name is not a column of the projected row.
	//
	// DEFERRED-strip inversion: when the reshaping projection sits ABOVE the
	// sort (a group key read only by ORDER BY defers the strip), the sort reads
	// the AGGREGATE row, and redirecting the key to the projection ALIAS would
	// read a column that exists only above (loud failure), or silently bind a
	// same-named hidden key. Redirect only when the sort is above the projection.
	if proj != nil && visible && slot < len(proj.Projections) && !operatorContains(proj, sort) {
		if slot < len(proj.Aliases) && proj.Aliases[slot] != "" {
			explain = unicode15.ToUpperString(proj.Aliases[slot])
		} else {
			explain = unicode15.ToUpperString(proj.Projections[slot])
		}
	}
	key.Expr = explain
	key.AggregateOutputOrdinal = gkOrdinal
	key.HasAggregateOutputOrdinal = true
	key.Value = nil
}
