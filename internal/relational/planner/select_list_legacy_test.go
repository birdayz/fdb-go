package planner

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/functions"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/relapi"
)

// The SELECT list was classified from the parse tree by the functions below. They are
// kept as they were, as the oracle of the binder's classification (select_list_oracle_test.go):
// the whole binary's every block is classified both ways and the two classifications are
// held to be the same, field by field.

// legacyClassifyBlock is classifyBlock with the list classified from the parse tree.
func legacyClassifyBlock(simpleTable *antlrgen.SimpleTableContext, expandStar starExpander) (*selectClassification, error) {
	if expandStar == nil && simpleTable.FromClause() == nil {
		expandStar = noFromStarExpander
	}
	selElems := simpleTable.SelectElements()
	st := &selectClassifier{expandStar: expandStar, block: newBlockRef(simpleTable)}
	st.slots = legacySelectOutputSlots(simpleTable, expandStar)
	if selElems != nil {
		if err := st.legacyClassifySelectList(); err != nil {
			return nil, err
		}
	}
	return st.legacyClassifyClauses(simpleTable)
}

func legacySelectOutputSlots(simpleTable *antlrgen.SimpleTableContext, expandStar starExpander) []selectOutputSlot {
	var slots []selectOutputSlot
	if simpleTable.SelectElements() == nil {
		return slots
	}
	for _, element := range simpleTable.SelectElements().AllSelectElement() {
		slot := selectOutputSlot{element: element, source: element}
		qualifier, star := "", false
		switch e := element.(type) {
		case *antlrgen.SelectStarElementContext:
			star = true
		case *antlrgen.SelectQualifierStarElementContext:
			if e.Uid() != nil {
				qualifier, star = functions.NormalizeIdentifier(e.Uid().GetText()), true
			}
		case *antlrgen.SelectExpressionElementContext:
			slot.alias = functions.SelectOutputAlias(e)
			name, err := legacyColumnNameFromExpr(e.Expression(), "SELECT expression")
			if err != nil {
				name = canonicalTextOf(e.Expression())
			}
			slot.name = name
		}
		if star && expandStar != nil {
			if columns, ok := expandStar(qualifier); ok {
				for _, col := range columns {
					slots = append(slots, selectOutputSlot{column: &col, name: col.name, alias: col.bare, source: element})
				}
				continue
			}
		}
		// Parse-only callers without exact source attributes retain their star
		// placeholder. They cannot validate its positional width.
		slots = append(slots, slot)
	}
	return slots
}

// legacyClassifySelectList classifies every SELECT element into projItems / aggCols,
// promotes aggregate-wrapping expressions, snapshots the alias arrays and
// demotes plain columns that sit beside aggregates.
func (st *selectClassifier) legacyClassifySelectList() error {
	for selectIdx, slot := range st.slots {
		if err := st.legacyClassifySlot(slot, selectIdx); err != nil {
			return err
		}
	}
	st.legacyPromoteWrappedAggregates()
	// Snapshot the original SELECT list before any reclassification clears it.
	st.selectItemsSnapshot = append([]projItem(nil), st.projItems...)
	return st.legacyDemoteProjColsToGroupRefs()
}

