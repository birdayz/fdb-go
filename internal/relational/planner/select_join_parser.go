// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, SemanticAnalyzer.java, ExpressionVisitor.java,
// and others),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"fmt"
	"strings"

	"fdb.dev/internal/relational/functions"
	"fdb.dev/internal/relational/parser"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
	"github.com/antlr4-go/antlr/v4"
)

// parseJoinClauses parses every explicit JOIN part of a FROM clause into a
// joinClause slice, synthesizes ON predicates for USING-syntax joins (the
// left USING column qualified by its preceding source alias — leftAlias for
// the first join, the prior join's right alias otherwise), and appends the
// implicit comma-FROM cross joins last. It is
// shared by the atom-table primary path AND the derived-table primary path so a
// `FROM (SELECT ...) x JOIN t ON ...` does not silently drop its JOINs.
func parseJoinClauses(srcBase *antlrgen.TableSourceBaseContext, leftAlias string, extraCrossJoins []joinClause) ([]joinClause, error) {
	joins, err := parseJoinParts(srcBase, leftAlias)
	if err != nil {
		return nil, err
	}
	// Implicit cross joins from comma-separated FROM sources run last; the
	// WHERE predicate decides which combinations survive.
	joins = append(joins, extraCrossJoins...)
	return joins, nil
}

// parseJoinParts extracts a table source's JOIN parts, left to right, with
// USING lowered to ON against the preceding source (leftAlias for the first).
func parseJoinParts(srcBase *antlrgen.TableSourceBaseContext, leftAlias string) ([]joinClause, error) {
	var joins []joinClause
	for _, jp := range srcBase.AllJoinPart() {
		jc, jErr := extractJoinClause(jp)
		if jErr != nil {
			return nil, jErr
		}
		joins = append(joins, jc)
	}
	// Synthesize ON predicates for any `USING (col, ...)` joins now that the
	// left source alias chain is known.
	for i := range joins {
		if joins[i].usingUids == nil {
			continue
		}
		leftSrcAlias := leftAlias
		if i > 0 {
			leftSrcAlias = joins[i-1].alias
		}
		synth, sErr := synthesizeUsingOnExpr(joins[i].usingUids, leftSrcAlias, joins[i].alias)
		if sErr != nil {
			return nil, sErr
		}
		// Retain the USING names before clearing: this leg's right side
		// hides them (star expansion + unqualified resolution).
		for _, u := range joins[i].usingUids.AllUid() {
			joins[i].usingHiddenCols = append(joins[i].usingHiddenCols,
				unicode15.ToUpperString(functions.NormalizeIdentifier(u.GetText())))
			joins[i].usingColTexts = append(joins[i].usingColTexts, u.GetText())
		}
		joins[i].onExpr = synth
		joins[i].usingUids = nil
	}
	return joins, nil
}

// synthesizeUsingOnExpr lowers a `USING (col, col, ...)` join clause to the
// equivalent ON expression and parses it back into an IExpressionContext, so
// every downstream ON consumer (map-eval, cascades predicate resolution,
// explain) treats USING exactly like ON. Mirrors Java's
// QueryVisitor.resolveJoinUsingClause: for each column an equality
// `<leftAlias>.col = <rightAlias>.col` is built and the equalities are
// AND-conjoined. The left column is qualified by the preceding source so it
// resolves on the left side (Java resolves it against leftOperators — left
// here is unambiguous, whereas an unqualified col is ambiguous when both
// tables share the name, e.g. `id`); the right column is pinned to the joined
// source. The raw uid text is spliced verbatim so quoting/case-folding match
// how an explicit ON would resolve the same identifiers. (Go does not
// implement USING's right-column hiding for SELECT * — the join columns appear
// on both sides; the equality semantics, which is what USING is for, are
// faithful.)
func synthesizeUsingOnExpr(uidList antlrgen.IUidListContext, leftAlias, rightAlias string) (antlrgen.IExpressionContext, error) {
	uids := uidList.AllUid()
	if len(uids) == 0 {
		return nil, api.NewErrorf(api.ErrCodeSyntaxError, "JOIN ... USING requires at least one column")
	}
	// The alias values are NORMALIZED (NormalizeIdentifier: unquoted folded
	// UPPER, quoted verbatim with quotes removed). Splicing one back into SQL
	// text bare would re-normalize it — a quoted-DDL alias `"e"` (stored `e`)
	// would fold to `E` and resolve nothing (join-tests-outer.yamsql's USING
	// rows). Double-quoting the stored value round-trips exactly: `"e"` stays
	// `e`, an unquoted alias's stored `D` stays `D`.
	quoteAlias := func(alias string) string {
		if strings.Contains(alias, ".") {
			// A template-qualified table name standing in for a missing alias
			// (`JOIN s.t USING (…)`) is a dotted PATH, not one identifier —
			// splice it as before; its segments were already normalized.
			return alias
		}
		return `"` + strings.ReplaceAll(alias, `"`, `""`) + `"`
	}
	terms := make([]string, len(uids))
	for i, u := range uids {
		col := u.GetText()
		terms[i] = fmt.Sprintf("%s.%s = %s.%s", quoteAlias(leftAlias), col, quoteAlias(rightAlias), col)
	}
	onText := strings.Join(terms, " AND ")
	onExpr, err := parser.ParseExpression(onText)
	if err != nil {
		return nil, err
	}
	return onExpr, nil
}

