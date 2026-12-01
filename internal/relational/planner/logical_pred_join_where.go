// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// SemanticAnalyzer.java, LogicalOperator.java, CountValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"strings"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/query/semantic/rlcatalog"
	"fdb.dev/internal/unicode15"
	recordlayer "fdb.dev/pkg/recordlayer"
)

// nullSupplyingFromLegs derives, PER FROM POSITION, whether an outer join pads
// that leg with NULLs. Index 0 is the primary source; index i+1 is joins[i].
//
// NULLABILITY IS DERIVED FROM THE JOIN ALGEBRA, not copied from the catalog. An
// outer join pads its null-supplying side, so that side's columns are nullable
// in the join's output whatever the base table declares —
// `FROM a LEFT JOIN b ON …` serves NULL for `b.y` on every unmatched `a` row.
// This is Java's pullUpResultColumnsWithNullability, and the physical side does
// the same (exactJoinResultType widens the padded leg's column types); the
// derivations must agree, because this one is what adjudicates the SQL
// references against the row that side produces.
//
// LEFT pads the RIGHT leg. RIGHT pads everything to its LEFT — a later RIGHT
// JOIN makes the whole accumulated left side null-supplying, which is why the
// answer is only final after the LAST join clause has been read, and why this
// returns the finished vector rather than a per-leg verdict.
func nullSupplyingFromLegs(joins []joinClause) []bool {
	padded := make([]bool, len(joins)+1)
	for i, j := range joins {
		switch j.joinType {
		case joinTypeLeft:
			padded[i+1] = true
		case joinTypeRight:
			for k := 0; k <= i; k++ {
				padded[k] = true
			}
		case joinTypeFull:
			for k := 0; k <= i+1; k++ {
				padded[k] = true
			}
		case joinTypeInner:
			// A comma join or an explicit INNER JOIN pads nothing.
		}
	}
	return padded
}

// unnamedFromLegs is how many leading FROM positions (0 = the primary source)
// the clauses after the FROM read through an unnamed operator
// (semantic.ScopeSource.Unnamed): Java replaces an outer join's two sides, and
// with them every source before it, by one operator with preserved expression
// names and no name (QueryVisitor.wrapOperandsForOuterJoin), so every position
// up to the last outer join's right side is unnamed, and a source joined after
// it is not. Measured in conformance/ws_f_table_qualifier_conformance_test.go.
func unnamedFromLegs(joins []joinClause) int {
	n := 0
	for i, j := range joins {
		if j.joinType != joinTypeInner {
			n = i + 2
		}
	}
	return n
}

// withUnnamedFromLegs is scope with its sources marked by unnamedFromLegs, for
// a builder that adds exactly one source per FROM position (0 = the primary)
// without marking them. It is an asserted bridge: a scope of any other shape
// reports false, and the caller declines rather than resolving through named
// sources Java reads as unnamed.
func withUnnamedFromLegs(scope *semantic.Scope, joins []joinClause) (*semantic.Scope, bool) {
	n := unnamedFromLegs(joins)
	if n == 0 {
		return scope, true
	}
	sources := scope.Sources()
	if len(sources) != len(joins)+1 {
		return nil, false
	}
	marked := semantic.NewScope(scope.Parent())
	for position, src := range sources {
		src.Unnamed = position < n
		if err := marked.AddSource(src); err != nil {
			return nil, false
		}
	}
	return marked, true
}

// unnamedBeforeOn is unnamedFromLegs for the ON of joins[at]. An inner join's
// ON resolves against the operators the fragment holds, so it sees the positions
// an earlier outer join replaced. An outer join's ON sees its left side
// collapsed into one unnamed operator when two or more sources precede it
// (QueryVisitor.collapseLeftSideOperators), and its right side named.
func unnamedBeforeOn(joins []joinClause, at int) int {
	if joins[at].joinType != joinTypeInner && at >= 1 {
		return at + 1
	}
	return unnamedFromLegs(joins[:at])
}

// nullSupplyingTable is a catalog table seen through an outer join's padding:
// every column it contributes is nullable in the join's output. Name, Indexes
// and the underlying identity delegate unchanged, so index selection and
// diagnostics see the same table — only the nullability the join actually
// changes is different.
type nullSupplyingTable struct {
	semantic.Table
}

