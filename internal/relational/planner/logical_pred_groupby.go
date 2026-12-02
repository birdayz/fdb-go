// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// SemanticAnalyzer.java, LogicalOperator.java, CountValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"strings"
	"sync/atomic"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/query/lower"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
	recordlayer "fdb.dev/pkg/recordlayer"
)

// groupByOutputConstructionPullUp is Java's group-by OUTPUT construction guard,
// and it is the one that decides duplicate grouping keys for every shape.
//
// LogicalOperator.java:454 builds the operator's output by pulling the grouping
// expressions up against the GroupByExpression's own result value:
//
//	groupByExpressions.concat(aggregates).pullUp(groupByExpression.getResultValue(), …)
//
// That routes through the ASSERTING Expressions.pullUp (Expressions.java:112),
// whose multimap holds one entry per matched result column. The sub-expressions
// being pulled up ARE the grouping keys, so two semantically equal keys produce
// two entries for one key and the `size() == 1` assert raises AMBIGUOUS_COLUMN.
//
// THREE CONSEQUENCES, each of which was got wrong here before:
//
//  1. It fires at OPERATOR CONSTRUCTION, before the SELECT-list
//     (QueryVisitor.java:301) or HAVING (:303) pull-up is reached, and
//     INDEPENDENTLY of whether any post-aggregate reference exists. A bare
//     `SELECT COUNT(*) … GROUP BY a.amount, amount` has nothing to pull up
//     later and Java still refuses it — measured, `join_qualified_vs_bare` in
//     conformance/duplicate_groupby_java_probe_test.go.
//  2. It therefore covers the PROJECTED half, which reaches none of the
//     post-aggregate guards: a projected key is bound by
//     buildAggregateOutputSlots, whose match is name-based. Instrumented, that
//     site binds `A.R.V.Z`→key 0 and `R.V.Z`→key 1 while the post-aggregate walk
//     reports two matches for the same query. One shape, two verdicts, decided by
//     two different predicates — an incoherence with no Java counterpart, which a
//     construction-time guard removes rather than documents.
//  3. It is NOT the name-based duplicate gate (groupKeysEquivalent) and does not
//     replace it. The gate keeps its own predicate; this adds the SEMANTIC
//     question Java asks, at the point Java asks it.
//
// The relation is the pull-up's own matcher, so the construction guard and the
// post-aggregate guards cannot disagree about what "the same key" means.
func groupByOutputConstructionPullUp(agg *logical.LogicalAggregate) error {
	if agg == nil || len(agg.GroupKeys) < 2 {
		return nil
	}
	for i := range agg.GroupKeys {
		ki := agg.GroupKeys[i].Value
		if ki == nil {
			continue
		}
		for j := range agg.GroupKeys {
			if j == i || agg.GroupKeys[j].Value == nil {
				continue
			}
			if !groupKeysPullUpEqual(ki, agg.GroupKeys[j].Value) {
				continue
			}
			// Java's Assert throws on the FIRST ambiguous sub-expression, so the
			// name reported is the first key that answers to more than one
			// column — not whichever the scan happened to end on.
			return api.NewErrorf(api.ErrCodeAmbiguousColumn, "Ambiguous columns for %s",
				aggregateGroupKeyOutputName(ki))
		}
	}
	return nil
}

// groupKeysPullUpEqual is the identity the pull-up uses, applied key-to-key. A
// QUALIFIED key carries its correlation, so two reads of one column through two
// DIFFERENT quantifiers (`GROUP BY o.k, i.k`) are structurally unequal and stay
// two keys; two spellings of the SAME column (`a.amount` and bare `amount` over
// one source) are equal and are one.
func groupKeysPullUpEqual(a, b values.Value) bool {
	return values.ValuesStructurallyEqual(a, b) ||
		values.SemanticEqualsUnderAliasMap(a, b, values.EmptyAliasMap())
}

// groupingObserver, when set, is told of every grouping check and what it ended
// in. Tests set it to hold the check to an oracle; it is nil in production.
var groupingObserver atomic.Pointer[func(sq *selectQuery, md *recordlayer.RecordMetaData, resolver *expr.Resolver, err error)]

