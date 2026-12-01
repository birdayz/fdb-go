// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// SemanticAnalyzer.java, LogicalOperator.java, CountValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"errors"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/functions"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/query/lower"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
	recordlayer "fdb.dev/pkg/recordlayer"
	"github.com/antlr4-go/antlr/v4"
)

// bindHaving walks the block's HAVING, and the QUALIFY that follows its aggregate,
// over the nodes of its AST, and installs the condition on the aggregate.
func bindHaving(op logical.LogicalOperator, sq *selectQuery, md *recordlayer.RecordMetaData, templateName string, cteScopes map[string]semantic.ScopeSource, subqPlanner *existsSubqueryPlanner) error {
	agg := findAggregate(op)
	if agg == nil || sq.havingExpr == nil {
		return nil
	}
	resolver := buildProjectionResolverWithCTEScopes(sq, md, templateName, cteScopes)
	if resolver == nil {
		return nil
	}
	var clause *subqueryClause
	if subqPlanner != nil {
		// HAVING publishes to the aggregate, not the projection/WHERE owner's
		// pending lists. Share its binding environment, never its registrations.
		havingOwner := *subqPlanner
		havingOwner.subqueries = nil
		havingOwner.scalarSubqueries = nil
		havingOwner.correlatedScalarSubqueries = nil
		// A HAVING subquery's outer query is the one its HAVING resolves
		// against: the aggregate block's unnamed view.
		havingOwner.outerScope = resolver.Scope()
		clause = havingOwner.newClause()
		setSubqueryPlanner(resolver, clause)
	}
	walker, having, qualify, err := sq.havingClauses()
	if err != nil {
		return err
	}
	// An EXISTS in HAVING is no expression over the grouping keys and
	// aggregates: once HAVING resolves, Java's generateGroupBy finds it not
	// composable from them and raises 42803 (LogicalOperator.java:437-440),
	// correlated or not. QUALIFY is conjoined after that check.
	pred, exists, err := lower.Having(walker, resolver, having, qualify, !sq.havingIsQualify)
	if exists != nil {
		return sq.existsInHavingError(exists)
	}
	if ie := internalWalkError(err); ie != nil {
		return ie
	}
	if err != nil {
		// SEMANTIC errors surface with Java's codes: a bare HAVING re-read
		// of an ambiguous grouped column is 42702 (Java AMBIGUOUS_COLUMN),
		// exactly like the ORDER-BY twin — not a planner decline. An
		// unbindable ordinal is loud per born-baked (slice 2). Every OTHER
		// walk failure keeps the HasHaving decline sentinel: the translator
		// rejects a set-but-unresolved HAVING, so nothing is dropped.
		var ambig *semantic.AmbiguousColumnError
		if errors.As(err, &ambig) {
			return api.NewErrorf(api.ErrCodeAmbiguousColumn,
				"Ambiguous reference %s", ambig.Reference())
		}
		var unres *expr.UnresolvableOrdinalError
		if errors.As(err, &unres) {
			return unres
		}
		// A reference that names nothing is the user's statement, not a
		// planning limit: 42703, as Java's resolveIdentifier answers
		// (`HAVING nosuch = 1`, measured).
		var noColumn *semantic.ColumnNotFoundError
		var noSource *semantic.SourceNotFoundError
		if errors.As(err, &noColumn) || errors.As(err, &noSource) {
			return mapPredicateWalkError(err)
		}
		// So is a refusal the walk returns as an api.Error of SQLSTATE class
		// 42 (a syntax or access-rule violation): the walker's own operand
		// type check (`HAVING f = 'a'`, 42804 in both engines, measured) and
		// a subquery visitor's (an EXISTS body's ambiguous outer reference,
		// 42702, as in Java, which resolves the subquery before it refuses a
		// HAVING EXISTS; measured).
		//
		// INCOMPATIBLE_TYPE (22000) is surfaced too: the walker's is Java's
		// SemanticException verbatim, e.g. a flattened argument no promotion can
		// retype (`HAVING [(a)] = [(a)]`, measured), and a decline would hide it
		// behind 0AF00.
		var nested *api.Error
		if errors.As(err, &nested) && (nested.Code.Class() == "42" || nested.Code == api.ErrCodeCannotConvertType) {
			return nested
		}
		return nil
	}
	// Keep HAVING as a structural draft. Its aggregate/group-key references
	// cannot become FieldValues until translateAggregate owns the physical
	// GroupBy quantifier. Validate that every source reference is pullable now,
	// while aggregate identity is still available, then let the translator bind
	// the same tree against that real quantifier.
	if err := validatePostAggregatePredicateDraft(pred, agg); err != nil {
		return err
	}
	if clause != nil {
		if len(clause.correlatedScalarSubqueries) > 0 {
			return api.NewError(api.ErrCodeUnsupportedQuery, "correlated scalar subquery in a HAVING predicate is not supported")
		}
		if err := clause.admitPredicate(pred); err != nil {
			return err
		}
	}
	agg.HavingPredicate = pred
	if clause != nil {
		agg.HavingExistsSubqueries = clause.subqueries
		agg.HavingScalarSubqueries = clause.scalarSubqueries
	}
	return nil
}