// legacyClassifySlot classifies one SELECT output slot.
func (st *selectClassifier) legacyClassifySlot(slot selectOutputSlot, selectIdx int) error {
	selectOrdinal := selectIdx + 1
	if slot.column != nil {
		col := *slot.column
		col.selectOrdinal = selectOrdinal
		st.projItems = append(st.projItems, columnItem(col, slot.alias))
		return nil
	}
	switch e := slot.element.(type) {
	case *antlrgen.SelectStarElementContext:
		if len(st.slots) > 1 {
			st.projItems = append(st.projItems, starItem(projCol{selectOrdinal: selectOrdinal}, ""))
		}
		// A sole SELECT * preserves the complete visible source row.
	case *antlrgen.SelectQualifierStarElementContext:
		// SELECT <qualifier>.* either alone or mixed with named
		// columns. Alone: use the legacy projQualifier / nil-projItems
		// path. Mixed: record as a star item in projItems to be
		// expanded at execution time against the FROM sources.
		if e.Uid() == nil {
			return api.NewError(api.ErrCodeUnsupportedOperation,
				"SELECT <qualifier>.* missing qualifier")
		}
		qual := functions.NormalizeIdentifier(e.Uid().GetText())
		if len(st.slots) == 1 {
			st.projQualifier = qual
		} else {
			st.projItems = append(st.projItems, starItem(projCol{selectOrdinal: selectOrdinal}, qual)) // sentinel; actual names resolved at execution
		}
	case *antlrgen.SelectExpressionElementContext:
		return st.legacyClassifySelectExpression(e, selectOrdinal)
	default:
		return api.NewErrorf(api.ErrCodeUnsupportedOperation,
			"unsupported SELECT element type %T", slot.element)
	}
	return nil
}

// legacyClassifySelectExpression classifies a SELECT expression element as
// COUNT(*), an aggregate, a computed expression or a plain column.
func (st *selectClassifier) legacyClassifySelectExpression(e *antlrgen.SelectExpressionElementContext, selectOrdinal int) error {
	if checkCountStar(e) && len(st.slots) == 1 {
		st.countStar = true
		st.countStarAlias = functions.SelectOutputAlias(e)
	} else if fn, argCol, argExpr, alias, isDistinct, argQual, argBare, argQualifier, argSegs, isAgg := extractAggFunc(e); isAgg {
		if containsNestedAggregateInSelectElement(e, argExpr) {
			return api.NewError(api.ErrCodeUnsupportedOperation,
				"unsupported nested aggregate(s)")
		}
		ac := aggSelectCol{outName: alias, outputAliased: functions.SelectOutputAlias(e) != "", selectOrdinal: selectOrdinal, aggFunc: fn, aggCall: selectElementAwf(e), aggArg: argCol, aggExpr: argExpr, aggDistinct: isDistinct, aggArgQualified: argQual, aggArgBare: argBare, aggArgQualifier: argQualifier, aggArgSegs: argSegs, visible: true}
		ac.aggOperand = aggOperandCanonicalText(argExpr)
		if fn == "ARRAY_AGG" {
			ac.aggIgnoreNulls, ac.aggLimit, ac.aggOrderBy = selectElementArrayAggOptions(e)
		}
		st.aggCols = append(st.aggCols, ac)
	} else {
		colName, alias, nameErr := selectExprToColumnName(e)
		var expr antlrgen.IExpressionContext
		if nameErr != nil {
			// Not a plain column name — treat as a computed
			// expression. The internal column name uses
			// either the user-given AS alias (preserves the
			// user's chosen identifier) or the raw expression
			// text as a unique-per-slot internal token. Keep
			// `alias` empty when no user alias was provided
			// — downstream projection-binding distinguishes
			// "user gave an alias" from "we fabricated a
			// name" via this empty-string convention. The
			// JDBC name layer (jdbcColumnName) emits "_N"
			// for anonymous-computed slots.
			alias = functions.SelectOutputAlias(e)
			if alias != "" {
				colName = alias
			} else {
				colName = canonicalTextOf(e.Expression())
			}
			expr = e.Expression()
		}
		st.legacyClassifyNonAggregateSelectElement(e, selectOrdinal, colName, alias, expr)
	}
	return nil
}