// checkGrouping judges the grouping of a block: an aggregated block's QUALIFY is
// resolved over the grouping's output first (42703), then every column of the
// list, HAVING and ORDER BY must be covered by a key (42803, or 42703 for one the
// block does not have). The judgement is over names: the sets of the keys' names
// and of the columns the clauses name, read off the block's AST.
func checkGrouping(sq *selectQuery, md *recordlayer.RecordMetaData, resolver *expr.Resolver) error {
	err := judgeGrouping(sq, md, resolver)
	if obs := groupingObserver.Load(); obs != nil {
		(*obs)(sq, md, resolver, err)
	}
	return err
}

func judgeGrouping(sq *selectQuery, md *recordlayer.RecordMetaData, resolver *expr.Resolver) error {
	if err := validateQualifyOverAggregate(sq, resolver); err != nil {
		return err
	}
	if len(sq.groupBy) > 0 && !sq.countStar {
		return validateGroupByProjection(sq, md, resolver)
	}
	if sq.isUngroupedAggregate() {
		return validateUngroupedProjection(sq, md, resolver)
	}
	return nil
}

func validateGroupByProjection(sq *selectQuery, md *recordlayer.RecordMetaData, resolver *expr.Resolver) error {
	isOuter := outerColumnNameFilter(sq, resolver)
	outerSegs := outerColumnSegsFilter(sq, resolver)
	// RFC-141 §8 safety guard: GROUP BY on an EXISTS expression (e.g. `GROUP BY
	// id, EXISTS(...)` where the EXISTS column is the grouping key) cannot be
	// folded — the aggregate path has no SubqueryPlanner, so the existential
	// never resolves to a Value and the group key silently evaluates to a
	// constant. Reject cleanly rather than ship a constant-false grouped column.
	// Structural detection (typed ANTLR node), no text matching.
	_, keys, err := sq.groupKeys(len(sq.groupBy))
	if err != nil {
		return err
	}
	for _, k := range keys {
		if k.Expr != nil && expr.ContainsExistsAtomAST(k.Expr) {
			return api.NewError(api.ErrCodeUnsupportedQuery,
				"projected EXISTS in this query shape is not yet supported")
		}
	}

	c := newGroupByProjectionCheck(sq, md)

	if err := c.validateHavingCoverage(sq, keys, isOuter); err != nil {
		return err
	}
	if err := c.validateOrderByCoverage(sq, keys, isOuter); err != nil {
		return err
	}
	if len(sq.aggCols) > 0 {
		return c.validateAggColsGrouping(sq, isOuter, outerSegs)
	}

	for _, item := range sq.projItems {
		if item.expr != nil {
			continue
		}
		if err := c.checkColumn(item.col.name); err != nil {
			return err
		}
	}
	return nil
}

// groupByProjectionCheck carries the lookup tables the GROUP BY coverage checks share.
type groupByProjectionCheck struct {
	groupBySet     map[string]bool
	tableFields    map[string]bool
	sourceNames    map[string]bool
	groupByExprSet map[string]bool
	// resolver is the block's, set where the star of the list is not expanded yet
	// (validateUngroupedProjection) and its output names are read off the scope.
	resolver *expr.Resolver
}

func newGroupByProjectionCheck(sq *selectQuery, md *recordlayer.RecordMetaData) *groupByProjectionCheck {
	groupBySet := make(map[string]bool, len(sq.groupBy))
	for _, gb := range sq.groupBy {
		groupBySet[unicode15.ToUpperString(gb.display)] = true
		if gb.qualified {
			groupBySet[unicode15.ToUpperString(gb.bare)] = true
		}
	}

	tableFields := groupByTableFields(sq, md)

	sourceNames := make(map[string]bool)
	for _, n := range []string{sq.tableName, sq.tableAlias} {
		if n != "" {
			sourceNames[unicode15.ToUpperString(n)] = true
		}
	}
	for _, j := range sq.joins {
		for _, n := range []string{j.tableName, j.alias} {
			if n != "" {
				sourceNames[unicode15.ToUpperString(n)] = true
			}
		}
	}

	groupByExprSet := make(map[string]bool)
	for _, gb := range sq.groupBy {
		if gb.expr != nil {
			groupByExprSet[exprIdentityText(gb.display)] = true
		}
	}

	return &groupByProjectionCheck{
		groupBySet:     groupBySet,
		tableFields:    tableFields,
		sourceNames:    sourceNames,
		groupByExprSet: groupByExprSet,
	}
}