func (t nullSupplyingTable) Columns() []semantic.Column {
	source := t.Table.Columns()
	widened := make([]semantic.Column, len(source))
	for i, c := range source {
		c.Nullable = true
		widened[i] = c
	}
	return widened
}

func (t nullSupplyingTable) LookupColumn(id semantic.Identifier) (semantic.Column, bool) {
	c, found := t.Table.LookupColumn(id)
	if !found {
		return c, false
	}
	c.Nullable = true
	return c, true
}

// buildWherePredicateForJoinsWithCTEScopes is like
// buildWherePredicateForJoins but resolves CTE table references
// using pre-derived column schemas when metadata lookup fails.
func buildWherePredicateForJoinsWithCTEScopes(
	md *recordlayer.RecordMetaData,
	templateName string,
	sq *selectQuery,
	whereExpr antlrgen.IWhereExprContext,
	cteScopes map[string]semantic.ScopeSource,
) (predicates.QueryPredicate, bool, error) {
	if md == nil || sq == nil || sq.tableName == "" || whereExpr == nil || whereExpr.Expression() == nil {
		return nil, false, nil
	}
	if selectHasInlineValuesSource(sq) {
		resolver, err := buildSelectScopeChecked(sq, md, templateName, cteScopes)
		if ie := internalWalkError(err); ie != nil {
			return nil, false, ie
		}
		if resolver == nil {
			return nil, false, nil
		}
		pred, err := walkPredicate(resolver, whereExpr.Expression())
		if err != nil {
			return nil, false, internalWalkError(err)
		}
		return pred, true, nil
	}
	cat := rlcatalog.Wrap(md)
	analyzer := semantic.NewAnalyzer(cat, false)
	scope := semantic.NewScope(sq.enclosingScope)

	addSource := func(tableName, alias, bindingID string, namePath []string) bool {
		aliasID := semantic.FromNormalized(alias)
		if alias == "" {
			aliasID = semantic.FromNormalized(tableName)
		}
		// The binding correlation: the parser-minted duplicate-leg id when
		// present, else the alias.
		binding := bindingOrAlias(bindingID, aliasID)
		// Try metadata first, then CTE scopes.
		tbl, err := analyzer.ResolveTable(semantic.FromSegments(strings.Split(tableName, "."), true))
		if err == nil {
			return scope.AddSource(semantic.ScopeSource{
				Table:           tbl,
				Alias:           aliasID,
				NamePath:        namePathIdentifiers(namePath),
				CorrelationName: binding,
			}) == nil
		}
		if src, found := cteScopes[unicode15.ToUpperString(tableName)]; found && src.Table != nil {
			// found-with-nil-Table is a TOMBSTONE (declared CTE, schema
			// underivable) — decline instead of AddSource(nil) nil-deref.
			return scope.AddSource(cteSourceAs(src, aliasID, binding)) == nil
		}
		return false
	}
	// A lateral array unnest leg is not a real table / CTE — register its virtual
	// element/ordinal source via the SAME shared helpers buildWherePredicateForJoins
	// (the non-CTE twin) uses, so a CTE-bearing query with an unnest WHERE on the
	// element/ordinal resolves here instead of declining and degrading to text. RFC-142.
	addUnnestSource := unnestScopeSourceAdder(scope)
	resolvesToTable := newUnnestTableResolver(md, templateName)
	if !addSource(sq.tableName, sq.tableAlias, sq.bindingID, sq.tableNamePath) {
		return nil, false, nil
	}
	for _, j := range sq.joins {
		if isLateralUnnestJoin(j, resolvesToTable) {
			if !addUnnestSource(j) {
				return nil, false, nil
			}
			continue
		}
		if !addSource(j.tableName, j.alias, j.bindingID, j.namePath) {
			return nil, false, nil
		}
	}
	// A WHERE after an outer join resolves against the join's unnamed operator.
	marked, ok := withUnnamedFromLegs(scope, sq.joins)
	if !ok {
		return nil, false, nil
	}
	resolver := expr.New(analyzer, marked)
	pred, err := walkPredicate(resolver, whereExpr.Expression())
	if err != nil {
		return nil, false, internalWalkError(err)
	}
	return pred, true, nil
}