// extractJoinClause parses a single JOIN part (INNER JOIN, LEFT JOIN, etc.) from
// the grammar. INNER, LEFT/RIGHT/FULL OUTER joins are supported (ON or USING).
func extractJoinClause(jp antlrgen.IJoinPartContext) (joinClause, error) {
	switch j := jp.(type) {
	case *antlrgen.InnerJoinContext:
		// A CONDITIONLESS INNER JOIN IS SUPPORTED, and deliberately so.
		//
		// `a JOIN b`, `a INNER JOIN b` and `a CROSS JOIN b` all reach this arm
		// with a null `(ON expression | USING '(' uidList ')')` group, and all
		// three mean the cartesian product. fdb-relational 4.11.1.0 cannot
		// answer any of them — its visitor calls `accept(...)` on the ON-clause
		// expression unconditionally and NPEs on the null — so Go once refused
		// them too, matching the failure.
		//
		// That alignment was the wrong call. The rows Go produces are correct,
		// the syntax is ordinary SQL that every other engine accepts, and
		// nothing here touches the wire: it is a read-side capability Java
		// lacks, which this project allows Go to have. Refusing a query we can
		// answer correctly, in order to reproduce someone else's crash, buys
		// nothing and costs every user who writes CROSS JOIN.
		//
		// The conformance principle still binds where both engines RUN a query.
		// It does not oblige Go to inherit a null-dereference.
		//
		// One consequence worth stating because it is easy to misread later:
		// `a JOIN missing_table` reports the unknown TABLE, not a join error,
		// which is also what Java reports — there is no gate here to preempt
		// source resolution.
		// A derived table (subquery) on the right of an explicit JOIN —
		// `JOIN (SELECT ...) AS x ON ...`. Mirrors the comma-FROM derived path.
		if subItem, isSub := j.TableSourceItem().(*antlrgen.SubqueryTableItemContext); isSub {
			jc, sErr := joinClauseForSubquerySource(subItem, joinTypeInner)
			if sErr != nil {
				return joinClause{}, sErr
			}
			jc.onExpr, jc.usingUids = joinOnOrUsing(j.Expression(), j.USING(), j.UidList())
			return jc, nil
		}
		atomItem, ok := j.TableSourceItem().(*antlrgen.AtomTableItemContext)
		if !ok {
			return joinClause{}, api.NewErrorf(api.ErrCodeUnsupportedOperation,
				"JOIN: unsupported table source item %T", j.TableSourceItem())
		}
		// An INNER join's source may be a lateral array unnest, as a comma
		// source may (unnestCandidateShape; Java's visitInnerJoin visits it
		// through visitAtomTableItem), so its AT ordinal is carried as a comma
		// source's is: the translator binds it on a correlated array and
		// refuses it on a table (WRONG_OBJECT_TYPE).
		parts := uidSegments(atomItem.TableName())
		tblName := strings.Join(parts, ".")
		alias := tblName
		// Grammar is `tableName (AS? alias=uid)?` — AS is optional.
		// `atom.AS()` being nil does NOT mean no alias; check
		// `GetAlias() != nil` so implicit aliases like
		// `JOIN Customer c` are picked up. The primary
		// source reads its alias the same way.
		if atomItem.GetAlias() != nil {
			alias = functions.NormalizeIdentifier(atomItem.GetAlias().GetText())
		}
		onExpr, usingUids := joinOnOrUsing(j.Expression(), j.USING(), j.UidList())
		return joinClause{tableName: tblName, joinType: joinTypeInner, alias: alias, aliasExplicit: atomItem.GetAlias() != nil, onExpr: onExpr, usingUids: usingUids, segments: parts, atAlias: atAliasOf(atomItem), item: atomItem}, nil

	case *antlrgen.OuterJoinContext:
		jt := joinTypeLeft
		if j.RIGHT() != nil {
			jt = joinTypeRight
		} else if j.FULL() != nil {
			jt = joinTypeFull
		}
		// A derived table (subquery) on the right of an outer JOIN —
		// `LEFT JOIN (SELECT ...) AS x ON ...`.
		if subItem, isSub := j.TableSourceItem().(*antlrgen.SubqueryTableItemContext); isSub {
			jc, sErr := joinClauseForSubquerySource(subItem, jt)
			if sErr != nil {
				return joinClause{}, sErr
			}
			jc.onExpr, jc.usingUids = joinOnOrUsing(j.Expression(), j.USING(), j.UidList())
			return jc, nil
		}
		atomItem, ok := j.TableSourceItem().(*antlrgen.AtomTableItemContext)
		if !ok {
			return joinClause{}, api.NewErrorf(api.ErrCodeUnsupportedOperation,
				"JOIN: unsupported table source item %T", j.TableSourceItem())
		}
		// An OUTER join's source is never a lateral array unnest (the target
		// crashes on one, "quantifier does not flow records"; unnestCandidateShape),
		// so AT is invalid here.
		if err := rejectAtOrdinality(atomItem); err != nil {
			return joinClause{}, err
		}
		parts := uidSegments(atomItem.TableName())
		tblName := strings.Join(parts, ".")
		alias := tblName
		// Same implicit-alias note as InnerJoin.
		if atomItem.GetAlias() != nil {
			alias = functions.NormalizeIdentifier(atomItem.GetAlias().GetText())
		}
		onExpr, usingUids := joinOnOrUsing(j.Expression(), j.USING(), j.UidList())
		return joinClause{tableName: tblName, joinType: jt, alias: alias, aliasExplicit: atomItem.GetAlias() != nil, onExpr: onExpr, usingUids: usingUids, segments: parts, item: atomItem}, nil

	case *antlrgen.StraightJoinContext:
		return joinClause{}, api.NewError(api.ErrCodeUnsupportedQuery, "STRAIGHT_JOIN is not supported")
	case *antlrgen.NaturalJoinContext:
		return joinClause{}, api.NewError(api.ErrCodeUnsupportedQuery, "NATURAL JOIN is not supported")
	default:
		return joinClause{}, api.NewErrorf(api.ErrCodeUnsupportedOperation,
			"unsupported JOIN type %T; only INNER JOIN and LEFT/RIGHT/FULL OUTER JOIN are supported", jp)
	}
}

