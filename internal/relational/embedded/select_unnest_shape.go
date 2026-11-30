// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, SemanticAnalyzer.java, ExpressionVisitor.java,
// and others),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"strings"

	"fdb.dev/internal/relational/functions"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/unicode15"
)

// rejectAtOrdinality rejects an `AT atAlias` ordinality clause on an OUTER
// JOIN's source, which is never a lateral array unnest (the target crashes on a
// correlated path there, "quantifier does not flow records";
// unnestCandidateShape), so an AT on it is Java's table-branch refusal,
// WRONG_OBJECT_TYPE. A comma or INNER JOIN source and a block's first FROM item
// carry the AT on instead, and it is decided once the item is classified
// (atOnJoinSourceError, rejectPrimaryAtOnTable, the collection binding).
// RFC-142.
func rejectAtOrdinality(item *antlrgen.AtomTableItemContext) error {
	if item != nil && item.GetAtAlias() != nil {
		return atOnNonArrayError(strings.Join(uidSegments(item.TableName()), "."), "a table")
	}
	return nil
}

// atAliasOf returns the quote-stripped `AT atAlias` ordinal alias of a
// table source, or "" when absent. Used for comma sources that may be a
// lateral array unnest (the translator binds the ordinal). RFC-142.
func atAliasOf(item *antlrgen.AtomTableItemContext) string {
	if item == nil || item.GetAtAlias() == nil {
		return ""
	}
	return functions.NormalizeIdentifier(item.GetAtAlias().GetText())
}

// visibleFromAliases returns the set (upper-cased) of FROM-source aliases
// that are VISIBLE in the current query's FROM scope at the point of a comma
// source: the primary source's effective alias plus every PRIOR join's
// effective alias. A derived-table / CTE / subquery JOIN source contributes
// ONLY its outer alias (`d` in `(SELECT …) AS d`), never the table names
// hidden inside its body — those are out of scope here. A prior lateral-unnest
// leg contributes its element/ordinal aliases. Its reader is the table-first
// alias collision (rememberTemplateAliasTableQualifiers); the unnest classifier
// no longer consults it (unnestCandidateShape).
//
// `priorJoins` is the slice of joins BEFORE the candidate comma source.
// RFC-142.
func visibleFromAliases(primaryTable, primaryAlias string, priorJoins []joinClause, resolvesToTable tableResolver) map[string]struct{} {
	set := make(map[string]struct{}, len(priorJoins)+1)
	add := func(table, alias string) {
		eff := alias
		if eff == "" {
			eff = table
		}
		if eff != "" {
			set[unicode15.ToUpperString(eff)] = struct{}{}
		}
	}
	add(primaryTable, primaryAlias)
	for _, pj := range priorJoins {
		// A derived/CTE/subquery join exposes only its outer alias as a
		// visible source; the hidden body tables are out of scope.
		if pj.derivedQuery != nil || pj.catalogAwareInnerPlan != nil {
			if pj.alias != "" {
				set[unicode15.ToUpperString(pj.alias)] = struct{}{}
			}
			continue
		}
		// Classify the prior leg against the set accumulated SO FAR (the aliases
		// visible to its left) using the SAME shape predicate the candidate uses,
		// and nothing besides: an INNER join's unnest leg carries its ON, so the
		// ON cannot tell a table leg from an unnest one (`q JOIN q.bs ON c,
		// bs.tags` names the element by its default alias bs, measured in
		// conformance/ws_f_join_unnest_conformance_test.go). A prior
		// lateral-unnest leg exposes its element/ordinal binding alias, not a
		// real table; a prior table leg exposes its table alias. RFC-142.
		if unnestCandidateShape(pj, resolvesToTable) {
			asAlias, atAlias := unnestAliases(pj)
			if asAlias != "" {
				set[unicode15.ToUpperString(asAlias)] = struct{}{}
			}
			if atAlias != "" {
				set[unicode15.ToUpperString(atAlias)] = struct{}{}
			}
			continue
		}
		add(pj.tableName, pj.alias)
	}
	return set
}

