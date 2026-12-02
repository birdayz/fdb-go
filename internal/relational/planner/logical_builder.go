// Portions derived from FoundationDB Record Layer (LogicalOperator.java),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"fmt"
	"strings"

	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/functions"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/unicode15"
)

// buildLogicalPlanForQuery is the outer-most builder entry point.
// It handles WITH (CTE) wrapping, then delegates the main query
// body to buildLogicalPlanForQueryBody. Each CTE in the WITH list
// wraps the result in a LogicalCTE; the outermost CTE ends up at
// the root.
func buildLogicalPlanForQuery(q antlrgen.IQueryContext) logical.LogicalOperator {
	if q == nil {
		return nil
	}
	main := buildLogicalPlanForQueryBody(q.QueryExpressionBody())
	if main == nil {
		return nil
	}
	ctesCtx := q.Ctes()
	if ctesCtx == nil {
		return main
	}
	recursive := ctesCtx.RECURSIVE() != nil
	traversal := logical.TraversalAnyOrder
	if clause := ctesCtx.TraversalOrderClause(); clause != nil {
		traversal = logical.TraversalLevelOrder
		if clause.PRE_ORDER() != nil {
			traversal = logical.TraversalPreOrder
		} else if clause.POST_ORDER() != nil {
			traversal = logical.TraversalPostOrder
		}
	}
	// Wrap each named CTE around the accumulated main. Reverse
	// iteration so the first-declared CTE ends up at the root (read
	// top-down in Explain output, matching the SQL text order).
	ctes := ctesCtx.AllNamedQuery()
	for i := len(ctes) - 1; i >= 0; i-- {
		nq := ctes[i]
		name := functions.FullIdToName(nq.GetName())
		var body logical.LogicalOperator
		if inner := nq.Query(); inner != nil {
			body = buildLogicalPlanForQuery(inner)
		}
		if body == nil {
			// CTE body out of builder scope — bail rather than emit
			// a partial tree.
			return nil
		}
		var aliases []string
		if list, ok := nq.GetColumnAliases().(*antlrgen.FullIdListContext); ok && list != nil {
			for _, id := range list.AllFullId() {
				aliases = append(aliases, functions.FullIdToName(id))
			}
		}
		main = logical.NewCTE(name, body, main, recursive,
			logical.CTENamePath(fullIDSegments(nq.GetName())...), logical.CTEColumns(aliases...), logical.CTETraversal(traversal))
	}
	return main
}

// buildLogicalPlanForQueryBody is the general entry point that
// handles both simple SELECT and UNION shapes. It dispatches on the
// query-body shape: QueryTermDefaultContext → simple SELECT;
// SetQueryContext → UNION (N-ary via nested SetQuery). Called from the
// SELECT ExplainFn.
func buildLogicalPlanForQueryBody(body antlrgen.IQueryExpressionBodyContext) logical.LogicalOperator {
	if body == nil {
		return nil
	}
	switch b := body.(type) {
	case *antlrgen.QueryTermDefaultContext:
		simpleTable, ok := b.QueryTerm().(*antlrgen.SimpleTableContext)
		if !ok {
			return nil
		}
		sq, err := extractFromSimpleTable(simpleTable)
		if err != nil {
			return nil
		}
		return buildLogicalPlanForSelect(sq)
	case *antlrgen.SetQueryContext:
		return buildLogicalPlanForUnion(b)
	}
	return nil
}