// joinOnOrUsing extracts a JOIN's join condition: an explicit ON expression
// (returned as onExpr) or a `USING (col, ...)` column list (returned as
// usingUids, synthesized into an ON later in extractFromSimpleTable once the
// left source alias is known). At most one is non-nil; a join with neither is
// an unconstrained cross-join (onExpr == nil).
func joinOnOrUsing(onCtx antlrgen.IExpressionContext, using antlr.TerminalNode, uidList antlrgen.IUidListContext) (antlrgen.IExpressionContext, antlrgen.IUidListContext) {
	if onCtx != nil {
		return onCtx, nil
	}
	if using != nil && uidList != nil {
		return nil, uidList
	}
	return nil, nil
}

// joinClauseForSubquerySource builds a joinClause for a derived-table (subquery)
// JOIN source `JOIN (SELECT ...) AS alias`. Mirrors the comma-FROM derived-table
// path (which sets derivedQuery so the dispatcher materializes the subquery as a
// CTE keyed by alias before the join executor runs).
func joinClauseForSubquerySource(subItem *antlrgen.SubqueryTableItemContext, jt joinType) (joinClause, error) {
	alias := ""
	if subItem.GetAlias() != nil {
		alias = functions.NormalizeIdentifier(subItem.GetAlias().GetText())
	}
	if alias == "" {
		return joinClause{}, api.NewError(api.ErrCodeUnsupportedOperation,
			"derived table in JOIN must have an alias")
	}
	return joinClause{
		tableName:    alias,
		joinType:     jt,
		alias:        alias,
		derivedQuery: subItem.Query(),
		segments:     []string{alias},
		item:         subItem,
	}, nil
}