// buildWherePredicateForJoins handles the JOIN case: builds a scope
// with one source per (primary table, joined tables) entry, then
// runs the walker. Bare columns ambiguous across sources fail at
// scope resolution → walker returns an error → fall back to text.
// Qualified columns (`Order.price`) resolve via ScopeSource alias.
//
// Each source needs a Table from the catalog. A miss on any one
// declines the whole predicate (the walker would have failed on
// the missing-table column ref anyway).
func buildWherePredicateForJoins(
	md *recordlayer.RecordMetaData,
	templateName string,
	sq *selectQuery,
	whereExpr antlrgen.IWhereExprContext,
) (predicates.QueryPredicate, bool, error) {
	if md == nil || sq == nil || sq.tableName == "" || whereExpr == nil || whereExpr.Expression() == nil {
		return nil, false, nil
	}
	cat := rlcatalog.Wrap(md)
	analyzer := semantic.NewAnalyzer(cat, false)
	scope := semantic.NewScope(sq.enclosingScope)

	addSource := func(tableName, alias, bindingID string, namePath []string) bool {
		tbl, err := analyzer.ResolveTable(semantic.FromSegments(strings.Split(tableName, "."), true))
		if err != nil {
			return false
		}
		aliasID := semantic.FromNormalized(alias)
		if alias == "" {
			aliasID = semantic.FromNormalized(tableName)
		}
		binding := bindingOrAlias(bindingID, aliasID)
		return scope.AddSource(semantic.ScopeSource{
			Table:           tbl,
			Alias:           aliasID,
			NamePath:        namePathIdentifiers(namePath),
			CorrelationName: binding,
		}) == nil
	}
	addUnnestSource := unnestScopeSourceAdder(scope)
	resolvesToTable := newUnnestTableResolver(md, templateName)
	if !addSource(sq.tableName, sq.tableAlias, sq.bindingID, sq.tableNamePath) {
		return nil, false, nil
	}
	for _, j := range sq.joins {
		if isLateralUnnestJoin(j, resolvesToTable) {
			if !addUnnestSource(j) {
				return nil, false, nil
			}
			continue
		}
		if !addSource(j.tableName, j.alias, j.bindingID, j.namePath) {
			return nil, false, nil
		}
	}
	// A WHERE after an outer join resolves against the join's unnamed operator.
	marked, ok := withUnnamedFromLegs(scope, sq.joins)
	if !ok {
		return nil, false, nil
	}
	resolver := expr.New(analyzer, marked)
	pred, err := walkPredicate(resolver, whereExpr.Expression())
	if err != nil {
		return nil, false, internalWalkError(err)
	}
	return pred, true, nil
}

// paddedAt reads the null-supplying verdict for one FROM position. Out of
// range is FALSE: a position the join-algebra vector does not describe is not
// padded by any join it knows about.
func paddedAt(padded []bool, position int) bool {
	return position >= 0 && position < len(padded) && padded[position]
}

// nullSupplyingSource returns src with its columns nullable when an outer join
// pads that leg. Copy-on-wrap: the catalog's own Column values are never
// mutated, and a source with no table is returned unchanged.
func nullSupplyingSource(src semantic.ScopeSource, nullSupplying bool) semantic.ScopeSource {
	if !nullSupplying || src.Table == nil {
		return src
	}
	// Java widens the flowed object, not its nested field types. SQL lookup
	// still exposes nullable columns, independently of that physical row shape.
	if src.FlowedObject != nil {
		flowed := *src.FlowedObject
		flowed.Nullable = true
		src.FlowedObject = &flowed
	} else if !src.Shadowing || src.FlowedColumns != nil {
		if src.FlowedColumns == nil {
			src.FlowedColumns = append([]semantic.Column(nil), src.Table.Columns()...)
		}
		src.FlowedNullable = true
	}
	src.Table = nullSupplyingTable{Table: src.Table}
	return src
}