// buildLogicalPlanForUnion walks a SetQueryContext (UNION ALL or
// UNION DISTINCT) recursively, producing a LogicalUnion whose
// Inputs hold the flattened left-and-right subtrees. The grammar
// nests SetQuery(SetQuery(A, B), C) for A UNION B UNION C; we
// flatten into [A, B, C] when all levels share the same quantifier
// — makes the Explain output read left-to-right. Mixed quantifiers
// keep the original nesting.
//
// Trailing ORDER BY: the ANTLR grammar greedily attaches a trailing
// ORDER BY to the rightmost SimpleTable, but SQL standard says it
// applies to the whole UNION result. Strip it from the right branch
// and wrap the union in a LogicalSort.
func buildLogicalPlanForUnion(setQ *antlrgen.SetQueryContext) logical.LogicalOperator {
	if setQ == nil {
		return nil
	}
	if setQ.ALL() == nil {
		return nil
	}
	left := buildLogicalPlanForQueryBody(setQ.GetLeft())

	// Lift ORDER BY from the right branch before building it.
	var liftedOrder []orderByClause
	var right logical.LogicalOperator
	if rb, ok := setQ.GetRight().(*antlrgen.QueryTermDefaultContext); ok {
		if simpleTable, ok := rb.QueryTerm().(*antlrgen.SimpleTableContext); ok {
			if sq, err := extractFromSimpleTable(simpleTable); err == nil {
				liftedOrder = sq.orderBy
				sq.orderBy = nil
				// A trailing LIMIT on the rightmost branch applies to the
				// whole union, not the right branch alone — drop it here so
				// extractFromSimpleTable's newly-populated sq.limit isn't
				// mis-applied to the right branch (RFC-128). This md==nil
				// path is Explain-only and does not page, so the lift is a
				// no-op; matching the prior behavior (sq.limit was always -1).
				sq.limit = -1
				sq.offset = 0
				right = buildLogicalPlanForSelect(sq)
			}
		}
	}
	if right == nil && liftedOrder == nil {
		right = buildLogicalPlanForQueryBody(setQ.GetRight())
	}
	if left == nil || right == nil {
		return nil
	}
	inputs := []logical.LogicalOperator{left, right}
	if innerUnion, ok := left.(*logical.LogicalUnion); ok && !innerUnion.Distinct {
		inputs = append(append([]logical.LogicalOperator(nil), innerUnion.Inputs...), right)
	}
	return logical.NewUnion(inputs, false)
}

// Phase 3 logical-plan builder — narrow-scope seed.
//
// Converts a parsed `*selectQuery` (the internal struct the embedded
// engine builds today) into a `logical.LogicalOperator` tree. This is
// the first bridge between the parse tree and the Phase 3 skeleton:
// `Plan.Explain()` on the naive Generator now returns a real plan
// tree instead of canonical SQL text, for the query shapes this
// builder recognises.
//
// **Scope.** SELECT (single-table / JOIN / aggregate+GROUP BY+HAVING
// / derived table / UNION) and all DML (INSERT VALUES / INSERT SELECT
// / UPDATE / DELETE). Returns nil for CTE (WITH …) and SELECT
// without FROM. Nil shapes fall through to the canonical-SQL explain
// (the pre-existing Phase 1a placeholder).
//
// Predicates + expressions are carried as canonical source text for
// now (LogicalFilter.PredicateText, LogicalProject.Projections).
// RFC-021 Phase 2 replaces those with real `Value` / `QueryPredicate`
// nodes from the cascades package — at which point the builder grows
// a translation pass from antlrgen.IExpressionContext to Value /
// QueryPredicate.
//
// Output tree shape (innermost to outermost):
//
//	LogicalScan (or derived subtree)
//	  → LogicalFilter    (if WHERE)
//	    → LogicalJoin*   (if joins; chained left-to-right)
//	      → LogicalAggregate (if GROUP BY / aggregates / HAVING)
//	        → LogicalSort    (if ORDER BY)
//	          → LogicalLimit (if LIMIT or OFFSET)
//	            → LogicalProject (unless SELECT *)

// derivedSourceCarrier exports a body under one runtime identity without
// rewriting anything inside it. Alias retains the SQL qualifier for admission;
// Name is the private CTE registration key used by Main's scan.
func derivedSourceCarrier(alias, binding string, body logical.LogicalOperator) *logical.LogicalCTE {
	if binding == "" {
		binding = alias
	}
	cte := logical.NewCTE(binding, body, logical.NewScan(binding, "", binding), false)
	cte.Alias = alias
	cte.Binding = binding
	return cte
}