// legacyClassifyNonAggregateSelectElement routes a non-aggregate SELECT expression
// either into aggCols (mixed aggregate query) or into projItems.
func (st *selectClassifier) legacyClassifyNonAggregateSelectElement(e *antlrgen.SelectExpressionElementContext, selectOrdinal int, colName, alias string, expr antlrgen.IExpressionContext) {
	if len(st.aggCols) > 0 {
		// Mixed aggregate query. Three classifications for
		// the trailing SELECT element based on what the
		// expression references:
		//   - wraps aggregates → harvest any novel inner
		//     aggregates (add as non-visible accumulators)
		//     and route the expression itself to outExpr.
		//   - constant-only (no columns) → outExpr so it's
		//     emitted once per group like SUM does.
		//   - bare column or column-only expression →
		//     group-by reference.
		outName := func() string {
			if alias != "" {
				return alias
			}
			return colName
		}()
		switch {
		case expr != nil && len(harvestAggregates(expr)) > 0:
			// Harvest aggregates that aren't already
			// accumulated. `SELECT SUM(a), SUM(b)+1`:
			// SUM(a) is already in aggCols (bare), SUM(b)
			// is novel — must be added as non-visible so
			// the rowMap at emit time has SUM(b) available
			// for outExpr evaluation. Dedup by outName.
			existingNames := make(map[string]struct{}, len(st.aggCols))
			for _, ac := range st.aggCols {
				existingNames[ac.outName] = struct{}{}
			}
			for _, h := range harvestAggregates(expr) {
				if _, seen := existingNames[h.outName]; seen {
					continue
				}
				// h.visible stays false — inner aggregate not in user's SELECT list.
				st.aggCols = append(st.aggCols, h)
				existingNames[h.outName] = struct{}{}
			}
			st.aggCols = append(st.aggCols, aggSelectCol{outName: outName, selectOrdinal: selectOrdinal, outExpr: expr, selectExprHasAggregate: true, outputAliased: alias != "", visible: true})
		case expr != nil && !exprReferencesColumn(expr):
			st.aggCols = append(st.aggCols, aggSelectCol{outName: outName, selectOrdinal: selectOrdinal, outExpr: expr, outputAliased: alias != "", visible: true})
		case expr != nil:
			// Expression references columns but contains no
			// aggregates. Java permits this when the columns
			// are all in GROUP BY (the expression value is
			// constant per group, e.g. `SELECT a+b FROM t
			// GROUP BY a, b`). Route to outExpr so it's
			// evaluated post-aggregation against the rowMap
			// (which holds group-by column values). If the
			// expression touches a column NOT in GROUP BY,
			// the rowMap lookup errors at emit time with
			// "column not in row" — close to SQL standard's
			// 42803 grouping_error.
			st.aggCols = append(st.aggCols, aggSelectCol{outName: outName, selectOrdinal: selectOrdinal, outExpr: expr, outputAliased: alias != "", visible: true})
		default:
			gcBare, gcQual, gcQualified, gcSegs := splitColumnRef(e.Expression())
			if gcBare == "" {
				gcBare = colName
			}
			st.aggCols = append(st.aggCols, aggSelectCol{outName: outName, selectOrdinal: selectOrdinal, groupCol: colName, outputInheritedName: gcBare, groupColBare: gcBare, groupColQualifier: gcQual, groupColQualified: gcQualified, groupColSegs: gcSegs, outputAliased: alias != "", visible: true})
		}
	} else {
		pc := projCol{name: colName, selectOrdinal: selectOrdinal}
		if expr == nil {
			// Plain column reference: parse-tree segments.
			pc.bare, pc.qualifier, pc.qualified, pc.segs = splitColumnRef(e.Expression())
		}
		st.projItems = append(st.projItems, newProjItem(pc, alias, expr)) // computed only when expr is non-nil
	}
}

