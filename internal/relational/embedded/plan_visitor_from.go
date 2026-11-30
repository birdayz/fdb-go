// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// SemanticAnalyzer.java, DdlVisitor.java, LogicalOperator.java, and others),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"errors"
	"strings"

	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
)

// assignDerivedSourceBindings finalizes derived identities before any scope or
// logical source is built. SQL aliases remain lexical names; nested derived
// sources cannot share runtime correlations with any enclosing frame. A local
// deterministic mint avoids exposing global planning history in carrier labels.
func (v *PlanVisitor) assignDerivedSourceBindings(fs *fromSource) {
	if fs == nil {
		return
	}
	if v.bindings == nil {
		v.bindings = &bindingAllocator{}
	}
	if fs.bindings == v.bindings {
		return
	}
	fs.bindings = v.bindings
	reserve := v.bindings.reserve
	for frame := v.enclosingScope; frame != nil; frame = frame.Parent() {
		for _, source := range frame.Sources() {
			reserve(source.Alias.Name())
			reserve(source.CorrelationName)
			for _, name := range source.AdditionalQualifiers {
				reserve(name.Name())
			}
		}
	}
	for name := range v.cteScopes {
		reserve(name)
	}
	for name := range v.cteOnScopes {
		reserve(name)
	}
	for _, name := range v.cteProducers.Names() {
		reserve(name)
	}
	reserve(fs.tableName)
	reserve(fs.tableAlias)
	reserve(fs.bindingID)
	for _, segment := range fs.sourceSegments {
		reserve(segment)
	}
	for _, j := range fs.joins {
		reserve(j.tableName)
		reserve(j.alias)
		reserve(j.bindingID)
		for _, segment := range j.segments {
			reserve(segment)
		}
	}
	if v.enclosingScope == nil {
		return
	}
	fs.bindingID = unicode15.ToUpperString(v.bindings.mint().Name())
	for i := range fs.joins {
		fs.joins[i].bindingID = unicode15.ToUpperString(v.bindings.mint().Name())
	}
}

// prepareDerivedSourceBodies builds each derived query once, before even the
// GROUP BY star classifier needs its schema. Later carrier and scope rebuilds
// share this exact body rather than independently resolving the same parse tree.
func (v *PlanVisitor) prepareDerivedSourceBodies(fs *fromSource) error {
	build := func(inner antlrgen.IQueryContext, body *logical.LogicalOperator) error {
		if inner == nil || *body != nil {
			return nil
		}
		var err error
		*body, err = v.buildCTEBodyQuery(inner)
		if err != nil {
			return err
		}
		if *body == nil {
			return api.NewError(api.ErrCodeUnsupportedQuery, "derived source has no logical body")
		}
		return nil
	}
	if err := build(fs.derivedQuery, &fs.catalogAwareInnerPlan); err != nil {
		return err
	}
	for i := range fs.joins {
		if fs.joins[i].derivedQuery == nil || fs.joins[i].catalogAwareInnerPlan != nil {
			continue
		}
		// A derived table sees the FROM's sources to its left: Java visits it
		// with them in the parent plan fragment (visitSubqueryTableItem under
		// the fragment the FROM is filling), so its body may read them, a
		// lateral derived table (`FROM w, (SELECT v FROM w.arr AS v) AS d`,
		// measured rows in conformance/ws_f_join_unnest_conformance_test.go).
		// The prefix scope's parent is the enclosing query's scope, so an outer
		// reference still resolves past it; a source the body names itself
		// shadows a prior one.
		// A prefix Go cannot describe (a 0A-class refusal of the prior sources'
		// scope, not a fault in them) must not fail a body that never reads it:
		// the body is built under the enclosing scope, and a reference it makes
		// to a prior source then fails as its own 42703. Any other refusal is a
		// fault of a prior source, which Java reports first (it visits the
		// FROM left to right).
		prefix, err := v.fromPrefixScope(fs, i)
		if err != nil {
			var apiErr *api.Error
			if !errors.As(err, &apiErr) || apiErr.Code.Class() != "0A" {
				return err
			}
			prefix = v.enclosingScope
		}
		saved := v.enclosingScope
		v.enclosingScope = prefix
		err = build(fs.joins[i].derivedQuery, &fs.joins[i].catalogAwareInnerPlan)
		v.enclosingScope = saved
		if err != nil {
			return err
		}
	}
	return nil
}