// buildLogicalPlanForSelect returns a LogicalOperator tree for the parsed
// selectQuery, or nil when a source cannot be built.
func buildLogicalPlanForSelect(sq *selectQuery) logical.LogicalOperator {
	if sq == nil {
		return nil
	}

	op, ok := buildSelectFromSource(sq)
	if !ok {
		return nil
	}

	// JOINs chain left-to-right from the primary scan. Each join wraps
	// the current op as Left and scans the joined table as Right.
	// Produces `InnerJoin(on ...) → LeftScan → RightScan` nested as
	// the logical operator tree expects.
	sq.joinNodes = nil
	for _, j := range sq.joins {
		right, ok := buildJoinRightSource(sq, j)
		if !ok {
			return nil
		}
		onText := ""
		if j.onExpr != nil {
			onText = canonicalTextOf(j.onExpr)
		}
		join := logical.NewJoin(op, right, logicalJoinKind(j), onText)
		sq.joinNodes = append(sq.joinNodes, join)
		op = join
	}

	if sq.whereExpr != nil {
		// Carry the canonical WHERE text — renders in Explain as
		// `Filter(<text>)`. Future: translate to QueryPredicate tree.
		op = logical.NewFilter(op, canonicalTextOf(sq.whereExpr))
	}

	return buildSelectShell(op, sq, "")
}

// buildSelectFromSource builds the FROM-source subtree of a select; ok is false
// when a source cannot be built.
func buildSelectFromSource(sq *selectQuery) (op logical.LogicalOperator, ok bool) {
	// Build the FROM-source subtree. Either a plain table scan or a
	// derived table (subquery in FROM). For derived tables we
	// recursively build the inner logical plan and wrap it as a CTE
	// so that the user-supplied alias (e.g. "sq1") is preserved in
	// the logical tree. The CTE wrapper ensures that sourceAlias
	// (used by the NLJ rule to set outerAlias/innerAlias on the
	// physical plan) returns the derived-table alias rather than the
	// underlying table name. Without this, column qualification in
	// mergeRows uses the wrong qualifier and projections like
	// "sq1.x" resolve to NULL.
	if sq.tableName == "" && sq.derivedQuery == nil && sq.inlineValues == nil {
		op = logical.NewSingleton()
	} else if sq.inlineValues != nil {
		var err error
		op, err = buildInlineValuesLogical(sq.inlineValues, sq.tableAlias, sq.bindingID, nil)
		if err != nil {
			return nil, false
		}
	} else if sq.derivedQuery != nil {
		// The catalog-aware inner plan when one was pre-built, exactly as the
		// join legs below do. The recursive text-only build is the fallback for
		// a caller that never went through the catalog path; taking it while a
		// resolved plan exists loses every ProjectedValue in the body.
		innerOp := sq.catalogAwareInnerPlan
		if innerOp == nil && sq.enclosingScope == nil {
			// Build the complete metadata-free child without sealing it before
			// its enclosing WITH exists. The owner binds the assembled graph.
			innerOp = buildLogicalPlanForQuery(sq.derivedQuery)
		}
		if innerOp == nil {
			// Derived query is out of the inner builder's scope — bail
			// rather than emit a misleading partial tree.
			return nil, false
		}
		// Wrap as CTE so the alias surfaces in the logical tree — for
		// the no-joins case too: the wrapper is the tree's one alias
		// carrier for derived tables, and a bare innerOp loses it
		// (sourceAlias walks to the BASE table; a correlated EXISTS on
		// the derived alias then binds the outer row under the wrong
		// name). The sub-build's star-expanded blocks are built by THIS
		// builder, so dropping the wrapper here would undo the visitor
		// path's alias fidelity.
		op = derivedSourceCarrier(sq.tableName, sq.bindingID, innerOp)
	} else if clause := primaryUnnestClause(sq.tableName, sq.tableAlias, sq.tableAliasExplicit, sq.tableAtAlias, sq.sourceSegments, sq.bindingID); primaryIsCorrelatedUnnest(sq.enclosingScope, clause, sq.resolvesToTable) {
		op = lateralUnnestCandidate(clause, sq.resolvesToTable)
	} else if sq.tableAtAlias != "" && sq.resolvesToTable == nil {
		// Without metadata nothing classifies the first item, and a scan would
		// drop its AT silently. Keep it an unnest node carrying the AT: the
		// metadata-free EXPLAIN shows it, and planning it refuses it (no
		// binding), where a catalog build decided it already
		// (rejectPrimaryAtOnTable).
		asAlias, atAlias := unnestAliases(clause)
		op = &logical.LogicalUnnest{Segments: clause.segments, Alias: asAlias, AtAlias: atAlias, Binding: clause.bindingID}
	} else {
		scan := logical.NewScan(sq.tableName, sq.tableAlias, sq.sourceSegments...)
		scan.Source = sq.resolvedSource
		scan.Binding = sq.bindingID
		op = scan
	}
	return op, true
}