// SELECT-list expressions that wrap aggregate function calls (e.g.
// `SUM(a) + SUM(b)`, `COALESCE(SUM(v), 0)`, `CASE WHEN COUNT(*)>0
// THEN 'yes' ELSE 'no' END`) don't match extractAggFunc at the
// top level, so they land in projItems as computed items holding
// the expression text. Promote each such slot to an aggSelectCol
// with an outExpr (evaluated post-aggregation against the rowMap),
// harvest the referenced aggregates as non-visible accumulators, and
// drop the item from projItems. Has to happen before the plain-col
// reclassification below so those slots aren't treated as
// group-by references.
func (st *selectClassifier) legacyPromoteWrappedAggregates() {
	if len(st.projItems) > 0 {
		var newItems []projItem
		var promoted []aggSelectCol
		existing := make(map[string]struct{}, len(st.aggCols))
		for _, ac := range st.aggCols {
			existing[ac.outName] = struct{}{}
		}
		for _, item := range st.projItems {
			if item.expr == nil {
				newItems = append(newItems, item)
				continue
			}
			harvested := harvestAggregates(item.expr)
			if len(harvested) == 0 {
				newItems = append(newItems, item)
				continue
			}
			for _, h := range harvested {
				if _, seen := existing[h.outName]; seen {
					continue
				}
				existing[h.outName] = struct{}{}
				// h.visible stays false — inner aggregate not in user's SELECT list.
				promoted = append(promoted, h)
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
			st.projItems = newItems
			st.aggCols = append(st.aggCols, promoted...)
		}
	}
}

func (st *selectClassifier) legacyDemoteProjColsToGroupRefs() error {
	// If we found aggregate functions mixed with plain columns, the plain cols
	// that were added to projItems before the first aggregate need to be re-
	// classified. Bare columns become group-by references; expressions with
	// no column refs (literal constants like `SELECT 1, SUM(v)`) become
	// outExpr slots so they're emitted once per group without requiring
	// a GROUP BY clause or a field-descriptor lookup. Star slots can't be
	// demoted either way. Note: the GROUP BY / HAVING parsers haven't run
	// yet at this point, so we can't redirect groupCol to match a GROUP
	// BY expression here — that lookup happens in the HAVING-harvest
	// reclassification later when sq.groupBy is populated.
	if len(st.aggCols) > 0 && len(st.projItems) > 0 {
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
			slotExpr := item.expr
			switch {
			case slotExpr != nil && !exprReferencesColumn(slotExpr):
				extra[i] = aggSelectCol{outName: out, selectOrdinal: c.selectOrdinal, outExpr: slotExpr, outputAliased: item.alias != "", visible: true}
			case slotExpr != nil:
				// Expression on group-by columns (no aggregates, no
				// constants-only). Java permits this when all referenced
				// columns are in GROUP BY. Route to outExpr — evaluated
				// post-aggregation against the rowMap holding group-by
				// values. Symmetric with the in-SELECT-loop case at the
				// mixed-agg classification site above.
				extra[i] = aggSelectCol{outName: out, selectOrdinal: c.selectOrdinal, outExpr: slotExpr, outputAliased: item.alias != "", visible: true}
			default:
				extra[i] = aggSelectCol{outName: out, selectOrdinal: c.selectOrdinal, groupCol: c.name, groupColValue: c.bound, outputInheritedName: colBareOrName(c), groupColBare: colBareOrName(c), groupColQualifier: c.qualifier, groupColQualified: c.qualified, groupColSegs: c.segs, outputAliased: item.alias != "", visible: true}
			}
		}
		st.aggCols = append(extra, st.aggCols...)
		st.projItems = nil
	}
	return nil
}

// selectElementAwf is the aggregate call a SELECT element consists of, or nil
// when the element is anything else, SUM(a) IS NULL and COUNT(*) IN (0) included.
func selectElementAwf(e *antlrgen.SelectExpressionElementContext) *antlrgen.AggregateWindowedFunctionContext {
	fc, ok := unpredicatedAtom(e.Expression()).(*antlrgen.FunctionCallExpressionAtomContext)
	if !ok {
		return nil
	}
	agg, ok := fc.FunctionCall().(*antlrgen.AggregateFunctionCallContext)
	if !ok {
		return nil
	}
	awf, _ := agg.AggregateWindowedFunction().(*antlrgen.AggregateWindowedFunctionContext)
	return awf
}

// checkCountStar returns true if e is a bare COUNT(*) expression.
func checkCountStar(e *antlrgen.SelectExpressionElementContext) bool {
	awf := selectElementAwf(e)
	return awf != nil && awf.COUNT() != nil && awf.STAR() != nil
}