// primaryUnnestClause is a query block's PRIMARY FROM source read as a lateral
// unnest's clause, for the one classifier, lowering and scope binding the join
// legs use.
func primaryUnnestClause(tableName, alias string, aliasExplicit bool, atAlias string, segments []string, bindingID string) joinClause {
	return joinClause{
		tableName: tableName, alias: alias, aliasExplicit: aliasExplicit, atAlias: atAlias,
		segments: segments, bindingID: bindingID, fromComma: true, joinType: joinTypeInner,
	}
}

// primaryIsCorrelatedUnnest reports whether a query block's PRIMARY FROM source
// is a correlated array unnest. Java's generateAccess reads a FROM item that
// names no table with resolveCorrelatedIdentifier over the operators including
// the outer ones, and for the first FROM item of a block those are the
// enclosing queries' alone: an EXISTS or scalar subquery's outer query, or a
// derived table's prior FROM sources (`FROM w, (SELECT v FROM w.arr AS v) AS
// d`, measured). A block with no enclosing scope has nothing to correlate to
// and keeps the table reading (Java: "Unknown reference"); without a catalog
// (resolvesToTable nil) nothing is classified.
//
// Only a DOTTED item that names no table qualifies. unnestCandidateShape's AT
// shortcut (which keeps a join item carrying AT an unnest node until the join's
// AT verdict runs) does not apply here: a first item has no join verdict, and
// Java reads a single name as a CTE, a table or an unknown table before any AT
// (rejectPrimaryAtOnTable decides those), so `EXISTS (SELECT p FROM arr AT p)`
// is 42F01 there, not an unnest of the outer arr (measured).
func primaryIsCorrelatedUnnest(enclosing *semantic.Scope, clause joinClause, resolvesToTable tableResolver) bool {
	return enclosing != nil && resolvesToTable != nil && len(clause.segments) >= 2 &&
		!resolvesToTable(clause.segments)
}

// lateralUnnestCandidate returns a LogicalUnnest for a comma or INNER join FROM
// source that IS a lateral array unnest candidate (`FROM t, t.arr AS x [AT
// ord]`, `FROM t JOIN t.arr AS x ON c`), else nil. The translator does the final
// array-vs-scalar / collision check.
//
// A source is a candidate IFF it is not a derived/CTE source AND
// `unnestCandidateShape` holds. See that helper for the precise gate; in short:
//
//   - a DOTTED source (≥2 segments) is a candidate unless it resolves to a
//     table or CTE: Java's `generateAccess` resolves a FROM identifier as a
//     CTE/table/view/function FIRST and otherwise falls through to
//     `resolveCorrelatedIdentifier`, the column lookup over every operator in
//     scope, which the collection binding runs (bindLateralCollections) and
//     which refuses a path naming nothing, "Unknown reference <path>".
//   - a source carrying an `AT` ordinal alias is ALWAYS a candidate, even when
//     it is a table: AT explicitly requests ordinality,
//     which is valid ONLY on a correlated array, so the translator must reach
//     it and reject a non-array AT cleanly (WRONG_OBJECT_TYPE) rather than
//     silently dropping the AT and treating the source as a plain table.
//
// RFC-142.
func lateralUnnestCandidate(j joinClause, resolvesToTable tableResolver) *logical.LogicalUnnest {
	if j.derivedQuery != nil || j.catalogAwareInnerPlan != nil {
		return nil
	}
	if !unnestCandidateShape(j, resolvesToTable) {
		return nil
	}
	asAlias, atAlias := unnestAliases(j)
	return &logical.LogicalUnnest{
		Segments: j.segments,
		Alias:    asAlias,
		AtAlias:  atAlias,
		Binding:  j.bindingID,
	}
}