// groupByTableFields collects the field set of every base-table source; nil
// when any source is unresolvable.
func groupByTableFields(sq *selectQuery, md *recordlayer.RecordMetaData) map[string]bool {
	// Collect the field set from EVERY base-table source — the primary
	// table AND each join source — so a GROUP BY / projection key from a
	// joined table (`SELECT d.dname ... FROM emp e JOIN dept d ... GROUP BY
	// d.dname`) passes the existence check instead of falsely 42703-ing
	// because it isn't a column of the first table. If ANY source is a
	// derived table / CTE (no record type), its columns are unknowable, so
	// skip the existence check entirely (tableFields = nil) — conservative,
	// matching the pre-join behaviour for an unresolvable primary source.
	var tableFields map[string]bool
	allResolved := true
	// A source named through the schema template reads no fields here: the
	// top-level SELECT looks it up by its qualified name (`S.W`), which names no
	// record type, so its columns' coverage is judged by the Value binding
	// ("Invalid reference to non-grouping expression"), and the other pipelines
	// report the same fault in the same words.
	if md != nil && !sq.qualifiedSources {
		collect := func(tableName string) {
			if tableName == "" {
				allResolved = false
				return
			}
			rt := md.GetRecordType(tableName)
			if rt == nil || rt.Descriptor == nil {
				allResolved = false
				return
			}
			if tableFields == nil {
				tableFields = make(map[string]bool)
			}
			fields := rt.Descriptor.Fields()
			for i := 0; i < fields.Len(); i++ {
				stored := string(fields.Get(i).Name())
				tableFields[unicode15.ToUpperString(stored)] = true
				// The column as SQL names it: a quoted name may hold dots.
				tableFields[unicode15.ToUpperString(recordlayer.ToUserIdentifier(stored))] = true
			}
		}
		collect(sq.tableName)
		for _, j := range sq.joins {
			collect(j.tableName)
		}
	}
	if !allResolved {
		tableFields = nil
	}
	return tableFields
}

func (c *groupByProjectionCheck) existsAsField(upper string) bool {
	// INVARIANT (load-bearing): this existence test compares only the BARE
	// name against the UNION of all source fields, so it is deliberately
	// qualifier-blind — `e.dname` (dname on the joined dept, not emp) would
	// pass here because DNAME is in the union. That coarse check is SAFE only
	// because EVERY call site is bracketed by a precise semantic resolver gate
	// that has the final say on a wrong-qualifier / genuinely-undefined key —
	// the union check never decides alone. The gate runs on DIFFERENT sides at
	// the two sites:
	//   - top-level GROUP BY: resolveColumnName(resolver, gb) (this file, ~L1002)
	//     runs BEFORE validateGroupByProjection (~L1019), so a wrong qualifier is
	//     rejected before it ever reaches this union check.
	//   - correlated scalar subquery: validateGroupByProjection runs first,
	//     then the shared bindAggregate semantic GROUP BY walk
	//     rejects a wrong qualifier before translation.
	// Both orderings are pinned by TestFDB_GroupByWrongQualifierRejected. The real
	// hazard is a NEW call site with NO resolver gate on either side; converging
	// the existence check onto resolver.ResolveIdentifier removes the coupling
	// entirely (TODO.md, RFC-088 follow-up).
	// tableFields holds TOP-LEVEL field names, so the leaf is the only segment
	// it can answer for when the leading segments name a SOURCE (`e.dname` ->
	// DNAME). When they name a STRUCT COLUMN instead (`r.v.z`), the leaf is a
	// struct MEMBER — asking a top-level field set about it is a category
	// error, and it answered "no such column R.V.Z" for a path that resolves.
	// The same category error in the other direction is what let `GROUP BY
	// n.sk` through on a table that happened to declare an unrelated flat `sk`.
	// A dotted reference is therefore admitted when EITHER end names a real
	// field: the leaf for the source-qualified spelling, the ROOT for a struct
	// descent. This union check never decides alone (see the invariant above) —
	// the precise resolver gate that brackets every call site is what rejects a
	// path whose root is a real column but whose descent does not resolve.
	if c.tableFields == nil {
		return true
	}
	if c.tableFields[upper] || c.tableFields[parseColRef(upper).bare()] {
		return true
	}
	rest := upper
	// A source alias is not a field, so peel one leading segment that names
	// a FROM source before asking about the root: `a.r.v.z` descends into
	// column R of source A, and only R is a name tableFields can answer.
	if head, tail, dotted := strings.Cut(rest, "."); dotted && c.sourceNames[head] {
		rest = tail
		// The rest may be ONE column whose name holds dots: `t."foo.a"`
		// renders T.FOO.A, and FOO.A is the field (a quoted dotted
		// identifier), not a descent from FOO.
		if c.tableFields[rest] {
			return true
		}
	}
	root, _, dotted := strings.Cut(rest, ".")
	return dotted && c.tableFields[root]
}