// existsInHavingError is the 42803 of a HAVING that holds an EXISTS, which names
// the condition as the statement wrote it, its tokens joined without a space.
func (sq *selectQuery) existsInHavingError(exists ast.Expr) error {
	toks := sq.bound.state.doc.tokensOf()
	if toks == nil {
		return errNoAST("the tokens of a statement")
	}
	return api.NewErrorf(api.ErrCodeGroupingError,
		"Invalid reference to non-grouping expression %s", toks.TokenText(exists.Pos(), ast.StyleRaw, nil))
}

func rewriteAggregateRefsInPredicate(pred predicates.QueryPredicate, agg *logical.LogicalAggregate) predicates.QueryPredicate {
	switch p := pred.(type) {
	case *predicates.ComparisonPredicate:
		lhs := rewriteAggregateValuesInTree(p.Operand, agg)
		// Copy the whole Comparison and replace ONLY the rewritten RHS operand,
		// preserving every other Comparison field. A fresh {Type, Operand}
		// would drop the parameter / text / distance-rank metadata and change
		// comparison semantics. RFC-142.
		cmp := p.Comparison
		cmp.Operand = rewriteAggregateValuesInTree(p.Comparison.Operand, agg)
		return predicates.NewComparisonPredicate(lhs, cmp)
	case *predicates.AndPredicate:
		rewritten := make([]predicates.QueryPredicate, len(p.SubPredicates))
		for i, sub := range p.SubPredicates {
			rewritten[i] = rewriteAggregateRefsInPredicate(sub, agg)
		}
		return predicates.WithAtomicity(predicates.NewAnd(rewritten...), predicates.IsAtomic(pred))
	case *predicates.OrPredicate:
		rewritten := make([]predicates.QueryPredicate, len(p.SubPredicates))
		for i, sub := range p.SubPredicates {
			rewritten[i] = rewriteAggregateRefsInPredicate(sub, agg)
		}
		return predicates.WithAtomicity(predicates.NewOr(rewritten...), predicates.IsAtomic(pred))
	case *predicates.NotPredicate:
		return predicates.WithAtomicity(predicates.NewNot(rewriteAggregateRefsInPredicate(p.Child, agg)), predicates.IsAtomic(pred))
	}
	return pred
}

// validateQualifyOverAggregate: an aggregated block's QUALIFY is resolved, in
// Java, against the GroupBy's output (QueryVisitor.visitSimpleTable resolves it
// after setOperator(groupBy)), where only the grouping keys are columns. Any
// other column it names, an aggregate's operand included, is 42703 "Attempting
// to query non existing column X". References to an enclosing query are left
// to it.
func validateQualifyOverAggregate(sq *selectQuery, resolver *expr.Resolver) error {
	qualify := sq.qualifyAfterAggregate
	if sq.havingIsQualify {
		qualify = sq.havingExpr
	}
	if qualify == nil {
		return nil
	}
	keys := make(map[string]bool)
	for _, gb := range sq.groupBy {
		if gb.expr != nil {
			continue
		}
		keys[parseColRef(unicode15.ToUpperString(gb.display)).bare()] = true
		if gb.qualified {
			keys[unicode15.ToUpperString(gb.bare)] = true
		}
	}
	isOuter := outerColumnRefFilter(sq, resolver)
	var bad string
	var visit func(n antlr.Tree)
	visit = func(n antlr.Tree) {
		if n == nil || bad != "" {
			return
		}
		switch n.(type) {
		case *antlrgen.QueryContext, antlrgen.IQueryExpressionBodyContext:
			return
		}
		if c, ok := n.(*antlrgen.FullColumnNameExpressionAtomContext); ok {
			if isOuter != nil && isOuter(c.FullColumnName().FullId()) {
				return
			}
			uids := c.FullColumnName().FullId().AllUid()
			bare := functions.NormalizeIdentifier(uids[len(uids)-1].GetText())
			if !keys[unicode15.ToUpperString(bare)] {
				bad = bare
			}
			return
		}
		for i := 0; i < n.GetChildCount(); i++ {
			visit(n.GetChild(i))
		}
	}
	visit(qualify)
	if bad != "" {
		return api.NewErrorf(api.ErrCodeUndefinedColumn, "Attempting to query non existing column %s", bad)
	}
	return nil
}

// sortOwnedBySelect reports whether sort is THIS select shell's own sort:
// reachable from the select's projection through row-preserving single-child
// operators only. A Sort below another Project/Aggregate belongs to a NESTED
// select (derived table / CTE body); rewriting its ordinals against the
// OUTER projection would swap in an unrelated item — `SELECT total FROM
// (SELECT id AS x, SUM(score) AS total … ORDER BY 1 …) d` must keep the
// inner ordinal on inner item 1, never the outer's slot 1.
func sortOwnedBySelect(proj *logical.LogicalProject, sort *logical.LogicalSort) bool {
	cur := proj.Input
	for cur != nil {
		if cur == logical.LogicalOperator(sort) {
			return true
		}
		switch cur.(type) {
		case *logical.LogicalFilter, *logical.LogicalLimit, *logical.LogicalDistinct:
			ch := cur.Children()
			if len(ch) != 1 {
				return false
			}
			cur = ch[0]
		default:
			return false
		}
	}
	return false
}

// operatorContains reports whether target appears in root's subtree
// (including root itself). Used to determine relative operator placement
// when a pass's rewrite depends on which of two operators is above.
func operatorContains(root, target logical.LogicalOperator) bool {
	if root == nil {
		return false
	}
	if root == target {
		return true
	}
	for _, ch := range root.Children() {
		if operatorContains(ch, target) {
			return true
		}
	}
	return false
}