// tableResolver reports whether a dotted FROM-source name (its un-flattened uid
// segments) resolves to a real TABLE or CTE — i.e. Java's `tableExists` /
// `findCteMaybe`. When it returns true, `generateAccess`'s table/CTE branch wins
// and the source is NOT a correlated unnest. nil means "no metadata available
// here" (the parser-only path); the table-first demotion is then applied later
// by `demoteQualifiedTableUnnest` once metadata is in scope. RFC-142.
type tableResolver func(segments []string) bool

// unnestCandidateShape is the SINGLE classification predicate shared by the
// logical lowering (lateralUnnestCandidate) and the WHERE/projection scope
// binding (isLateralUnnestJoin). They MUST agree exactly or the scope source
// is registered for a shape the lowering treats as a table (or vice versa).
// `j` must not be a derived/CTE source; the callers check that.
//
// Mirrors Java's `LogicalOperator.generateAccess` resolution ORDER: a FROM
// identifier is a CTE/TABLE/view/function FIRST, and only falls through to a
// correlated array field otherwise. So a dotted source that `resolvesToTable`
// (a template-qualified real table, e.g. `s.PB` where `s` is the template's name, or a
// CTE) is NOT an unnest — UNLESS it carries an AT ordinal alias, which Java
// rejects on a table with WRONG_OBJECT_TYPE; that AT case stays on the unnest
// path so the translator surfaces the faithful diagnostic. RFC-142.
func unnestCandidateShape(j joinClause, resolvesToTable tableResolver) bool {
	// A comma source, and an explicit INNER join's source (`JOIN`, `INNER
	// JOIN`, `CROSS JOIN`), may be a lateral array unnest: Java's
	// visitInnerJoin visits the right side through visitAtomTableItem, the
	// comma source's own path, BEFORE it reads the ON or the USING, so
	// generateAccess reads `w.arr` as a correlated field there too. The ON, or
	// the USING's equalities over the element's members (resolveJoinUsingClause,
	// synthesized here as an ON by parseJoinClauses, the right copy hidden), is
	// an inner-join expression of the one flat select (`w JOIN w.arr AS v ON c`
	// is `FROM w, w.arr AS v WHERE c`; foldInnerOnExistsIntoWhere moves the ON
	// into the WHERE). Measured (conformance/ws_f_join_unnest_conformance_test.go).
	// An OUTER join's source is not: the target crashes on it (XXXXX
	// "quantifier does not flow records"), and Go reads it as a table. RFC-142
	// R5.
	if !j.fromComma && j.joinType != joinTypeInner {
		return false
	}
	// An AT ordinal alias forces the unnest LOGICAL node so the AT survives to the
	// translator / demoteQualifiedTableUnnest, which validate it (AT is valid only
	// on a correlated array; AT on a table → WRONG_OBJECT_TYPE). Even an
	// AT-on-a-template-qualified-table stays a LogicalUnnest here so the AT is not
	// silently dropped into a plain table scan; the scope binding separately
	// declines to register a virtual unnest source for it (see templateQualifiedTableUnnest).
	// RFC-142.
	if j.atAlias != "" {
		return true
	}
	// A dotted source that names no table is a correlated field access
	// (Java's generateAccess falls through to resolveCorrelatedIdentifier,
	// which reads the path with the column lookup over every operator in
	// scope, the outer queries' included): through a prior source's alias or
	// its qualified name, a struct column's bare name, the doubled qualifier,
	// or an outer query's source. The collection binding resolves the path the
	// same way (bindLateralCollections) and refuses one that names nothing,
	// "Unknown reference <path>" as Java does. An undotted source is a table.
	if len(j.segments) < 2 {
		return false
	}
	// Table-first (Java generateAccess): even though segment 0 names a visible
	// alias, if the WHOLE dotted name resolves to a real template-qualified table
	// or CTE, the table branch wins — it is a cross join, not a correlated
	// unnest. (`FROM PA AS s, s.PB`: `s` is a visible alias AND the template's name,
	// but `s.PB` is the real table PB — a table, not an unnest of PA.) RFC-142.
	if resolvesToTable != nil && resolvesToTable(j.segments) {
		return false
	}
	return true
}