// buildJoinRightSource builds the right-hand source of one join leg.
func buildJoinRightSource(sq *selectQuery, j joinClause) (logical.LogicalOperator, bool) {
	var right logical.LogicalOperator
	if j.inlineValues != nil {
		var err error
		right, err = buildInlineValuesLogical(j.inlineValues, j.alias, j.bindingID, nil)
		if err != nil {
			return nil, false
		}
	} else if j.catalogAwareInnerPlan != nil {
		// catalogAwareInnerPlan is the inner plan built through the
		// catalog-aware path. Wrap it in a CTE so the join alias
		// is preserved (same logic as the primary source above).
		if j.alias != "" {
			right = derivedSourceCarrier(j.alias, j.bindingID, j.catalogAwareInnerPlan)
		} else {
			right = j.catalogAwareInnerPlan
		}
	} else if j.derivedQuery != nil {
		var innerRight logical.LogicalOperator
		if sq.enclosingScope == nil {
			innerRight = buildLogicalPlanForQuery(j.derivedQuery)
		}
		if innerRight == nil {
			return nil, false
		}
		// Wrap as CTE so the alias surfaces in sourceAlias.
		if j.alias != "" {
			right = derivedSourceCarrier(j.alias, j.bindingID, innerRight)
		} else {
			right = innerRight
		}
	} else if u := lateralUnnestCandidate(j, sq.resolvesToTable); u != nil {
		// A comma source that may be a lateral array unnest
		// (`FROM t, t.arr AS x [AT ord]`); the translator classifies it
		// against the scope. This metadata-less path cannot run Java's
		// table-first check (nil resolver); a template-qualified table
		// mis-classified here is demoted to a scan by
		// demoteQualifiedTableUnnest once metadata is in scope. RFC-142.
		right = u
	} else {
		sc := logical.NewScan(j.tableName, j.alias, j.segments...)
		sc.Source = j.resolvedSource
		sc.Binding = j.bindingID
		right = sc
	}
	return right, true
}

// logicalJoinKind maps the parsed join type to the logical join kind.
func logicalJoinKind(j joinClause) logical.JoinKind {
	var kind logical.JoinKind
	switch j.joinType {
	case joinTypeLeft:
		kind = logical.JoinLeft
	case joinTypeRight:
		kind = logical.JoinRight
	case joinTypeFull:
		kind = logical.JoinFull
	default:
		kind = logical.JoinInner
	}
	return kind
}

