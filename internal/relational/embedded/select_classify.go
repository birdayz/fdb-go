// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, SemanticAnalyzer.java, ExpressionVisitor.java,
// and others),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"fmt"

	"fdb.dev/internal/relational/functions"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
)

// classifySelectElements walks the SELECT, GROUP BY, HAVING, ORDER BY,
// and LIMIT clauses of a SimpleTableContext and returns a
// selectClassification. This is the pure parse-tree classification
// logic extracted from extractFromSimpleTable — it does NOT parse the
// FROM clause. Both extractFromSimpleTable (proto path) and
// PlanVisitor.VisitSimpleTable (Cascades path) delegate here.
func classifySelectElements(simpleTable *antlrgen.SimpleTableContext, expandStar starExpander) (*selectClassification, error) {
	if expandStar == nil && simpleTable.FromClause() == nil {
		expandStar = func(qualifier string) ([]projCol, bool) {
			return []projCol{}, qualifier == ""
		}
	}
	// Parse SELECT list: either *, a list of column name expressions, COUNT(*), or
	// a GROUP BY aggregate list (mix of group-by columns + aggregate functions).
	selElems := simpleTable.SelectElements()
	var projCols []projCol                      // nil = SELECT * or SELECT <qualifier>.*
	var projAliases []string                    // parallel to projCols
	var projExprs []antlrgen.IExpressionContext // parallel to projCols; nil entry = plain column
	var projStarQualifiers []string             // parallel to projCols; non-empty = <qualifier>.* slot
	var countStar bool
	var countStarAlias string
	var aggCols []aggSelectCol
	var projQualifier string // non-empty when SELECT list is *only* <qualifier>.*
	// Snapshots of projAliases / projExprs taken right after the SELECT
	// element loop, before any reclassification clears them. Downstream
	// GROUP BY / ORDER BY parsers consult these to resolve alias
	// references (e.g. `GROUP BY bucket` where bucket is `v/10 AS bucket`).
	var selectAliasesSnapshot []string
	var selectExprsSnapshot []antlrgen.IExpressionContext
	slots := selectOutputSlots(simpleTable, expandStar)
	selectCols, selectAliases := make([]string, len(slots)), make([]string, len(slots))
	for i, slot := range slots {
		if slot.column == nil {
			switch slot.element.(type) {
			case *antlrgen.SelectStarElementContext, *antlrgen.SelectQualifierStarElementContext:
				selectCols, selectAliases = nil, nil
			}
		}
		if selectCols == nil {
			break
		}
		selectCols[i], selectAliases[i] = slot.name, slot.alias
	}
	if selElems != nil {
		for selectIdx, slot := range slots {
			selectOrdinal := selectIdx + 1
			if slot.column != nil {
				col := *slot.column
				col.selectOrdinal = selectOrdinal
				projCols = append(projCols, col)
				projAliases = append(projAliases, slot.alias)
				projExprs = append(projExprs, nil)
				projStarQualifiers = append(projStarQualifiers, "")
				continue
			}
			switch e := slot.element.(type) {
			case *antlrgen.SelectStarElementContext:
				if len(slots) > 1 {
					projCols = append(projCols, projCol{star: true, selectOrdinal: selectOrdinal})
					projAliases = append(projAliases, "")
					projExprs = append(projExprs, nil)
					projStarQualifiers = append(projStarQualifiers, "")
				}
				// A sole SELECT * preserves the complete visible source row.
			case *antlrgen.SelectQualifierStarElementContext:
				// SELECT <qualifier>.* either alone or mixed with named
				// columns. Alone: use the legacy projQualifier / nil-projCols
				// path. Mixed: record as a star slot in projCols to be
				// expanded at execution time against the FROM sources.
				if e.Uid() == nil {
					return nil, api.NewError(api.ErrCodeUnsupportedOperation,
						"SELECT <qualifier>.* missing qualifier")
				}
				qual := functions.NormalizeIdentifier(e.Uid().GetText())
				if len(slots) == 1 {
					projQualifier = qual
				} else {
					projCols = append(projCols, projCol{star: true, selectOrdinal: selectOrdinal}) // sentinel; actual names resolved at execution
					projAliases = append(projAliases, "")
					projExprs = append(projExprs, nil)
					projStarQualifiers = append(projStarQualifiers, qual)
				}
			case *antlrgen.SelectExpressionElementContext:
				if checkCountStar(e) && len(slots) == 1 {
					countStar = true
					countStarAlias = selectOutputAlias(e)
				} else if fn, argCol, argExpr, alias, isDistinct, argQual, argBare, argQualifier, argSegs, isAgg := extractAggFunc(e); isAgg {
					if containsNestedAggregateInSelectElement(e, argExpr) {
						return nil, api.NewError(api.ErrCodeUnsupportedOperation,
							"unsupported nested aggregate(s)")
					}
					ac := aggSelectCol{outName: alias, outputAliased: selectOutputAlias(e) != "", selectOrdinal: selectOrdinal, aggFunc: fn, aggArg: argCol, aggExpr: argExpr, aggDistinct: isDistinct, aggArgQualified: argQual, aggArgBare: argBare, aggArgQualifier: argQualifier, aggArgSegs: argSegs, visible: true}
					if fn == "ARRAY_AGG" {
						ac.aggIgnoreNulls, ac.aggLimit, ac.aggOrderBy = selectElementArrayAggOptions(e)
					}
					aggCols = append(aggCols, ac)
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
						alias = selectOutputAlias(e)
						if alias != "" {
							colName = alias
						} else {
							colName = canonicalTextOf(e.Expression())
						}
						expr = e.Expression()
					}
					if len(aggCols) > 0 {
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
							existingNames := make(map[string]struct{}, len(aggCols))
							for _, ac := range aggCols {
								existingNames[ac.outName] = struct{}{}
							}
							for _, h := range harvestAggregates(expr) {
								if _, seen := existingNames[h.outName]; seen {
									continue
								}
								// h.visible stays false — inner aggregate not in user's SELECT list.
								aggCols = append(aggCols, h)
								existingNames[h.outName] = struct{}{}
							}
							aggCols = append(aggCols, aggSelectCol{outName: outName, selectOrdinal: selectOrdinal, outExpr: expr, outputAliased: alias != "", visible: true})
						case expr != nil && !exprReferencesColumn(expr):
							aggCols = append(aggCols, aggSelectCol{outName: outName, selectOrdinal: selectOrdinal, outExpr: expr, outputAliased: alias != "", visible: true})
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
							aggCols = append(aggCols, aggSelectCol{outName: outName, selectOrdinal: selectOrdinal, outExpr: expr, outputAliased: alias != "", visible: true})
						default:
							gcBare, gcQual, gcQualified, gcSegs := splitColumnRef(e.Expression())
							if gcBare == "" {
								gcBare = colName
							}
							aggCols = append(aggCols, aggSelectCol{outName: outName, selectOrdinal: selectOrdinal, groupCol: colName, outputInheritedName: gcBare, groupColBare: gcBare, groupColQualifier: gcQual, groupColQualified: gcQualified, groupColSegs: gcSegs, outputAliased: alias != "", visible: true})
						}
					} else {
						pc := projCol{name: colName, selectOrdinal: selectOrdinal}
						if expr == nil {
							// Plain column reference: parse-tree segments.
							pc.bare, pc.qualifier, pc.qualified, pc.segs = splitColumnRef(e.Expression())
						}
						projCols = append(projCols, pc)
						projAliases = append(projAliases, alias)
						projExprs = append(projExprs, expr) // nil when it's a plain column
						projStarQualifiers = append(projStarQualifiers, "")
					}
				}
			default:
				return nil, api.NewErrorf(api.ErrCodeUnsupportedOperation,
					"unsupported SELECT element type %T", slot.element)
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
		if len(projCols) > 0 {
			var newProjCols []projCol
			var newProjAliases []string
			var newProjExprs []antlrgen.IExpressionContext
			var newStarQualifiers []string
			var promoted []aggSelectCol
			existing := make(map[string]struct{}, len(aggCols))
			for _, ac := range aggCols {
				existing[ac.outName] = struct{}{}
			}
			for i, col := range projCols {
				if i >= len(projExprs) || projExprs[i] == nil {
					newProjCols = append(newProjCols, col)
					newProjAliases = append(newProjAliases, projAliases[i])
					newProjExprs = append(newProjExprs, projExprs[i])
					if i < len(projStarQualifiers) {
						newStarQualifiers = append(newStarQualifiers, projStarQualifiers[i])
					} else {
						newStarQualifiers = append(newStarQualifiers, "")
					}
					continue
				}
				harvested := harvestAggregates(projExprs[i])
				if len(harvested) == 0 {
					newProjCols = append(newProjCols, col)
					newProjAliases = append(newProjAliases, projAliases[i])
					newProjExprs = append(newProjExprs, projExprs[i])
					if i < len(projStarQualifiers) {
						newStarQualifiers = append(newStarQualifiers, projStarQualifiers[i])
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
				outName := projAliases[i]
				if outName == "" {
					outName = col.name
				}
				promoted = append(promoted, aggSelectCol{
					outName:       outName,
					selectOrdinal: col.selectOrdinal,
					outExpr:       projExprs[i],
					outputAliased: projAliases[i] != "",
					visible:       true,
				})
			}
			if len(promoted) > 0 {
				projCols = newProjCols
				projAliases = newProjAliases
				projExprs = newProjExprs
				projStarQualifiers = newStarQualifiers
				aggCols = append(aggCols, promoted...)
			}
		}
		// Snapshot the original SELECT-list alias/expr arrays before any
		// reclassification clears them.
		selectAliasesSnapshot = append([]string(nil), projAliases...)
		selectExprsSnapshot = append([]antlrgen.IExpressionContext(nil), projExprs...)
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
		if len(aggCols) > 0 && len(projCols) > 0 {
			for _, col := range projCols {
				if col.star {
					return nil, api.NewError(api.ErrCodeUnsupportedOperation,
						"cannot mix qualifier.* with aggregate functions in SELECT list")
				}
			}
			extra := make([]aggSelectCol, len(projCols))
			for i, c := range projCols {
				out := projAliases[i]
				if out == "" {
					out = c.name
				}
				var slotExpr antlrgen.IExpressionContext
				if i < len(projExprs) {
					slotExpr = projExprs[i]
				}
				switch {
				case slotExpr != nil && !exprReferencesColumn(slotExpr):
					extra[i] = aggSelectCol{outName: out, selectOrdinal: c.selectOrdinal, outExpr: slotExpr, outputAliased: projAliases[i] != "", visible: true}
				case slotExpr != nil:
					// Expression on group-by columns (no aggregates, no
					// constants-only). Java permits this when all referenced
					// columns are in GROUP BY. Route to outExpr — evaluated
					// post-aggregation against the rowMap holding group-by
					// values. Symmetric with the in-SELECT-loop case at the
					// mixed-agg classification site above.
					extra[i] = aggSelectCol{outName: out, selectOrdinal: c.selectOrdinal, outExpr: slotExpr, outputAliased: projAliases[i] != "", visible: true}
				default:
					extra[i] = aggSelectCol{outName: out, selectOrdinal: c.selectOrdinal, groupCol: c.name, groupColValue: c.bound, outputInheritedName: colBareOrName(c), groupColBare: colBareOrName(c), groupColQualifier: c.qualifier, groupColQualified: c.qualified, groupColSegs: c.segs, outputAliased: projAliases[i] != "", visible: true}
				}
			}
			aggCols = append(extra, aggCols...)
			projCols = nil
			projAliases = nil
			projExprs = nil
			projStarQualifiers = nil
		}
	}

	cls := &selectClassification{
		selectSlots:        slots,
		selectCols:         selectCols,
		selectAliases:      selectAliases,
		projCols:           projCols,
		projAliases:        projAliases,
		projExprs:          projExprs,
		projStarQualifiers: projStarQualifiers,
		projQualifier:      projQualifier,
		countStar:          countStar,
		countStarAlias:     countStarAlias,
		aggCols:            aggCols,
		distinct:           simpleTable.DISTINCT() != nil,
	}

	// Parse QUALIFY clause (window-function filter; carries the vector
	// K-NN ROW_NUMBER() OVER (...) <= K predicate).
	if qc, ok := simpleTable.QualifyClause().(*antlrgen.QualifyClauseContext); ok && qc != nil {
		cls.qualifyExpr = qc.Expression()
	}

	// Parse ORDER BY clause.
	orderByClauseCtx := simpleTable.OrderByClause()
	if orderByClauseCtx != nil {
		// Capture all named keys. Duplicate-name validation follows semantic
		// resolution so an ambiguous alias wins over a repeated spelling,
		// matching Java's lookupAlias -> validateOrderByColumns sequence.
		for _, obExpr := range orderByClauseCtx.AllOrderByExpression() {
			ascending := true
			var nullsFirst *bool
			if oc := obExpr.OrderClause(); oc != nil {
				if oc.DESC() != nil {
					ascending = false
				}
				// NULLS FIRST / NULLS LAST overrides the direction-implied
				// default. Grammar: orderClause: (ASC|DESC)? (NULLS (FIRST|LAST))?
				if oc.NULLS() != nil {
					f := oc.FIRST() != nil
					nullsFirst = &f
				}
			}
			// Handle positional references `ORDER BY N` (SQL-92): N is a
			// 1-indexed position into the SELECT list. Resolve to the
			// matching output column's name so the downstream colIdx
			// lookup in the sort path works uniformly.
			posName, pos, isPos, posErr := resolveSelectListPosition("ORDER BY", obExpr.Expression(), selectCols, selectAliases, nil, false)
			if posErr != nil {
				return nil, posErr
			}
			if isPos {
				// Repeated positions are duplicates independently of their
				// labels. Distinct positions are compared after binding, when
				// source identity is available (not by their output labels).
				for _, previous := range cls.orderBy {
					if previous.pos == pos {
						return nil, api.NewErrorf(api.ErrCodeColumnAlreadyExists,
							"duplicate column %q in ORDER BY", posName)
					}
				}
				cls.orderBy = append(cls.orderBy, orderByClause{colName: posName, pos: pos, ascending: ascending, nullsFirst: nullsFirst, rawExpr: obExpr.Expression()})
				continue
			}
			// Prefer plain column / aggregate lookup (works in all sort paths,
			// including the proto single-table path). Fall back to storing the
			// expression for CTE / JOIN sort keys like `ORDER BY a + b`.
			colName, nameErr := columnNameFromExpr(obExpr.Expression(), "ORDER BY expression")
			if nameErr == nil {
				kb, kq, kqf, ksegs := splitColumnRef(obExpr.Expression())
				cls.orderBy = append(cls.orderBy, orderByClause{colName: colName, ascending: ascending, nullsFirst: nullsFirst, rawExpr: obExpr.Expression(), bareRef: exprIsBareColumnRef(obExpr.Expression()), bare: kb, qualifier: kq, qualified: kqf, segs: ksegs})
			} else {
				cls.orderBy = append(cls.orderBy, orderByClause{ascending: ascending, nullsFirst: nullsFirst, expr: obExpr.Expression(), rawExpr: obExpr.Expression()})
			}
		}
	}

	// Go extension: LIMIT / OFFSET accepted (most-requested feature).
	// Java's fdb-relational 4.11.1.0 rejects them. Go applies them via a
	// uniform RecordQueryLimitPlan operator at the LIMIT's pipeline position
	// (RFC-128) — not post-execution.

	// Parse GROUP BY clause. Bare column references go through the
	// columnNameFromExpr fast path (used by the proto-scan field-descriptor
	// and the map-row name lookup); positional references `GROUP BY N`
	// resolve to the Nth SELECT-list output name; anything else is
	// captured as an IExpressionContext evaluated per row at aggregation
	// time.
	groupByCtx := simpleTable.GroupByClause()
	if groupByCtx != nil {
		// Java alignment: `GROUP BY col AS alias` is a syntactic
		// extension that assigns a name to the group key. Java errors
		// 42702 (ambiguous-column) when the same alias appears twice
		// (groupby-tests.yamsql: `group by col1 as x, col2 as x`).
		// Track aliases across all items and reject duplicates; the
		// alias itself is otherwise unused at evaluation time — the
		// group key comes from the expression.
		seenAliases := make(map[string]bool)
		for _, item := range groupByCtx.AllGroupByItem() {
			aliasName := ""
			if item.Uid() != nil {
				aliasName = functions.NormalizeIdentifier(item.Uid().GetText())
				// SQL identifiers are case-insensitive, so `GROUP BY
				// col1 AS x, col2 AS X` must error 42702 even though
				// the two aliases differ only in case. groupByAliases
				// below uses uppercase keys for lookup; the dedup
				// check uses the same normalisation.
				aliasKey := unicode15.ToUpperString(aliasName)
				if seenAliases[aliasKey] {
					return nil, api.NewErrorf(api.ErrCodeAmbiguousColumn,
						"duplicate alias %q in GROUP BY", aliasName)
				}
				seenAliases[aliasKey] = true
			}
			posName, position, isPos, posErr := resolveSelectListPosition("GROUP BY", item.Expression(), selectCols, selectAliases, nil, false)
			if posErr != nil {
				return nil, posErr
			}
			if isPos {
				key := groupKeyRef{display: posName, bare: posName}
				// Bind the selected source expression, not its output alias or the
				// syntax item that happened to occupy this index before expansion.
				slot := slots[position-1]
				if col := slot.column; col != nil {
					key = groupKeyRef{display: col.name, bare: col.bare, qualifier: col.qualifier, qualified: col.qualified, segs: col.segs, bound: col.bound}
				} else if selected, ok := slot.element.(*antlrgen.SelectExpressionElementContext); ok {
					selectedExpr := selected.Expression()
					if len(harvestAggregates(selectedExpr)) == 0 {
						if bare, qualifier, qualified, segs := splitColumnRef(selectedExpr); bare != "" {
							name, err := columnNameFromExpr(selectedExpr, "GROUP BY expression")
							if err != nil {
								return nil, err
							}
							key = groupKeyRef{display: name, bare: bare, qualifier: qualifier, qualified: qualified, segs: segs}
						} else {
							key = groupKeyRef{display: canonicalTextOf(selectedExpr), expr: selectedExpr}
						}
					}
				}
				cls.groupBy = append(cls.groupBy, key)
				if aliasName != "" {
					if cls.groupByAliases == nil {
						cls.groupByAliases = make(map[string]int)
					}
					cls.groupByAliases[unicode15.ToUpperString(aliasName)] = len(cls.groupBy) - 1
				}
				continue
			}
			colName, nameErr := columnNameFromExpr(item.Expression(), "GROUP BY expression")
			if nameErr == nil {
				// Postgres / MySQL: GROUP BY may reference a SELECT-list
				// alias (e.g. `SELECT v/10 AS bucket FROM t GROUP BY
				// bucket`). When the bare-column path resolves to a name
				// that matches a SELECT-list alias whose projExpr is a
				// non-trivial expression, redirect to the underlying
				// expression so per-row evaluation derives the group key.
				// Uses the snapshot taken right after the SELECT loop —
				// reclassification may have cleared projAliases.
				redirected := false
				for i, alias := range selectAliasesSnapshot {
					if alias != colName {
						continue
					}
					if i >= len(selectExprsSnapshot) || selectExprsSnapshot[i] == nil {
						break
					}
					cls.groupBy = append(cls.groupBy, groupKeyRef{
						display: canonicalTextOf(selectExprsSnapshot[i]),
						expr:    selectExprsSnapshot[i],
					})
					redirected = true
					break
				}
				if !redirected {
					bare, qualifier, qualified, segs := splitColumnRef(item.Expression())
					cls.groupBy = append(cls.groupBy, groupKeyRef{
						display:   colName,
						bare:      bare,
						qualifier: qualifier,
						qualified: qualified,
						segs:      segs,
					})
				}
			} else {
				// Synthesize a display name from the expression text; the
				// value used for grouping comes from evaluating the expr.
				cls.groupBy = append(cls.groupBy, groupKeyRef{
					display: canonicalTextOf(item.Expression()),
					expr:    item.Expression(),
				})
			}
			if aliasName != "" {
				if cls.groupByAliases == nil {
					cls.groupByAliases = make(map[string]int)
				}
				cls.groupByAliases[unicode15.ToUpperString(aliasName)] = len(cls.groupBy) - 1
			}
		}

	}

	// SQL §7.10 General Rule 1 / Java alignment: when GROUP BY is present,
	// every SELECT-list column reference must be in GROUP BY or wrapped in
	// an aggregate.
	//
	// THE STAR IS EXPANDED FIRST, AND ONLY THEN VALIDATED — that order is the
	// whole rule. Java expands against the FROM-side operators
	// (ExpressionVisitor.java:145-147 → SemanticAnalyzer.expandStar:321-368)
	// and validates each EXPANDED item against the grouping keys afterwards
	// (LogicalOperator.java:436-439, isComposableFrom). Go ran the two in the
	// opposite order: a blanket refusal here meant the star was NEVER expanded,
	// so `select * from (select col1 from T1) as X group by col1` — whose
	// expansion is exactly the grouping key, and which Java answers — was
	// refused as if it were `select * from T1 group by col1`, which genuinely
	// does expand to ungrouped columns. One shape's correct answer was standing
	// in for the other's.
	//
	// After expansion the star is an ordinary explicit column list, so the
	// per-column 42803 is minted where every other projection's is:
	// validateGroupByProjection. Nothing downstream needs to know a star was
	// ever here.
	if len(cls.groupBy) > 0 && len(projCols) == 0 && !countStar && len(cls.aggCols) == 0 {
		// projCols == nil + projQualifier == "" → SELECT *
		// projCols == nil + projQualifier != "" → SELECT qualifier.*
		var expanded []projCol
		var ok bool
		if expandStar != nil {
			expanded, ok = expandStar(projQualifier)
		}
		if !ok {
			// An ASSERTED refusal, never a silent fall-through: with the
			// sources' columns unknown there is no expansion to validate, and
			// continuing would drop the GROUP BY and emit every source row.
			// This is the pre-expansion behaviour, kept for the parse-only
			// callers that hold no metadata.
			return nil, api.NewError(api.ErrCodeGroupingError,
				"SELECT * cannot be used with GROUP BY (every column must be in GROUP BY or aggregated)")
		}
		// The expansion IS the SELECT list, so its positions are the SELECT-list
		// positions. selectOrdinal is one-based and load-bearing downstream: the
		// aggregate output contract asserts OutputSlots[i].SelectOrdinal == i+1
		// (validateExactAggregateProjectContract), so leaving it at the zero
		// value fails every expanded star with an internal 0AF00 rather than
		// answering it. The expander cannot set this itself — it does not know
		// whether it is filling the whole list or one slot of a mixed one.
		for i := range expanded {
			expanded[i].selectOrdinal = i + 1
		}
		projCols = expanded
		projAliases = make([]string, len(expanded))
		projExprs = make([]antlrgen.IExpressionContext, len(expanded))
		projStarQualifiers = make([]string, len(expanded))
		projQualifier = ""
		cls.projCols = projCols
		cls.projAliases = projAliases
		cls.projExprs = projExprs
		cls.projStarQualifiers = projStarQualifiers
		cls.projQualifier = ""
	}

	// GROUP BY without any aggregate function in the SELECT list (e.g.
	// `SELECT a, b, a+b FROM t GROUP BY a, b`). Java permits this — the
	// query is functionally a DISTINCT on (a, b) with optional projected
	// expressions on the group-by columns. Pre-fix the aggregate path
	// only fired when len(aggCols) > 0, so GROUP BY was silently ignored
	// here and every source row was emitted (no dedup). Now we
	// reclassify projCols into aggCols entries (groupCol for bare
	// columns, outExpr for expressions) so the aggregate pipeline
	// activates and emits one row per distinct group.
	if len(cls.groupBy) > 0 && len(cls.aggCols) == 0 && len(projCols) > 0 {
		// A star beside other items (`SELECT a.*, b.* … GROUP BY …`) is
		// expanded in place against the scope, as the whole-list star above
		// is, and each expanded column is then validated like any other
		// (Java's expandStar before the grouping check): an outer source's
		// columns are fixed per group, a column of a grouped source that is
		// not a key is 42803.
		hasStar := false
		for _, col := range projCols {
			hasStar = hasStar || col.star
		}
		if hasStar {
			var cols []projCol
			var aliases []string
			var exprs []antlrgen.IExpressionContext
			var quals []string
			for i, col := range projCols {
				if !col.star {
					cols = append(cols, col)
					aliases = append(aliases, sliceAt(projAliases, i))
					var e antlrgen.IExpressionContext
					if i < len(projExprs) {
						e = projExprs[i]
					}
					exprs = append(exprs, e)
					quals = append(quals, sliceAt(projStarQualifiers, i))
					continue
				}
				var expanded []projCol
				ok := false
				if expandStar != nil {
					expanded, ok = expandStar(sliceAt(projStarQualifiers, i))
				}
				if !ok {
					return nil, api.NewErrorf(api.ErrCodeGroupingError,
						"DBG expand %q nil=%v SELECT qualifier.* expands to columns not in GROUP BY", sliceAt(projStarQualifiers, i), expandStar == nil)
				}
				for _, e := range expanded {
					cols = append(cols, e)
					aliases = append(aliases, "")
					exprs = append(exprs, nil)
					quals = append(quals, "")
				}
			}
			for i := range cols {
				cols[i].selectOrdinal = i + 1
			}
			projCols, projAliases, projExprs, projStarQualifiers = cols, aliases, exprs, quals
			cls.projCols, cls.projAliases, cls.projExprs, cls.projStarQualifiers = cols, aliases, exprs, quals
		}
		// Java 42803 validation per column: defer to runtime so that
		// undefined columns surface as 42703 first (Java's order). The
		// proto path's group-eval already handles unrecognized column
		// names; we don't reject at parse time without schema access.
		extra := make([]aggSelectCol, len(projCols))
		for i, c := range projCols {
			out := projAliases[i]
			if out == "" {
				out = c.name
			}
			var slotExpr antlrgen.IExpressionContext
			if i < len(projExprs) {
				slotExpr = projExprs[i]
			}
			switch {
			case slotExpr != nil:
				// Constant or column-referencing expression — both route
				// to outExpr and are evaluated post-aggregation against
				// the rowMap (which carries group-by column values).
				extra[i] = aggSelectCol{outName: out, selectOrdinal: c.selectOrdinal, outExpr: slotExpr, outputAliased: projAliases[i] != "", visible: true}
			default:
				extra[i] = aggSelectCol{outName: out, selectOrdinal: c.selectOrdinal, groupCol: c.name, groupColValue: c.bound, outputInheritedName: colBareOrName(c), groupColBare: colBareOrName(c), groupColQualifier: c.qualifier, groupColQualified: c.qualified, groupColSegs: c.segs, outputAliased: projAliases[i] != "", visible: true}
			}
		}
		cls.aggCols = extra
		projCols = nil
		projAliases = nil
		projExprs = nil
		projStarQualifiers = nil
		cls.projCols = nil
		cls.projAliases = nil
		cls.projExprs = nil
		cls.projStarQualifiers = nil
	}

	if len(cls.groupByAliases) > 0 {
		// Java alignment (groupby-tests.yamsql): `SELECT x FROM t GROUP
		// BY col1 AS x` — the alias becomes a usable SELECT-list
		// reference. Rewrite each grouping reference that names a GROUP BY
		// alias to the underlying group-by column, preserving
		// the alias itself as the output column name. Computed keys retain
		// their expression tree, just as Java's ephemeral grouping expressions
		// resolve to the underlying Value rather than a synthetic column.
		// aliasResolves maps a GROUP BY alias to its underlying key —
		// the DISPLAY string for the name/datum channel AND the key's
		// structural segments, so rewrites keep both channels in sync
		// (a display like "X.COL1" is a rendered join, never a bare).
		aliasResolves := func(name string) (key groupKeyRef, outName string, ok bool) {
			idx, aliased := cls.groupByAliases[unicode15.ToUpperString(name)]
			if !aliased {
				return groupKeyRef{}, "", false
			}
			return cls.groupBy[idx], name, true
		}
		// Grouped outputs have already been classified and retain their original
		// SELECT names. Rebase execution coordinates without inserting a SELECT
		// alias or replacing the inherited name.
		// Also rewrite aggregate arguments — `MAX(z)` where z is a
		// GROUP BY alias needs the arg resolved to the underlying col
		// before per-row evaluation.
		for i := range cls.aggCols {
			ac := &cls.aggCols[i]
			if ac.outExpr != nil {
				continue
			}
			// Ephemeral GROUP aliases resolve authored bare references, never
			// attributes already owned by a star or qualified source path.
			if ac.groupColValue == nil && ac.groupColBare != "" && !ac.groupColQualified {
				if key, outName, ok := aliasResolves(ac.groupColBare); ok {
					ac.groupCol = key.display
					if key.expr != nil {
						ac.groupCol = ""
						ac.outExpr = key.expr
					}
					ac.groupColValue = key.bound
					ac.groupColBare = key.bare
					ac.groupColQualifier = key.qualifier
					ac.groupColQualified = key.qualified
					ac.groupColSegs = append([]string(nil), key.segs...)
					if ac.outName == "" {
						ac.outName = outName
					}
				}
			}
			if ac.aggFunc != "" && ac.aggArgBare != "" && !ac.aggArgQualified && ac.aggExpr == nil {
				// Rewrite arg only; aggregate's outName (e.g. `MAX(z)`)
				// is already set at parse time and shouldn't be
				// collapsed to the alias string.
				if key, _, ok := aliasResolves(ac.aggArg); ok {
					ac.aggArg = key.display
					if key.expr != nil {
						ac.aggArg = ""
						ac.aggExpr = key.expr
					}
					ac.aggArgBare = key.bare
					ac.aggArgQualifier = key.qualifier
					ac.aggArgQualified = key.qualified
					ac.aggArgSegs = append([]string(nil), key.segs...)
				}
			}
		}
		// Rewrite ORDER BY entries that reference a GROUP BY alias
		// (`ORDER BY z` where `GROUP BY x.col1 AS z`) to the underlying
		// column. Without this the Cascades sort key references a field
		// name that doesn't exist in the aggregate output schema.
		for i := range cls.orderBy {
			ob := &cls.orderBy[i]
			if ob.expr != nil || ob.pos != 0 || ob.bare == "" || ob.qualified {
				continue
			}
			if key, _, ok := aliasResolves(ob.bare); ok {
				ob.colName = key.display
				ob.expr = key.expr
				// The structural segments must follow the rewrite — a
				// stale pre-rewrite bare would re-validate the ALIAS
				// against the FROM scope and 42703; a display copied
				// into bare would re-split a qualified key. Both
				// channels come from the group KEY.
				ob.bare = key.bare
				ob.qualifier = key.qualifier
				ob.qualified = key.qualified
				ob.segs = append([]string(nil), key.segs...)
			}
		}
	}

	// SQL §7.10 GR1: when a SELECT list contains aggregates, every
	// non-aggregate column reference must appear in GROUP BY. With no
	// GROUP BY at all, the query is implicitly one group and bare
	// column references violate the rule. Java errors 42803. Matches
	// Java's groupby-tests.yamsql 42803 pattern extended to the
	// no-GROUP-BY-at-all variant.
	//
	// The SELECT loop silently reclassifies a bare-column element as
	// `aggSelectCol{groupCol: ...}` when aggregates are in the list —
	// checking projCols alone misses those. Walk cls.aggCols for entries
	// that are neither aggregates nor outExprs (bare group column
	// references) and for outExprs that reference columns: both are GR1
	// violations when there's no GROUP BY.
	hasAggregates := cls.countStar
	for _, ac := range cls.aggCols {
		if ac.aggFunc != "" {
			hasAggregates = true
			break
		}
	}
	if hasAggregates && len(cls.groupBy) == 0 {
		for _, ac := range cls.aggCols {
			if ac.aggFunc != "" {
				continue // aggregate — fine
			}
			if ac.outExpr != nil {
				// Expression entries are fine if they either have no
				// column references (constants) or wrap aggregates (the
				// column refs are inside a SUM/MAX/... call). An outExpr
				// that references columns but contains no aggregates is a
				// bare-column expression (e.g. `v + 1`) and violates GR1.
				if !exprReferencesColumn(ac.outExpr) {
					continue
				}
				if len(harvestAggregates(ac.outExpr)) > 0 {
					continue
				}
			}
			// Bare column reference or column-referencing expression
			// without any aggregate — GR1 violation.
			offender := ac.groupCol
			if offender == "" {
				offender = ac.outName
			}
			return nil, api.NewErrorf(api.ErrCodeGroupingError,
				"column %q must appear in the GROUP BY clause or be used in an aggregate function", offender)
		}
	}

	// Parse HAVING clause (only meaningful with GROUP BY).
	havingCtx := simpleTable.HavingClause()
	if havingCtx != nil {
		cls.havingExpr = havingCtx.GetHavingExpr()
	}
	// QUALIFY joins WHERE in a plain block but HAVING in an aggregated one,
	// filtering the aggregate's output rows (Java QueryVisitor.visitSimpleTable
	// conjoins it with whichever filter the select carries).
	if cls.qualifyExpr != nil && (cls.countStar || len(cls.aggCols) > 0 || len(cls.groupBy) > 0) {
		if cls.havingExpr == nil {
			cls.havingExpr = cls.qualifyExpr
			cls.havingIsQualify = true
		} else {
			cls.qualifyAfterAggregate = cls.qualifyExpr
		}
		cls.qualifyExpr = nil
	}

	// Redirect aggCols groupCol entries that came from a SELECT-list
	// expression (`v/10 AS bucket`) to point at the matching GROUP BY
	// expression text, so the proto path's groupExprByName check fires
	// and skips the FD lookup. Walks selectExprsSnapshot to find the
	// original projExpr for each groupCol entry; matches against
	// cls.groupBy[] by GetText. Idempotent — runs once after both
	// SELECT-list reclassification (if any) and GROUP BY parsing.
	if len(cls.aggCols) > 0 && len(cls.groupBy) > 0 && len(selectExprsSnapshot) > 0 {
		for ai, ac := range cls.aggCols {
			if ac.groupCol == "" {
				continue
			}
			// Look up the original projExpr by alias / position in the snapshot.
			var origExpr antlrgen.IExpressionContext
			for si, alias := range selectAliasesSnapshot {
				if alias != ac.groupCol {
					continue
				}
				if si < len(selectExprsSnapshot) {
					origExpr = selectExprsSnapshot[si]
				}
				break
			}
			if origExpr == nil {
				continue
			}
			projText := canonicalTextOf(origExpr)
			for _, gn := range cls.groupBy {
				if gn.expr != nil && projText == gn.display {
					cls.aggCols[ai].groupCol = gn.display
					cls.aggCols[ai].groupColBare = gn.display
					break
				}
			}
		}
	}

	// Post-GROUP-BY: when a SELECT-list outExpr (an expression that
	// references columns but contains no aggregates) was routed to
	// outExpr by the SELECT-loop classification but its text matches a
	// GROUP BY entry exactly, switch back to a groupCol reference so
	// the groupExprByName mechanism evaluates it once per group from
	// gs.groupVals. Without this, expression-shaped GROUP BY keys
	// (e.g. SELECT CASE WHEN amt<200 THEN 'low' ELSE 'high' END FROM t
	// GROUP BY CASE WHEN amt<200 THEN 'low' ELSE 'high' END) would try
	// to evaluate the expression against a per-row map at outExpr emit
	// time — and the underlying column ('amt') is not in the rowMap
	// because GROUP BY summarized the rows. Symmetric with the alias
	// redirect just above.
	if len(cls.aggCols) > 0 && len(cls.groupBy) > 0 {
		for ai, ac := range cls.aggCols {
			if ac.outExpr == nil || ac.aggFunc != "" {
				continue
			}
			outExprText := canonicalTextOf(ac.outExpr)
			for _, gn := range cls.groupBy {
				if gn.expr != nil && outExprText == gn.display {
					cls.aggCols[ai].outExpr = nil
					cls.aggCols[ai].groupCol = gn.display
					cls.aggCols[ai].groupColBare = gn.display
					break
				}
			}
		}
	}

	// countStar fast path assumes a single synthetic row. With GROUP BY
	// present we need a per-group COUNT(*), so demote to aggCols. The
	// alias (if any) propagates so `SELECT COUNT(*) AS n FROM t GROUP BY g`
	// emits the column as `n`. The visible aggCol is the complete public-output
	// contract: buildSelectShell records its native aggregate ordinal and builds
	// the one reshaping projection. Synthesizing a parallel projCols entry here
	// would add a second, ordinary projection without aggregate ordinals and
	// sever that exact slot contract (notably inside a UNION-derived table).
	if cls.countStar && len(cls.groupBy) > 0 {
		cls.countStar = false
		outName := "COUNT(*)"
		if cls.countStarAlias != "" {
			outName = cls.countStarAlias
		}
		cls.aggCols = append(cls.aggCols, aggSelectCol{outName: outName, outputAliased: cls.countStarAlias != "", selectOrdinal: 1, aggFunc: "COUNT", visible: true})
	}

	// Go extension: Java's fdb-relational 4.11.1.0 does not support ORDER BY on
	// aggregate expressions (e.g. ORDER BY SUM(v)); its planner never reaches this path.
	//
	// Harvest aggregates referenced in HAVING and ORDER BY that aren't
	// already in aggCols. Otherwise queries like
	//   SELECT grp FROM t GROUP BY grp HAVING SUM(v) > 0
	//   SELECT grp FROM t GROUP BY grp ORDER BY SUM(v) DESC
	// have aggCols == nil -> the executor never runs the aggregate pipeline
	// -> GROUP BY is silently ignored. The HAVING / ORDER BY resolver already
	// looks up aggregates by their reconstructed output name ("COUNT(*)",
	// "SUM(v)"), so matching aggCols entries make the evaluation round-trip.
	// If projCols still holds plain columns at this point, reclassify them
	// as group-by references in aggCols (mirror of the SELECT-list-aggregate
	// path's existing reclassification).
	var harvestExprs []antlrgen.IExpressionContext
	if cls.havingExpr != nil {
		harvestExprs = append(harvestExprs, cls.havingExpr)
	}
	for _, ob := range cls.orderBy {
		if ob.rawExpr != nil {
			harvestExprs = append(harvestExprs, ob.rawExpr)
		}
	}
	if len(harvestExprs) > 0 {
		existing := make(map[string]struct{}, len(cls.aggCols))
		for _, ac := range cls.aggCols {
			existing[ac.outName] = struct{}{}
		}
		var newAggs []aggSelectCol
		for _, hexpr := range harvestExprs {
			if hasNestedAggregateInTree(hexpr) {
				return nil, api.NewError(api.ErrCodeUnsupportedOperation,
					"unsupported nested aggregate(s)")
			}
			for _, ac := range harvestAggregates(hexpr) {
				if _, ok := existing[ac.outName]; ok {
					continue
				}
				existing[ac.outName] = struct{}{}
				// ac.visible stays false — not in user's SELECT list.
				newAggs = append(newAggs, ac)
			}
		}
		// ORDER BY items that wrap aggregates in an expression (e.g.
		// `ORDER BY SUM(v) * 2`) get their own non-visible outExpr
		// aggCols entry. The proto sort path can then look up the entry
		// via colIdx and find a per-group value evaluated from the
		// wrapping expression. Inner aggregates were harvested above so
		// the rowMap at outExpr eval time has them available. Clear
		// colName so the Value-based sort resolver picks up rawExpr.
		obAggIdx := 0
		for obIdx, ob := range cls.orderBy {
			if ob.expr == nil || len(harvestAggregates(ob.expr)) == 0 {
				continue
			}
			outName := ""
			if obAggIdx > 0 {
				outName = fmt.Sprintf("__ob_agg_%d__", obAggIdx)
			}
			newAggs = append(newAggs, aggSelectCol{
				outExpr: ob.expr,
				outName: outName,
			})
			cls.orderBy[obIdx].colName = outName
			// Synthetic aggregate output name — not a source column
			// reference; clear the segments so validation never resolves
			// it against the FROM scope.
			cls.orderBy[obIdx].bare = ""
			cls.orderBy[obIdx].qualifier = ""
			cls.orderBy[obIdx].qualified = false
			cls.orderBy[obIdx].expr = nil
			obAggIdx++
		}
		if len(newAggs) > 0 {
			if len(cls.aggCols) == 0 && len(projCols) > 0 {
				// No SELECT-list aggregates yet; demote the plain projCols
				// to group-by references so the aggregate pipeline knows
				// how to surface them in each output row. When the projExpr
				// matches a GROUP BY expression by text (e.g. `SELECT v/10
				// AS bucket ... GROUP BY v/10`), point groupCol at the
				// matching groupBy[] string so the proto path's
				// groupExprByName check fires and skips the FD lookup.
				prepended := make([]aggSelectCol, 0, len(projCols)+len(cls.aggCols))
				for i, c := range projCols {
					out := projAliases[i]
					if out == "" {
						out = c.name
					}
					gc := c.name
					gcBare := colBareOrName(c)
					inheritedName := gcBare
					gcQual, gcQualified := c.qualifier, c.qualified
					gcSegs := c.segs
					if i < len(projExprs) && projExprs[i] != nil {
						inheritedName = ""
						projText := canonicalTextOf(projExprs[i])
						matched := false
						for _, gn := range cls.groupBy {
							if gn.expr != nil && projText == gn.display {
								gc = gn.display
								gcBare = gn.display
								gcQual, gcQualified, gcSegs = "", false, nil
								matched = true
								break
							}
						}
						if !matched {
							// A constant or another expression is evaluated over the
							// aggregated row, as at the SELECT-list and GROUP BY sites.
							prepended = append(prepended, aggSelectCol{outName: out, selectOrdinal: c.selectOrdinal, outExpr: projExprs[i], outputAliased: projAliases[i] != "", visible: true})
							continue
						}
					}
					prepended = append(prepended, aggSelectCol{outName: out, selectOrdinal: c.selectOrdinal, groupCol: gc, groupColValue: c.bound, outputInheritedName: inheritedName, groupColBare: gcBare, groupColQualifier: gcQual, groupColQualified: gcQualified, groupColSegs: gcSegs, outputAliased: projAliases[i] != "", visible: true})
				}
				cls.aggCols = append(prepended, cls.aggCols...)
				cls.projCols = nil
				cls.projAliases = nil
				cls.projExprs = nil
				cls.projStarQualifiers = nil
			}
			cls.aggCols = append(cls.aggCols, newAggs...)
		}
	}

	return cls, nil
}