// selectElementArrayAggOptions reads ARRAY_AGG's options and in-call ORDER BY
// items off a SELECT element extractAggFunc accepted.
func selectElementArrayAggOptions(e *antlrgen.SelectExpressionElementContext) (bool, int, []antlrgen.IExpressionContext) {
	awf := selectElementAwf(e)
	if awf == nil {
		return false, values.ArrayAggNoLimit, nil
	}
	return arrayAggCallParts(awf)
}

// extractAggFunc attempts to parse an aggregate function (COUNT/SUM/MIN/MAX/AVG)
// from a SelectExpressionElementContext. Returns (funcName, argColName, argExpr, alias, distinct, ok).
// funcName is upper-case.
// argColName is non-empty when the argument is a bare column reference (enables the
// proto-path FD fast path). argExpr is non-nil when the argument is an arbitrary
// expression (e.g. SUM(qty*price)) — mutually exclusive with argColName.
// Both are empty/nil for COUNT(*).
//
// Shares the AggregateWindowedFunction → (funcName, argCol, argExpr, outName)
// extraction with aggColFromAwf via extractAwfFields; this wrapper adds the
// SELECT-list element unwrap + the alias-from-AS overlay.
func extractAggFunc(e *antlrgen.SelectExpressionElementContext) (funcName, argCol string, argExpr antlrgen.IExpressionContext, alias string, distinct, argQualified bool, argBare, argQualifier string, argSegs []string, ok bool) {
	awf := selectElementAwf(e)
	if awf == nil {
		return "", "", nil, "", false, false, "", "", nil, false
	}
	fn, arg, aExpr, outName, isDistinct, argQual, argBare, argQualifier, argSegs, fieldsOk := extractAwfFields(awf)
	if !fieldsOk {
		return "", "", nil, "", false, false, "", "", nil, false
	}
	// SELECT-list-only overlay: an explicit `AS alias` on the SELECT element
	// wins over the reconstructed default ("SUM(v)") as the output column
	// name.
	if alias := functions.SelectOutputAlias(e); alias != "" {
		outName = alias
	}
	return fn, arg, aExpr, outName, isDistinct, argQual, argBare, argQualifier, argSegs, true
}

func containsNestedAggregateInSelectElement(e *antlrgen.SelectExpressionElementContext, argExpr antlrgen.IExpressionContext) bool {
	if argExpr != nil {
		return containsNestedAggregate(argExpr)
	}
	awf := selectElementAwf(e)
	if awf == nil {
		return false
	}
	if fa := awf.FunctionArgs(); fa != nil {
		for _, arg := range fa.AllFunctionArg() {
			if containsNestedAggregate(arg) {
				return true
			}
		}
	}
	if fa := awf.FunctionArg(); fa != nil {
		return containsNestedAggregate(fa)
	}
	return false
}

// selectExprToColumnName extracts a plain column name and optional alias from a
// SelectExpressionElementContext. Returns (colName, alias, error).
func selectExprToColumnName(e *antlrgen.SelectExpressionElementContext) (string, string, error) {
	colName, err := legacyColumnNameFromExpr(e.Expression(), "SELECT expression")
	if err != nil {
		return "", "", err
	}
	alias := functions.SelectOutputAlias(e)
	return colName, alias, nil
}

// legacyExtractFromSimpleTable is extractFromSimpleTable with the list classified from the
// parse tree, which locates no AST: a block that has none, which classification of the list
// from the AST refuses, can still be built for a test of what the clauses do with it.
func legacyExtractFromSimpleTable(simpleTable *antlrgen.SimpleTableContext) (*selectQuery, error) {
	fs, err := parseFromSource(simpleTable)
	if err != nil {
		return nil, err
	}
	cls, err := legacyClassifyBlock(simpleTable, nil)
	if err != nil {
		return nil, err
	}
	sq := selectQueryFromClassification(cls, fs)
	if sq.limit, sq.offset, err = legacyParseLimitClause(simpleTable); err != nil {
		return nil, err
	}
	return sq, nil
}