func (c *groupByProjectionCheck) checkColumn(col string) error {
	upper := unicode15.ToUpperString(col)
	bare := parseColRef(upper).bare()
	if !c.existsAsField(upper) {
		return api.NewErrorf(api.ErrCodeUndefinedColumn,
			"Attempting to query non existing column %s", col)
	}
	if !c.groupBySet[bare] && !c.groupBySet[upper] {
		return api.NewErrorf(api.ErrCodeGroupingError,
			"column %q must appear in the GROUP BY clause or be used in an aggregate function", col)
	}
	return nil
}

// groupByCoveredColumns returns the columns a GROUP BY covers (keys and the
// columns inside GROUP BY expression keys).
func groupByCoveredColumns(sq *selectQuery, keys []lower.Key) (map[string]bool, error) {
	groupByColumns := make(map[string]bool)
	for i, gb := range sq.groupBy {
		if gb.expr != nil {
			if i >= len(keys) || keys[i].Expr == nil {
				return nil, unpaired(gb.expr)
			}
			for _, c := range harvestLocalBareColumnRefsOutsideSubqueriesAST(keys[i].Expr, nil) {
				groupByColumns[unicode15.ToUpperString(c)] = true
			}
			continue
		}
		groupByColumns[parseColRef(unicode15.ToUpperString(gb.display)).bare()] = true
		if gb.qualified {
			groupByColumns[unicode15.ToUpperString(gb.bare)] = true
		}
	}
	return groupByColumns, nil
}

// HAVING obeys the SAME grouping rule as the SELECT list: a base column
// referenced OUTSIDE an aggregate must be covered by GROUP BY, else it is a
// 42803 grouping error. The OutsideSubqueries walk skips aggregate-call
// operands (SUM(v)'s v) AND does not descend into nested subqueries — a
// column syntactically inside a HAVING subquery (`… HAVING EXISTS(SELECT 1
// FROM u WHERE u.v = k)`) binds to THAT query block, so it must not be
// group-checked against the outer sources (else a subquery-local column
// whose bare name collides with an ungrouped outer column would wrongly
// 42803). "Covered" = the column is a GROUP BY key OR appears inside a
// GROUP BY EXPRESSION key, so `GROUP BY k+1 HAVING k+1 > 5` stays valid.
// Only genuine base columns of a KNOWN source are flagged (the tableFields
// guard) — an aggregate OUTPUT ALIAS or a derived/CTE source (tableFields
// == nil) is left to downstream resolution. Without this, `HAVING id > 2`
// with id neither grouped nor aggregated silently read the group key at
// id's colliding ordinal (wrong rows), or leaked an internal "ordinal
// resolution ... malformed plan" when id's base ordinal exceeded the
// aggregated row width. Mirrors the SELECT-list/aggCols validation above.
func (c *groupByProjectionCheck) validateHavingCoverage(sq *selectQuery, keys []lower.Key, isOuter func(ast.QualifiedName) bool) error {
	if sq.havingExpr != nil {
		groupByColumns, err := groupByCoveredColumns(sq, keys)
		if err != nil {
			return err
		}
		having, _, err := sq.havingNodes()
		if err != nil {
			return err
		}
		for _, ref := range harvestLocalBareColumnRefsOutsideSubqueriesAST(having, isOuter) {
			bare := unicode15.ToUpperString(ref)
			if groupByColumns[bare] {
				continue
			}
			if c.tableFields != nil && c.tableFields[bare] {
				return api.NewErrorf(api.ErrCodeGroupingError,
					"column %q must appear in the GROUP BY clause or be used in an aggregate function", ref)
			}
		}
	}
	return nil
}

