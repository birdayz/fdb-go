// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, SemanticAnalyzer.java, ExpressionVisitor.java,
// and others),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"fdb.dev/internal/relational/functions"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/relapi"
)

// classifySelectList classifies every SELECT element into projCols / aggCols,
// promotes aggregate-wrapping expressions, snapshots the alias arrays and
// demotes plain columns that sit beside aggregates.
func (st *selectClassifier) classifySelectList() error {
	for selectIdx, slot := range st.slots {
		if err := st.classifySlot(slot, selectIdx); err != nil {
			return err
		}
	}
	st.promoteWrappedAggregates()
	// Snapshot the original SELECT-list alias/expr arrays before any
	// reclassification clears them.
	st.selectAliasesSnapshot = append([]string(nil), st.projAliases...)
	st.selectExprsSnapshot = append([]antlrgen.IExpressionContext(nil), st.projExprs...)
	return st.demoteProjColsToGroupRefs()
}

// classifySlot classifies one SELECT output slot.
func (st *selectClassifier) classifySlot(slot selectOutputSlot, selectIdx int) error {
	selectOrdinal := selectIdx + 1
	if slot.column != nil {
		col := *slot.column
		col.selectOrdinal = selectOrdinal
		st.projCols = append(st.projCols, col)
		st.projAliases = append(st.projAliases, slot.alias)
		st.projExprs = append(st.projExprs, nil)
		st.projStarQualifiers = append(st.projStarQualifiers, "")
		return nil
	}
	switch e := slot.element.(type) {
	case *antlrgen.SelectStarElementContext:
		if len(st.slots) > 1 {
			st.projCols = append(st.projCols, projCol{star: true, selectOrdinal: selectOrdinal})
			st.projAliases = append(st.projAliases, "")
			st.projExprs = append(st.projExprs, nil)
			st.projStarQualifiers = append(st.projStarQualifiers, "")
		}
		// A sole SELECT * preserves the complete visible source row.
	case *antlrgen.SelectQualifierStarElementContext:
		// SELECT <qualifier>.* either alone or mixed with named
		// columns. Alone: use the legacy projQualifier / nil-projCols
		// path. Mixed: record as a star slot in projCols to be
		// expanded at execution time against the FROM sources.
		if e.Uid() == nil {
			return api.NewError(api.ErrCodeUnsupportedOperation,
				"SELECT <qualifier>.* missing qualifier")
		}
		qual := functions.NormalizeIdentifier(e.Uid().GetText())
		if len(st.slots) == 1 {
			st.projQualifier = qual
		} else {
			st.projCols = append(st.projCols, projCol{star: true, selectOrdinal: selectOrdinal}) // sentinel; actual names resolved at execution
			st.projAliases = append(st.projAliases, "")
			st.projExprs = append(st.projExprs, nil)
			st.projStarQualifiers = append(st.projStarQualifiers, qual)
		}
	case *antlrgen.SelectExpressionElementContext:
		return st.classifySelectExpression(e, selectOrdinal)
	default:
		return api.NewErrorf(api.ErrCodeUnsupportedOperation,
			"unsupported SELECT element type %T", slot.element)
	}
	return nil
}

// classifySelectExpression classifies a SELECT expression element as
// COUNT(*), an aggregate, a computed expression or a plain column.
func (st *selectClassifier) classifySelectExpression(e *antlrgen.SelectExpressionElementContext, selectOrdinal int) error {
	if checkCountStar(e) && len(st.slots) == 1 {
		st.countStar = true
		st.countStarAlias = functions.SelectOutputAlias(e)
	} else if fn, argCol, argExpr, alias, isDistinct, argQual, argBare, argQualifier, argSegs, isAgg := extractAggFunc(e); isAgg {
		if containsNestedAggregateInSelectElement(e, argExpr) {
			return api.NewError(api.ErrCodeUnsupportedOperation,
				"unsupported nested aggregate(s)")
		}
		ac := aggSelectCol{outName: alias, outputAliased: functions.SelectOutputAlias(e) != "", selectOrdinal: selectOrdinal, aggFunc: fn, aggArg: argCol, aggExpr: argExpr, aggDistinct: isDistinct, aggArgQualified: argQual, aggArgBare: argBare, aggArgQualifier: argQualifier, aggArgSegs: argSegs, visible: true}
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
		st.classifyNonAggregateSelectElement(e, selectOrdinal, colName, alias, expr)
	}
	return nil
}

// classifyNonAggregateSelectElement routes a non-aggregate SELECT expression
// either into aggCols (mixed aggregate query) or into the parallel proj* slices.
func (st *selectClassifier) classifyNonAggregateSelectElement(e *antlrgen.SelectExpressionElementContext, selectOrdinal int, colName, alias string, expr antlrgen.IExpressionContext) {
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
			st.aggCols = append(st.aggCols, aggSelectCol{outName: outName, selectOrdinal: selectOrdinal, outExpr: expr, outputAliased: alias != "", visible: true})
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
		st.projCols = append(st.projCols, pc)
		st.projAliases = append(st.projAliases, alias)
		st.projExprs = append(st.projExprs, expr) // nil when it's a plain column
		st.projStarQualifiers = append(st.projStarQualifiers, "")
	}
}