// rejectPrimaryAtOnTable is Java's generateAccess for a block's first FROM item
// that carries AT but is not a correlated array path: the CTE and table
// branches refuse the AT, WRONG_OBJECT_TYPE (LogicalOperator.java:187-203).
// Any other item keeps the refusal it has without the AT (an unknown table, an
// unknown path), because Java reads the AT only once the item has resolved to
// a correlated field. correlated reports that the item is one, or no table at
// all (a derived body), and so takes its AT elsewhere.
//
// A single name is decided as Java decides it (singleSegmentAtError): a WITH
// CTE or an operator any enclosing query block names — findCteMaybe walks
// every fragment, so `EXISTS (SELECT 1 FROM w AT p)` under an outer w is "'W'
// is a common table expression" (measured) — then a table, then an unknown
// table, UNDEFINED_TABLE (`EXISTS (SELECT p FROM arr AT p)`, measured 42F01).
func (v *PlanVisitor) rejectPrimaryAtOnTable(tableName string, segments []string, atAlias string, correlated bool, enclosing *semantic.Scope) error {
	if atAlias == "" || correlated || v.md == nil {
		return nil
	}
	probe := logical.NewScan(tableName, "", segments...)
	logical.BindCTESources(probe, v.cteProducers)
	isCTE := probe.Source.Producer() != nil
	if len(segments) == 1 {
		return singleSegmentAtError(segments[0], isCTE || scopeNamesSource(enclosing, segments[0]), v.md)
	}
	switch {
	case isCTE:
		return atOnNonArrayError(strings.Join(segments, "."), "a common table expression")
	case newUnnestTableResolver(v.md, v.templateName)(segments):
		return atOnNonArrayError(strings.Join(segments, "."), "a table")
	}
	return nil
}

// unnestLegDescriber answers, for retargetUsingJoins, the element alias and
// columns of the FROM position i (-1: the first item) when it is a correlated
// array's unnest: the unnest's own virtual source, its element typed from the
// FROM prefix (the first item: the enclosing scope) as the collection binding
// types it. It describes only what the binding will bind — a path that
// resolves to an array. Anything else (a single name carrying AT, a path
// naming nothing, a non-array) declines, so the item's own refusal (42809,
// 42F01, "Unknown reference <path>", 42F10) is reported before any USING
// column, in Java's order: visitInnerJoin visits the right item before it
// reads the USING. Without metadata nothing is classified.
func (v *PlanVisitor) unnestLegDescriber(fs *fromSource) func(int) (string, semantic.Table, bool) {
	return func(i int) (string, semantic.Table, bool) {
		if v.md == nil {
			return "", nil, false
		}
		resolvesToTable := newUnnestTableResolver(v.md, v.templateName)
		var clause joinClause
		var scope *semantic.Scope
		if i < 0 {
			clause = primaryUnnestClause(fs.tableName, fs.tableAlias, fs.tableAliasExplicit, fs.tableAtAlias, fs.sourceSegments, fs.bindingID)
			if !primaryIsCorrelatedUnnest(fs.enclosingScope, clause, resolvesToTable) {
				return "", nil, false
			}
			scope = semantic.NewScope(fs.enclosingScope)
		} else {
			clause = fs.joins[i]
			if !isLateralUnnestJoin(clause, resolvesToTable) {
				return "", nil, false
			}
			prefix, err := v.fromPrefixScope(fs, i)
			if err != nil {
				return "", nil, false
			}
			scope = prefix
		}
		element, typed := unnestElementColumn(scope, clause)
		if !typed {
			return "", nil, false
		}
		src, ok := unnestVirtualScopeSourceWithElement(clause, &element)
		if !ok {
			return "", nil, false
		}
		asAlias, atAlias := unnestAliases(clause)
		if asAlias == "" {
			asAlias = atAlias
		}
		return asAlias, src.Table, true
	}
}