// ORDER BY over a grouped row obeys the same coverage rule as HAVING.
// Validate it before exact native-slot binding so an ungrouped source
// reference remains the user-facing 42803 error, not an internal 0AF00
// contract failure. Aggregate operands are skipped by this walk, while a
// unique bare output alias wins before source-column interpretation.
func (c *groupByProjectionCheck) validateOrderByCoverage(sq *selectQuery, keys []lower.Key, isOuter func(ast.QualifiedName) bool) error {
	if len(sq.orderBy) > 0 {
		groupByColumns, err := groupByCoveredColumns(sq, keys)
		if err != nil {
			return err
		}
		for _, ob := range sq.orderBy {
			if ob.pos > 0 || ob.rawExpr == nil {
				continue
			}
			item, err := sq.orderByExpr(ob)
			if err != nil {
				return err
			}
			if bare, n := orderByOutputAliasBindingAST(item, sq, c.resolver); bare && n == 1 {
				continue
			}
			for _, ref := range harvestLocalBareColumnRefsOutsideSubqueriesAST(item, isOuter) {
				bare := unicode15.ToUpperString(ref)
				if groupByColumns[bare] {
					continue
				}
				if c.tableFields != nil && c.tableFields[bare] {
					diagnosticRef := ref
					// The structural harvester deliberately returns bare
					// segments so delimited identifiers containing dots are
					// never re-split. For a direct plain ORDER BY reference we
					// already carry its parse-derived qualifier separately;
					// restore that source spelling for the user-facing 42803
					// diagnostic without using it as binding identity.
					if ob.qualified && unicode15.EqualFold(ob.bare, ref) {
						diagnosticRef = ob.qualifier + "." + ob.bare
					}
					return api.NewErrorf(api.ErrCodeGroupingError,
						"column %q must appear in the GROUP BY clause or be used in an aggregate function", diagnosticRef)
				}
			}
		}
	}
	return nil
}

func (c *groupByProjectionCheck) validateAggColsGrouping(sq *selectQuery, isOuter func(ast.QualifiedName) bool, outerSegs func(segs []string) bool) error {
	for _, ac := range sq.aggCols {
		if ac.aggFunc != "" || !ac.visible {
			continue
		}
		if ac.outExpr != nil {
			// Expression entry (e.g. `x.col1 + x.col2`). Walk the
			// expression tree for column references outside of
			// aggregate calls and verify each is in GROUP BY.
			// Expressions that are purely constant or only reference
			// aggregate results are fine.
			item, err := sq.outputExpr(ac.outExpr)
			if err != nil {
				return err
			}
			for _, ref := range harvestLocalColumnRefsAST(item, isOuter) {
				if err := c.checkColumn(ref); err != nil {
					return err
				}
			}
			continue
		}
		col := ac.groupCol
		if col == "" {
			col = ac.outName
		}
		if c.groupByExprSet[exprIdentityText(col)] {
			continue
		}
		// An enclosing query's column from a star (`SELECT a.*, outer.*
		// … GROUP BY …`) is fixed per group and Java answers it. It is
		// the column written by name (`outer.c`), which a grouped list
		// evaluates over the aggregated row as an expression.
		// (correlatedStarColumnsToExpressions rewrote it before the
		// aggregate was built; one left here is a path that did not.)
		if outerSegs != nil && ac.groupColValue != nil && len(ac.groupColSegs) > 1 && outerSegs(ac.groupColSegs) {
			return api.NewError(api.ErrCodeUnsupportedOperation, "a correlated star in a grouped select list is not supported")
		}
		if err := c.checkColumn(col); err != nil {
			return err
		}
	}
	return nil
}