// SELECT-list expressions that wrap aggregate function calls (e.g.
// `SUM(a) + SUM(b)`, `COALESCE(SUM(v), 0)`, `CASE WHEN COUNT(*)>0
// THEN 'yes' ELSE 'no' END`) don't match extractAggFunc at the
// top level, so they land in projExprs with projCols[i] holding
// the expression text. Promote each such slot to an aggSelectCol
// with an outExpr (evaluated post-aggregation against the rowMap),
// harvest the referenced aggregates as non-visible accumulators, and
// drop the slot from projCols. Has to happen before the plain-col
// reclassification below so those slots aren't treated as
// group-by references.
func (st *selectClassifier) promoteWrappedAggregates() {
	if len(st.projCols) > 0 {
		var newProjCols []projCol
		var newProjAliases []string
		var newProjExprs []antlrgen.IExpressionContext
		var newStarQualifiers []string
		var promoted []aggSelectCol
		existing := make(map[string]struct{}, len(st.aggCols))
		for _, ac := range st.aggCols {
			existing[ac.outName] = struct{}{}
		}
		for i, col := range st.projCols {
			if i >= len(st.projExprs) || st.projExprs[i] == nil {
				newProjCols = append(newProjCols, col)
				newProjAliases = append(newProjAliases, st.projAliases[i])
				newProjExprs = append(newProjExprs, st.projExprs[i])
				if i < len(st.projStarQualifiers) {
					newStarQualifiers = append(newStarQualifiers, st.projStarQualifiers[i])
				} else {
					newStarQualifiers = append(newStarQualifiers, "")
				}
				continue
			}
			harvested := harvestAggregates(st.projExprs[i])
			if len(harvested) == 0 {
				newProjCols = append(newProjCols, col)
				newProjAliases = append(newProjAliases, st.projAliases[i])
				newProjExprs = append(newProjExprs, st.projExprs[i])
				if i < len(st.projStarQualifiers) {
					newStarQualifiers = append(newStarQualifiers, st.projStarQualifiers[i])
				} else {
					newStarQualifiers = append(newStarQualifiers, "")
				}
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
			outName := st.projAliases[i]
			if outName == "" {
				outName = col.name
			}
			promoted = append(promoted, aggSelectCol{
				outName:       outName,
				selectOrdinal: col.selectOrdinal,
				outExpr:       st.projExprs[i],
				outputAliased: st.projAliases[i] != "",
				visible:       true,
			})
		}
		if len(promoted) > 0 {
			st.projCols = newProjCols
			st.projAliases = newProjAliases
			st.projExprs = newProjExprs
			st.projStarQualifiers = newStarQualifiers
			st.aggCols = append(st.aggCols, promoted...)
		}
	}
}

func (st *selectClassifier) demoteProjColsToGroupRefs() error {
	// If we found aggregate functions mixed with plain columns, the plain cols
	// that were added to projCols before the first aggregate need to be re-
	// classified. Bare columns become group-by references; expressions with
	// no column refs (literal constants like `SELECT 1, SUM(v)`) become
	// outExpr slots so they're emitted once per group without requiring
	// a GROUP BY clause or a field-descriptor lookup. Star slots can't be
	// demoted either way. Note: the GROUP BY / HAVING parsers haven't run
	// yet at this point, so we can't redirect groupCol to match a GROUP
	// BY expression here — that lookup happens in the HAVING-harvest
	// reclassification later when sq.groupBy is populated.
	if len(st.aggCols) > 0 && len(st.projCols) > 0 {
		for _, col := range st.projCols {
			if col.star {
				return api.NewError(api.ErrCodeUnsupportedOperation,
					"cannot mix qualifier.* with aggregate functions in SELECT list")
			}
		}
		extra := make([]aggSelectCol, len(st.projCols))
		for i, c := range st.projCols {
			out := st.projAliases[i]
			if out == "" {
				out = c.name
			}
			var slotExpr antlrgen.IExpressionContext
			if i < len(st.projExprs) {
				slotExpr = st.projExprs[i]
			}
			switch {
			case slotExpr != nil && !exprReferencesColumn(slotExpr):
				extra[i] = aggSelectCol{outName: out, selectOrdinal: c.selectOrdinal, outExpr: slotExpr, outputAliased: st.projAliases[i] != "", visible: true}
			case slotExpr != nil:
				// Expression on group-by columns (no aggregates, no
				// constants-only). Java permits this when all referenced
				// columns are in GROUP BY. Route to outExpr — evaluated
				// post-aggregation against the rowMap holding group-by
				// values. Symmetric with the in-SELECT-loop case at the
				// mixed-agg classification site above.
				extra[i] = aggSelectCol{outName: out, selectOrdinal: c.selectOrdinal, outExpr: slotExpr, outputAliased: st.projAliases[i] != "", visible: true}
			default:
				extra[i] = aggSelectCol{outName: out, selectOrdinal: c.selectOrdinal, groupCol: c.name, groupColValue: c.bound, outputInheritedName: colBareOrName(c), groupColBare: colBareOrName(c), groupColQualifier: c.qualifier, groupColQualified: c.qualified, groupColSegs: c.segs, outputAliased: st.projAliases[i] != "", visible: true}
			}
		}
		st.aggCols = append(extra, st.aggCols...)
		st.projCols = nil
		st.projAliases = nil
		st.projExprs = nil
		st.projStarQualifiers = nil
	}
	return nil
}