// fromPrefixScope is the scope of the FROM's sources before joins[i], under
// the visitor's enclosing scope: what a derived table at that position sees
// beyond its own body. Without metadata there is no scope to build, and the
// enclosing one stands.
func (v *PlanVisitor) fromPrefixScope(fs *fromSource, i int) (*semantic.Scope, error) {
	if v.md == nil {
		return v.enclosingScope, nil
	}
	sq := selectQueryFromClassification(&selectClassification{}, fs)
	prefix := *sq
	prefix.joins = sq.joins[:i]
	resolver, err := buildSelectScopeChecked(&prefix, v.md, v.templateName, v.cteScopes)
	if err != nil {
		if mapped := mapPredicateWalkError(err); mapped != nil {
			return nil, mapped
		}
		return nil, err
	}
	return resolver.Scope(), nil
}

// visitFrom builds the FROM-source subtree from the pre-parsed
// fromSource. Derived queries retain their complete, catalog-aware bodies and
// lexical CTE environment, including the body's own WITH clause.
//
// Pre-built derived table inner plans are written back to
// fs.joins[i].catalogAwareInnerPlan so that the selectQuery bridge
// carries them into the upgrade functions.
func (v *PlanVisitor) visitFrom(simpleTable *antlrgen.SimpleTableContext, fs *fromSource) (logical.LogicalOperator, error) {
	if err := v.prepareDerivedSourceBodies(fs); err != nil {
		return nil, err
	}
	var op logical.LogicalOperator
	if fs.tableName == "" && fs.derivedQuery == nil && fs.inlineValues == nil {
		op = logical.NewSingleton()
	} else if fs.inlineValues != nil {
		var err error
		op, err = buildInlineValuesLogical(fs.inlineValues, fs.tableAlias, fs.bindingID, v.md)
		if err != nil {
			return nil, err
		}
	} else if fs.derivedQuery != nil {
		innerOp := fs.catalogAwareInnerPlan
		// The CTE wrapper is the logical tree's ONLY carrier of a derived
		// table's alias — wrap the no-joins case too. Bare innerOp loses the
		// alias: sourceAlias() then walks through to the BASE table, a
		// correlated EXISTS on the derived alias (`FROM (SELECT …) e WHERE
		// EXISTS(… = e.id)`) binds the outer row under the WRONG name, and
		// the correlation reads NULL (silently wrong on a column-name
		// collision, loud OrdinalResolutionError without one). The
		// qualified-star rebuild (needRebuild → buildLogicalPlanForSelect)
		// DOES fire for derived-no-joins and re-enters the plain builder —
		// every derived arm (this one, the plain builder, the catalog
		// rebuild's buildOuterPlanOnDerived) must carry the same wrapper.
		// Recorded for the same reason the join legs below are: a rebuild
		// (qualified or USING-hidden star expansion) re-enters
		// buildLogicalPlanForSelect, and without this the PRIMARY source alone
		// would be rebuilt by the text-only builder — its body's projections
		// then carry no resolved Values and the translator refuses the whole
		// query with "projection slot 0 has no resolved Value".
		op = derivedSourceCarrier(fs.tableName, fs.bindingID, innerOp)
	} else if clause := primaryUnnestClause(fs.tableName, fs.tableAlias, fs.tableAliasExplicit, fs.tableAtAlias, fs.sourceSegments, fs.bindingID); v.md != nil &&
		primaryIsCorrelatedUnnest(fs.enclosingScope, clause, newUnnestTableResolver(v.md, v.templateName)) {
		op = lateralUnnestCandidate(clause, newUnnestTableResolver(v.md, v.templateName))
	} else {
		if err := v.rejectPrimaryAtOnTable(fs.tableName, fs.sourceSegments, fs.tableAtAlias, false, fs.enclosingScope); err != nil {
			return nil, err
		}
		scan := logical.NewScan(fs.tableName, fs.tableAlias, fs.sourceSegments...)
		scan.Source = fs.resolvedSource
		logical.BindCTESources(scan, v.cteProducers)
		fs.resolvedSource = scan.Source
		scan.Binding = fs.bindingID
		op = scan
	}

	// JOINs chain left-to-right from the primary scan. Each join wraps
	// the current op as Left and scans the joined table as Right.
	resolvesToTable := newUnnestTableResolver(v.md, v.templateName)
	for i, j := range fs.joins {
		var right logical.LogicalOperator
		if j.inlineValues != nil {
			var err error
			right, err = buildInlineValuesLogical(j.inlineValues, j.alias, j.bindingID, v.md)
			if err != nil {
				return nil, err
			}
		} else if j.catalogAwareInnerPlan != nil {
			// Use the pre-built inner plan from the visitor.
			if j.alias != "" {
				right = derivedSourceCarrier(j.alias, j.bindingID, j.catalogAwareInnerPlan)
			} else {
				right = j.catalogAwareInnerPlan
			}
		} else if u := lateralUnnestCandidate(j, resolvesToTable); u != nil {
			// A comma source that may be a lateral array unnest
			// (`FROM t, t.arr AS x [AT ord]`). The translator classifies it
			// against the scope (segment 0 = an in-scope source with an array
			// field named by the rest → unnest, else a table) — the parser
			// preserved the uid segments + AT alias for exactly this. RFC-142.
			right = u
		} else {
			sc := logical.NewScan(j.tableName, j.alias, j.segments...)
			sc.Source = j.resolvedSource
			logical.BindCTESources(sc, v.cteProducers)
			fs.joins[i].resolvedSource = sc.Source
			sc.Binding = j.bindingID
			right = sc
		}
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
		onText := ""
		if j.onExpr != nil {
			onText = canonicalTextOf(j.onExpr)
		}
		op = logical.NewJoin(op, right, kind, onText)
	}

	return op, nil
}