// buildPostAggregateProjection builds the LogicalProject that sits on top of a
// LogicalAggregate when the SELECT list mixes aggregate outputs with computed
// post-aggregate expressions (e.g. COUNT(*)+1 AS x) and/or group columns. It
// lists ALL visible columns in SELECT-list order: aggregate outputs and group
// columns as plain column references, computed expressions as expressions to
// evaluate, and carries each column's output alias.
//
// This is the SINGLE source of post-aggregate projection truth shared by both
// SELECT builders — visitSelectGroupBy (standalone SELECTs) and buildSelectShell
// (the legacy UNION-branch / derived-table path). Keeping it shared prevents the
// alias-handling divergence RFC-079 fixed: the legacy path used to build the
// projection with nil aliases, so a UNION branch's `COUNT(*)+1 AS x` lost its `x`
// alias and a by-name read of the union output returned NULL.
//
// Returns (nil, nil) when no visible column produces a projection. strip removes
// the caller's column qualifier (derived-table / table-alias prefix); it differs
// between the two callers, so it is passed in. The returned antlr slice is the
// per-column post-aggregate expression contexts (nil for plain references), which
// the caller stores as postAggExprs for Value resolution.
func buildPostAggregateProjection(op logical.LogicalOperator, aggCols []aggSelectCol, strip func(string) string) (*logical.LogicalProject, []antlrgen.IExpressionContext, []aggSelectCol) {
	var allProj []string
	var allAliases []string
	var sqlNames []string
	var allAntlr []antlrgen.IExpressionContext
	var slotCols []aggSelectCol
	var outputOrdinals []int
	hasAlias := false
	var slots []logical.AggregateOutputSlot
	if agg, ok := op.(*logical.LogicalAggregate); ok {
		slots = agg.OutputSlots
	}
	ordered := aggregateColumnsInSelectOrder(aggCols)
	for i, colIdx := range ordered {
		ac := aggCols[colIdx]
		name, alias, expr := aggregateProjectionItem(ac, strip)
		if name == "" {
			continue
		}
		sqlName := aggregateOutputSQLName(ac)
		sqlNames = append(sqlNames, sqlName)
		if sqlName == "" {
			// Materialize an anonymous result field without naming the SQL
			// expression. The accumulator is still read by its native ordinal.
			alias = fmt.Sprintf("_%d", i)
		}
		allProj = append(allProj, name)
		allAntlr = append(allAntlr, expr)
		slotCols = append(slotCols, ac)
		allAliases = append(allAliases, alias)
		if alias != "" {
			hasAlias = true
		}
		ordinal := invalidAggregateOutputOrdinal
		if i < len(slots) {
			ordinal = slots[i].NativeOrdinal
		}
		outputOrdinals = append(outputOrdinals, ordinal)
	}
	if len(allProj) == 0 {
		return nil, nil, nil
	}
	var aliases []string
	if hasAlias {
		aliases = allAliases
	}
	proj := logical.NewProject(op, allProj, aliases)
	// Mark outExpr slots as computed (need Value resolution). Aggregate output
	// and groupCol slots are column references to the aggregate's output — NOT
	// computed.
	computed := make([]bool, len(allProj))
	for i, e := range allAntlr {
		computed[i] = e != nil
	}
	proj.IsComputed = computed
	proj.AggregateOutputOrdinals = outputOrdinals
	proj.SQLNames = sqlNames
	return proj, allAntlr, slotCols
}

// buildSelectShell builds the Aggregate/Sort/Limit/Projection/Distinct
// shell on top of an already-built FROM source. Shared between
// buildLogicalPlanForSelect (plain tables) and the derived-table path.
// stripPrefix, when non-empty, is removed from column names (derived
// table qualifier like "X.").
func buildSelectShell(op logical.LogicalOperator, sq *selectQuery, stripPrefix string) logical.LogicalOperator {
	sq.outputStrip = sortStrip{derived: stripPrefix}
	strip := func(s string) string {
		if stripPrefix != "" && strings.HasPrefix(unicode15.ToUpperString(s), stripPrefix) {
			return s[len(stripPrefix):]
		}
		return s
	}

	if sq.countStar || len(sq.aggCols) > 0 || len(sq.groupBy) > 0 {
		op = buildShellAggregate(op, sq, strip)
	}

	if len(sq.orderBy) > 0 {
		op = buildShellSort(op, sq, strip)
	}

	if len(sq.postSortStrip) > 0 {
		op = newPostSortStripProject(op, sq.postSortStrip)
	}

	// Projection: skip when the projection is SELECT * (projItems is
	// nil per the selectQuery doc).
	if sq.projItems != nil {
		op = buildShellProjection(op, sq, strip)
	}

	if sq.distinct {
		op = logical.NewDistinct(op)
	}

	// LIMIT is the OUTERMOST operator — applied LAST, after projection and
	// DISTINCT, per SQL semantics (RFC-128). sq.limit < 0 means "no limit";
	// offset alone (LIMIT -1 OFFSET N) renders via LogicalLimit's
	// negative-limit Offset(N) branch.
	if sq.limit >= 0 || sq.offset > 0 {
		op = logical.NewLimit(op, sq.limit, sq.offset)
	}

	return op
}