// rememberTemplateAliasTableQualifiers records the table-first collision before
// normalizeQualifiedSelectSources removes the template segment. Only a
// source alias that actually serves as the template qualifier of a later real
// table is marked; ordinary `FROM PA AS x` keeps the alias-hides-table rule.
func rememberTemplateAliasTableQualifiers(sq *selectQuery, resolvesToTable tableResolver) {
	if sq == nil || resolvesToTable == nil {
		return
	}
	visible := visibleFromAliases(sq.tableName, sq.tableAlias, nil, resolvesToTable)
	for i, j := range sq.joins {
		if len(j.segments) == 2 && resolvesToTable(j.segments) {
			if _, collision := visible[unicode15.ToUpperString(j.segments[0])]; collision {
				if sq.tableQualifierAliases == nil {
					sq.tableQualifierAliases = make(map[string]bool)
				}
				sq.tableQualifierAliases[unicode15.ToUpperString(j.segments[0])] = true
			}
		}
		visible = visibleFromAliases(sq.tableName, sq.tableAlias, sq.joins[:i+1], resolvesToTable)
	}
}

// templateQualifiedTableUnnest reports whether a comma source is a TEMPLATE-QUALIFIED
// table (segments `[template, table]` where the resolver confirms the dotted name
// is a real table/CTE). Used by the WHERE/projection scope binding to decline
// registering a virtual unnest scope source for such a source — it is a table,
// so the scope must resolve its columns as a table cross join, not an unnest.
// (Without this, an AT-on-a-table source like `FROM PA, s.PB AT a`, which
// unnestCandidateShape keeps as a LogicalUnnest so the AT survives to the
// WRONG_OBJECT_TYPE rejection, would also be mis-registered as an unnest source
// and shadow the real table resolution.) RFC-142.
func templateQualifiedTableUnnest(j joinClause, resolvesToTable tableResolver) bool {
	return resolvesToTable != nil && len(j.segments) == 2 && resolvesToTable(j.segments)
}

// unnestAliases extracts the EXPLICIT-or-defaulted AS alias and the AT (ordinal)
// alias of a lateral-unnest comma source. The parser defaults `j.alias` to the
// flattened segment name (`T1.ARR1`) when no `AS` was written, so an AS alias is
// "explicit" only when it differs from the joined segments.
//
// When no AS alias was written, the element's binding alias DEFAULTS to the LAST
// segment — the array field name (`ARR` for `t.ARR`) — mirroring Java's
// `QueryVisitor.visitAtomTableItem`, which defaults `tableAlias` to
// `visitTableName(...)` (the source name) when the `alias` token is absent. This
// guarantees the element is always referenceable by a non-empty name and that
// `unnestSourceCorrelation` never yields the zero CorrelationIdentifier (which
// would panic in NewQuantifiedObjectValue when planning `FROM t, t.arr` with
// neither AS nor AT).
//
// This is the SINGLE source of truth for the (AS, AT) pair so the logical
// lowering (lateralUnnestCandidate) and the WHERE/projection scope binding
// (unnestScopeSourceAdder) agree on the unnest's correlation name — they MUST,
// or a WHERE-on-element/ordinal predicate resolves to a correlation the inner
// Explode quantifier is not bound under and silently fails to push into the
// inner filter. RFC-142.
func unnestAliases(j joinClause) (asAlias, atAlias string) {
	if j.aliasExplicit || (j.alias != "" && j.alias != strings.Join(j.segments, ".")) {
		asAlias = j.alias
	} else if len(j.segments) > 0 {
		// No explicit AS: default the element binding to the last segment (the
		// array field name), Java's table-name-as-alias fallback.
		asAlias = j.segments[len(j.segments)-1]
	}
	return asAlias, j.atAlias
}