// visitWhere wraps the current operator with a LogicalFilter when the
// FROM clause contains a WHERE expression. Reads the WHERE directly from
// the ANTLR parse tree rather than from selectQuery.whereExpr.
func (v *PlanVisitor) visitWhere(op logical.LogicalOperator, simpleTable *antlrgen.SimpleTableContext) logical.LogicalOperator {
	fromClause := simpleTable.FromClause()
	if fromClause == nil {
		return op
	}
	whereExpr := fromClause.WhereExpr()
	if whereExpr == nil {
		return op
	}
	return logical.NewFilter(op, canonicalTextOf(whereExpr))
}

// resolveEnclosingAliasSources is Java's findCteMaybe for a FROM name that is
// no table, view or common table expression: an enclosing FROM item named by
// it (`FROM t AS x WHERE EXISTS (SELECT … FROM x …)`) is read again, a new
// reference to the same table or CTE, uncorrelated, as Java's generateAccess
// does with the named operator. A name that matches nothing stays as it is.
func (v *PlanVisitor) resolveEnclosingAliasSources(fs *fromSource) {
	if v.md == nil || v.enclosingScope == nil {
		return
	}
	resolve := func(name string) (string, bool) {
		if name == "" || strings.Contains(name, ".") || v.md.GetRecordType(name) != nil {
			return "", false
		}
		upper := unicode15.ToUpperString(name)
		if _, cte := v.cteScopes[upper]; cte {
			return "", false
		}
		if _, cte := v.cteOnScopes[upper]; cte {
			return "", false
		}
		id := semantic.FromNormalized(name)
		for scope := v.enclosingScope; scope != nil; scope = scope.Parent() {
			for _, src := range scope.Sources() {
				if !src.NamedBy(id) {
					continue
				}
				if src.CTE != nil {
					return src.CTE.Name(), true
				}
				if src.Table != nil {
					if table := src.Table.Name().Name(); v.md.GetRecordType(table) != nil {
						return table, true
					}
				}
				return "", false
			}
		}
		return "", false
	}
	if fs.derivedQuery == nil && fs.inlineValues == nil && len(fs.sourceSegments) == 1 {
		if real, ok := resolve(fs.tableName); ok {
			if !fs.tableAliasExplicit {
				fs.tableAlias, fs.tableAliasExplicit = fs.tableName, true
			}
			fs.tableName, fs.sourceSegments = real, []string{real}
		}
	}
	for i := range fs.joins {
		j := &fs.joins[i]
		if j.derivedQuery != nil || j.inlineValues != nil || len(j.segments) != 1 {
			continue
		}
		if real, ok := resolve(j.tableName); ok {
			if !j.aliasExplicit {
				j.alias, j.aliasExplicit = j.tableName, true
			}
			j.tableName, j.segments = real, []string{real}
		}
	}
}