// buildShellAggregate wraps op in the Aggregate (and its post-aggregate
// projection) for a GROUP BY / aggregate select.
func buildShellAggregate(op logical.LogicalOperator, sq *selectQuery, strip func(string) string) logical.LogicalOperator {
	// Aggregate / GROUP BY. Three shapes collapse here:
	//   - Bare COUNT(*): no group keys, single COUNT(*) aggregate.
	//   - GROUP BY without aggregates: just the group keys.
	//   - Mixed: aggCols carries both group-col and agg-function
	//     entries with outName.
	keys := logicalGroupKeys(sq.groupBy)
	for i := range keys {
		stripped := strip(keys[i].Display)
		if stripped != keys[i].Display {
			keys[i] = stripGroupKeyLeadingSegments(keys[i], stripped)
		}
	}
	aggCalls, aggSources, hasDistinct := logicalAggregateCalls(sq.aggCols, sq.countStar, strip)
	outputAggCols := visibleAggregateOutputColumns(sq.aggCols, sq.countStar, sq.countStarAlias)
	aggAliases := make([]string, len(aggCalls))
	aggOp := logical.NewAggregate(op, keys, aggCalls, aggAliases, sq.havingExpr != nil)
	aggOp.OuterCorrelations = aggregateOuterCorrelations(sq.enclosingScope, op)
	sq.aggBind = newAggBinding(aggOp, aggSources, len(sq.aggCols))
	aggOp.HasDistinctAggregate = hasDistinct
	aggOp.OutputSlots = buildAggregateOutputSlots(keys, outputAggCols, strip)
	op = aggOp

	// Every SQL aggregate has one public output boundary. It stays above
	// ORDER BY so hidden accumulators remain available on the private
	// canonical [keys..., calls...] row.
	if proj, antlr, slotCols := buildPostAggregateProjection(op, outputAggCols, strip); proj != nil {
		sq.postAggSlotCols = slotCols
		sq.postSortStrip = postSortStripSlotsOf(proj)
		sq.postAggExprs = antlr
	}
	return op
}

// buildShellSort wraps op in the LogicalSort for the select's ORDER BY.
func buildShellSort(op logical.LogicalOperator, sq *selectQuery, strip func(string) string) logical.LogicalOperator {
	keys := make([]logical.SortKey, 0, len(sq.orderBy))
	for _, ob := range sq.orderBy {
		keys = append(keys, shellSortKey(ob, sq, strip))
	}
	return logical.NewSort(op, keys)
}

// shellSortKey builds the sort key of one ORDER BY item.
func shellSortKey(ob orderByClause, sq *selectQuery, strip func(string) string) logical.SortKey {
	outputPos := ob.pos
	if len(sq.postSortStrip) > 0 {
		if outputPos == 0 {
			outputPos, _ = selectOutputAliasPosition(ob.rawExpr, postSortStripSQLNames(sq.postSortStrip))
		}
		if outputPos >= 1 && outputPos <= len(sq.postSortStrip) {
			ob.colName = sq.postSortStrip[outputPos-1].projection
			ob.bare, ob.qualifier, ob.qualified, ob.segs = ob.colName, "", false, nil
		}
	}
	// Keep selected-output ownership in the key, not in the parser's
	// numeric-syntax position. Rebased text must never bind another alias.
	dir := logical.SortAsc
	if !ob.ascending {
		dir = logical.SortDesc
	}
	expr := strip(ob.colName)
	if expr == "" && ob.rawExpr != nil {
		expr = canonicalTextOf(ob.rawExpr)
	}
	// A POSITIONAL key's resolved name is ALIAS-preferred
	// (resolveSelectListPosition), but this sort sits BELOW the
	// projection: the alias does not exist there and may collide
	// with a same-named SOURCE column (`SELECT id AS score …
	// ORDER BY 1` must sort by id, never the SCORE column).
	// Rebase to the item's UNDERLYING text; Pos still rides along
	// for output-slot baking where the input IS a projection.
	if ob.pos >= 1 && ob.pos <= len(sq.projItems) && sq.projItems[ob.pos-1].col.name != "" {
		expr = strip(sq.projItems[ob.pos-1].col.name)
		// Rebased to the underlying projection text — segments
		// follow the same internal-name rule.
		ob.bare, ob.qualifier, ob.qualified, ob.segs = expr, "", false, nil
	}
	nullsFirst := ob.ascending
	if ob.nullsFirst != nil {
		nullsFirst = *ob.nullsFirst
	}
	// Pos is pure INFORMATION (the ordinal into THIS select's
	// list), never a bake directive: bindSortKeys resolves
	// it into the OUTER projection's typed item Value (clearing
	// Pos), and the translator bakes a surviving Pos only into a
	// select-list-carrying input (the aggregate reshaping
	// projection or a union) — never a derived source's slots.
	sk := logical.SortKey{
		Expr:       expr,
		Dir:        dir,
		NullsFirst: nullsFirst,
		Pos:        outputPos,
		BareRef:    ob.bareRef,
		Bare:       ob.bare,
		Qualifier:  ob.qualifier,
		Qualified:  ob.qualified,
		Segs:       append([]string(nil), ob.segs...),
	}
	if outputPos >= 1 && outputPos <= len(sq.postSortStrip) {
		if ordinal, ok := sq.postSortStrip[outputPos-1].outputOrdinal(); ok {
			sk.AggregateOutputOrdinal = ordinal
			sk.HasAggregateOutputOrdinal = true
		}
	}
	if ob.bare != "" && expr != ob.colName {
		// A COLUMN key stripped/rebased to an internal name — bare
		// from here on (the group-key strip rule). Expression keys
		// keep zero segments: their Expr is a rendering, never a
		// reference.
		sk.Bare, sk.Qualifier, sk.Qualified, sk.Segs = expr, "", false, nil
	}
	return sk
}

// buildShellProjection wraps op in the select-list LogicalProject.
func buildShellProjection(op logical.LogicalOperator, sq *selectQuery, strip func(string) string) logical.LogicalOperator {
	projs := make([]string, len(sq.projItems))
	aliases := make([]string, len(sq.projItems))
	computed := make([]bool, len(sq.projItems))
	refs := make([]logical.ColumnRef, len(sq.projItems))
	for i, item := range sq.projItems {
		projs[i] = strip(item.col.name)
		refs[i] = projColRef(item.col, projs[i])
		if item.expr != nil {
			projs[i] = strings.TrimSpace(canonicalTextOf(item.expr))
			computed[i] = true
			refs[i] = logical.ColumnRef{}
		}
		aliases[i] = item.alias
	}
	proj := logical.NewProject(op, projs, aliases)
	proj.IsComputed = computed
	proj.ProjectionRefs = refs
	op = proj
	return op
}

// selectOutputAliasPositionAST is selectOutputAliasPosition for the key's AST
// expression.
func selectOutputAliasPositionAST(authored ast.Expr, outputNames []string) (position, matches int) {
	name, _, _, segments := splitColumnRefAST(authored)
	return outputAliasPosition(name, len(segments), outputNames)
}

// outputAliasPosition is the position of the one output name that name is, when
// it is a plain name of one segment; matches counts the names that are it.
func outputAliasPosition(name string, segments int, outputNames []string) (position, matches int) {
	if segments == 1 {
		for i, alias := range outputNames {
			if alias != "" && alias == name {
				position = i + 1
				matches++
			}
		}
	}
	if matches != 1 {
		position = 0
	}
	return position, matches
}

// selectOutputAliasPosition resolves a bare ORDER BY name to its visible SELECT
// slot, before any GROUP alias or projection-name rewriting. Qualified references
// and computed expressions do not name output aliases.
// The caller carries this position through rebasing instead of resolving the
// selected expression's rendering as another name. Ambiguous names select no
// owner; semantic validation reports their match count before source resolution.
func selectOutputAliasPosition(authored antlrgen.IExpressionContext, outputNames []string) (position, matches int) {
	name, _, _, segments := splitColumnRef(authored)
	return outputAliasPosition(name, len(segments), outputNames)
}
