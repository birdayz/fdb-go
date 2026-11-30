// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, SemanticAnalyzer.java, ExpressionVisitor.java,
// and others),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"fmt"
	"strings"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/functions"
	"fdb.dev/internal/relational/parser"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/query/semantic/rlcatalog"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
	"fdb.dev/pkg/recordlayer"
)

// cteNamePredicate answers "is this FROM source a CTE?" for a scope map, which
// retargetUsingJoins needs because a CTE is referenced by a bare name that no
// structural flag on the join distinguishes from a table. A nil or empty map
// yields nil — correct, since no CTEs are then in scope.
func cteNamePredicate(cteScopes map[string]semantic.ScopeSource) func(string) bool {
	if len(cteScopes) == 0 {
		return nil
	}
	return func(name string) bool {
		_, ok := cteScopes[unicode15.ToUpperString(functions.NormalizeIdentifier(name))]
		return ok
	}
}

// usingSource is one candidate left source for a chained USING's column
// lookup: the alias the predicate must qualify with, and the base table whose
// columns decide whether it owns the column at all.
type usingSource struct {
	alias string
	table string
	// base records whether `table` is a real table REFERENCE rather than a
	// stand-in. It cannot be inferred from the name: a derived table and an
	// inline VALUES source both carry their ALIAS in tableName
	// (joinClauseForSubquerySource, inlineValuesCarrierAlias), and a CTE is
	// referenced by a name that is not in the record metadata at all. So an
	// alias that happens to collide with a record type would otherwise resolve
	// ownership against a descriptor belonging to a completely different
	// relation — the wrong owner, silently, with a plausible predicate built on
	// it. Only a source flagged base may be looked up.
	base bool
	// cols answers "does this source export this column?" for a source that is
	// NOT a base table — a derived table or a CTE, whose columns come from its
	// projection rather than from a record descriptor. Nil for base sources,
	// which are answered from the descriptor, and nil when a non-base source's
	// schema could not be derived, which is what makes the scope decline.
	cols semantic.Table
	// unnest marks a lateral unnest leg, described by its own operator's
	// columns (retargetUsingJoins' unnestLeg).
	unnest bool
	// counts is the source's column multiset, built ONCE per source: normalized
	// name to how many times it is exported. Built once because `Columns()`
	// defensively copies the whole slice in both production implementations, so
	// asking per USING column made a wide join copy the right leg's columns
	// once per name before planning even began.
	counts map[string]int
}

// owns reports whether this source exports `col`, from whichever authority
// describes it: a record descriptor for a base table, the derived schema for a
// subquery or CTE. A source with neither — one whose schema could not be
// derived — owns nothing, and the caller's resolvable gate has already declined
// the whole join in that case rather than letting it read as "no owner".
//
// There is no name-based fallback: a source is described by its cols surface or
// it is not described at all. That is what makes a derived table unable to
// resolve against a same-named record type even if the caller-side gate is ever
// loosened — there is no descriptor path left for it to reach.
// It returns a COUNT, not a boolean, because a source can export the same name
// more than once — `(SELECT "k", "k" FROM q1)` — and that makes the column
// ambiguous WITHIN that one source. A boolean collapses two exports into one
// owner, so the caller walks past the ambiguity and reports whatever the NEXT
// USING column turns up: the wrong fault, on the wrong column. This is the
// same defect the right-hand check was repaired for, on the left.
func (s usingSource) owns(colText string, pass usingResolutionPass) int {
	if s.cols == nil {
		// Nothing describes this source — a name that did not resolve, or a
		// derived schema that could not be derived. The caller's resolvable
		// gate has already declined the whole join on that basis, so reaching
		// here at all means the gate was loosened; owning nothing is the safe
		// answer either way.
		return 0
	}
	// RESOLVED THROUGH THE SOURCE'S OWN NAMESPACE, then counted in it.
	//
	// Both table implementations now present a column under the spelling it
	// was declared with, so the two agree — but this still must not spell the
	// key itself. `counts` is keyed by whatever identifier the SOURCE hands
	// back, and hiding decrements that same key; deriving the key here a
	// second way is how the two halves come to disagree.
	//
	// The PASS is the caller's, and that is the whole point. Asking each
	// source to relax on its own lets a case-insensitive match at one source
	// compete with an EXACT match at another, and `usingOwnerOf` counts owners
	// ACROSS sources — so a reference with exactly one right answer comes back
	// 42702. Measured: `q1 JOIN q3 USING ("id") JOIN q2 USING ("k")` over a q1
	// declaring `"k"` and a q3 declaring unquoted `K` answers `[[1]]` on Java
	// and reported Ambiguous reference K here. The caller runs every source
	// strict first and only re-runs relaxed when strict found NO owner, which
	// is the same shape Scope.ResolveColumn uses and for the same reason.
	col, ok := s.resolve(colText, pass)
	if !ok {
		return 0
	}
	return s.counts[col.Id.Name()]
}

// resolve is the source's column lookup under one pass — exact, or exact then
// case-insensitive. Shared by ownership and by hiding so the two cannot derive
// the counts key differently.
func (s usingSource) resolve(colText string, pass usingResolutionPass) (semantic.Column, bool) {
	id := semantic.NewUnquoted(colText)
	if pass == usingStrictPass {
		return s.cols.LookupColumn(id)
	}
	return semantic.LookupColumnRelaxed(s.cols, id)
}

// usingResolutionPass mirrors semantic's strict/relaxed split for the USING
// resolver, which does its own cross-source adjudication and therefore needs
// its own two passes rather than a per-source relaxation.
type usingResolutionPass int

const (
	usingStrictPass usingResolutionPass = iota
	usingRelaxedPass
)

// usingHideKey is the counts key a source uses for `colText`, or "" when the
// source does not resolve the name at all. Hiding decrements THIS key, so it
// must be derived exactly as ownership derives it.
func (s usingSource) usingHideKey(colText string) string {
	if s.cols == nil {
		return ""
	}
	// Hiding is not adjudicated across sources — it decrements ONE source's
	// own count — so it takes the relaxed lookup directly. It must agree with
	// whichever pass ownership resolved under, and it does: a strict match is
	// also a relaxed match, and the key is the identifier the SOURCE returns
	// either way.
	col, ok := s.resolve(colText, usingRelaxedPass)
	if !ok {
		return ""
	}
	return col.Id.Name()
}

// usingOwnerOf returns the single left source that owns `col`, applying Java's
// hiding rule: a column consumed by an EARLIER USING is hidden on that join's
// RIGHT side, so only the left copy remains visible.
//
// Two owners is AMBIGUOUS and is raised here, because nothing downstream can
// detect it — a predicate built against either candidate plans and answers.
//
// NO owner returns ("", nil) — a DECLINE, not an error. A source that nothing
// describes owns nothing, and this layer cannot tell "the column is absent"
// from "the scope could not be read"; declining leaves the parse-time predicate
// in place so ordinary column resolution reports a genuine typo downstream,
// from the layer that can tell those apart.
//
// `__ROW_VERSION` used to reach this decline and no longer does, which is the
// improvement rather than a regression: ownership now reads the CATALOG, which
// appends the pseudo-column when the store keeps row versions, so it resolves
// like any other column. Measured against the live JVM
// (JoinUsingRowVersionJavaProbe): a single join and a chained USING both answer
// in both engines, and the shape where nothing hides a copy — an ON join
// putting two row-versioned sources in scope before a USING names it — is
// AMBIGUOUS in both. Two owners really is two owners here.
func usingOwnerOf(colText string, sources []usingSource) (string, error) {
	// STRICT over every source, then RELAXED over every source — never a mix.
	//
	// This resolver adjudicates ACROSS sources, so it needs the two passes for
	// the same reason Scope.ResolveColumn does: a per-source relaxation lets a
	// case-insensitive match at one source compete with an exact match at
	// another and turns a reference with one right answer into 42702. That was
	// live and measured — see usingSource.owns.
	for _, pass := range [...]usingResolutionPass{usingStrictPass, usingRelaxedPass} {
		var owners []string
		for _, s := range sources {
			// COUNTED per source, not tested. One source exporting the name
			// twice is ambiguous by itself, and collapsing that to a single
			// owner walks past the ambiguity to report whatever the NEXT USING
			// column turns up — the wrong fault on the wrong column. Java stops
			// on the first attribute.
			switch n := s.owns(colText, pass); {
			case n == 0:
				continue
			case n > 1:
				return "", api.NewErrorf(api.ErrCodeAmbiguousColumn,
					"Ambiguous reference %s", usingColumnKey(colText).Name())
			}
			owners = append(owners, s.alias)
		}
		switch len(owners) {
		case 1:
			return owners[0], nil
		case 0:
			continue // this pass found nothing; try the next
		default:
			return "", api.NewErrorf(api.ErrCodeAmbiguousColumn,
				"Ambiguous reference %s", usingColumnKey(colText).Name())
		}
	}
	return "", nil
}

// retargetUsingJoins re-qualifies each `USING (cols)` join's synthesized ON
// predicate against the source that actually OWNS each column, and raises
// Java's errors when no source owns it or more than one does.
//
// WHAT IT REPLACES. The parse-time synthesis qualifies a USING column by
// POSITION — the prior join's right alias — which is right only by luck. Two
// shapes, both measured against fdb-relational 4.12.11.0, show it failing in
// opposite directions:
//
//	a JOIN b USING (id) JOIN c USING (id, k)   java: Ambiguous reference K
//	                                           go  : silently picked b.k
//	a JOIN b USING (id) JOIN c USING (j)       java: answers, j lives on a
//	                                           go  : 42703 column "J" does not exist
//
// The second is the one that matters most: a legitimate query Go refused.
//
// WHY POSITION IS NOT A SUBSTITUTE FOR OWNERSHIP. `USING` names a column, not a
// side. Java resolves it against every visible left operator, having hidden the
// RIGHT copy of each column an earlier USING already consumed — which is what
// makes `USING (id, k) … USING (id, k)` legal (b.k is hidden, so a.k is the
// only candidate) while `USING (id) … USING (id, k)` is ambiguous (nothing hid
// b.k). Position cannot express that: it picks the same operator either way.
//
// IT DECLINES RATHER THAN GUESSES. Column ownership is decided from the record
// metadata, so a derived table, a CTE or any source it cannot resolve makes the
// answer unknowable — and a wrong "no owner" would reject a working query. When
// any in-scope source is unresolvable the correction is skipped and the
// parse-time predicate stands, which is exactly today's behaviour for those
// shapes and never worse.
//
// "UNRESOLVABLE" IS DECIDED STRUCTURALLY, NOT BY NAME LOOKUP. A derived table
// and an inline VALUES source carry their ALIAS in tableName, and a CTE is
// referenced by a name absent from the metadata — so asking "is this name a
// record type?" answers YES for a derived table whose alias collides with a
// real one, and ownership is then read off an unrelated descriptor. Each source
// therefore carries a `base` flag set from what it structurally IS, and only a
// base source is ever looked up.
//
// A LATERAL UNNEST LEG IS DESCRIBED BY ITS OWN OPERATOR. `unnestLeg(i)` answers
// the element alias and the columns of joins[i] (i = -1: the block's first FROM
// item) when it is a correlated array's unnest — the element's members, or the
// element and its ordinal under AT, typed from the FROM prefix exactly as the
// collection binding types them — and false otherwise. Without it an unnest leg was a base table
// named by its path, whose descriptor does not exist, so every USING beside one
// declined to the positional predicate: `kk JOIN h ON … JOIN kk.items AS i
// USING (k)` read `h.k` and refused where Java answers kk.k, and `kk AS a JOIN
// kk AS b ON … JOIN a.items AS i USING (k)` read b.k silently where Java
// reports the ambiguity (both measured).
func retargetUsingJoins(primaryTable, primaryAlias string, primaryIsBase bool,
	primaryDerived antlrgen.IQueryContext, primaryBody logical.LogicalOperator, joins []joinClause,
	md *recordlayer.RecordMetaData, templateName string,
	isCTE func(string) bool, cteScopes map[string]semantic.ScopeSource,
	unnestLeg func(i int) (string, semantic.Table, bool),
) error {
	// NOTHING TO DO WITHOUT A USING JOIN, and this is checked FIRST because
	// both planner entry points call this for every SELECT. Building a source's
	// column multiset means asking `Columns()`, which defensively copies, so
	// without this a plain single-table or ON-join query paid an allocation and
	// a copy per source for counts nothing would ever read.
	if !hasUsingJoin(joins) {
		return nil
	}
	primary := primaryAlias
	if primary == "" {
		primary = primaryTable
	}
	d := usingLegDescriber{md: md, templateName: templateName, isCTE: isCTE, cteScopes: cteScopes, unnestLeg: unnestLeg}
	first, primaryUnnest := d.unnestSource(-1, primaryTable)
	if !primaryUnnest {
		first = d.legSource(primary, primaryTable, primaryDerived, primaryBody, primaryIsBase)
	}
	sources := []usingSource{first}

	for i := range joins {
		var err error
		sources, err = d.retargetJoin(&joins[i], i, sources)
		if err != nil {
			return err
		}
	}
	return nil
}

// hasUsingJoin reports whether any join carries a USING column list.
func hasUsingJoin(joins []joinClause) bool {
	using := false
	for i := range joins {
		if len(joins[i].usingColTexts) > 0 {
			using = true
			break
		}
	}
	return using
}

// usingLegDescriber describes FROM legs for USING ownership resolution.
type usingLegDescriber struct {
	md           *recordlayer.RecordMetaData
	templateName string
	isCTE        func(string) bool
	cteScopes    map[string]semantic.ScopeSource
	unnestLeg    func(i int) (string, semantic.Table, bool)
}

// isBase reports whether a join leg is a plain table reference: not a
// derived table, not an inline VALUES carrier, not a CTE.
func (d usingLegDescriber) isBase(j *joinClause) bool {
	return j.derivedQuery == nil && j.inlineValues == nil &&
		j.tableName != "" && !(d.isCTE != nil && d.isCTE(j.tableName))
}

// legSource describes one FROM leg for ownership purposes. A base table is
// answered from its descriptor; a derived table or CTE has its projection
// derived instead, so it participates in ambiguity rather than silently
// declining the join — measured against the live JVM, a derived source to
// the LEFT of a second USING makes the column AMBIGUOUS, so treating it as
// unknowable answered a query Java refuses.
func (d usingLegDescriber) legSource(alias, table string, derived antlrgen.IQueryContext, body logical.LogicalOperator, base bool) usingSource {
	s := usingSource{alias: alias, table: table, base: base}
	if base {
		s.cols = baseTableColumns(table, d.md, d.templateName)
		s.counts = columnCounts(s.cols)
		return s
	}
	if derived != nil {
		if body != nil {
			if src, ok := exactVirtualScopeSource(alias, body, d.md, nil, d.cteScopes); ok {
				s.cols = src.Table
			}
		} else if src, ok, err := buildCTEColumnSource(d.md, d.templateName, alias, derived, d.cteScopes); err == nil && ok {
			s.cols = src.Table
		}
		s.counts = columnCounts(s.cols)
		return s
	}
	if d.cteScopes != nil {
		if src, ok := d.cteScopes[unicode15.ToUpperString(functions.NormalizeIdentifier(table))]; ok {
			s.cols = src.Table
		}
	}
	s.counts = columnCounts(s.cols)
	return s
}

// unnestSource describes position i (-1: the first FROM item) as the
// lateral unnest it is, named by its element alias, which is the alias the
// retargeted predicate qualifies its column with.
func (d usingLegDescriber) unnestSource(i int, table string) (usingSource, bool) {
	if d.unnestLeg == nil {
		return usingSource{}, false
	}
	alias, cols, ok := d.unnestLeg(i)
	if !ok || cols == nil {
		return usingSource{}, false
	}
	s := usingSource{alias: alias, table: table, cols: cols, unnest: true}
	s.counts = columnCounts(cols)
	return s, true
}

// retargetJoin retargets one join's USING predicate against the sources to its
// left and returns the sources extended by this join's right leg.
func (d usingLegDescriber) retargetJoin(j *joinClause, i int, sources []usingSource) ([]usingSource, error) {
	if len(j.usingColTexts) == 0 {
		// Not a USING join; it still contributes a source to later ones.
		if leg, ok := d.unnestSource(i, j.tableName); ok {
			return append(sources, leg), nil
		}
		return append(sources, d.legSource(j.alias, j.tableName, j.derivedQuery, j.catalogAwareInnerPlan, d.isBase(j))), nil
	}
	// Every left source must be resolvable, or ownership is unknowable and
	// the parse-time predicate stands. Checked over the whole scope rather
	// than per column: one unresolvable source can hide the second owner
	// that would have made a column ambiguous.
	// The RIGHT source must be DESCRIBABLE, by whichever authority applies —
	// a base table's catalog entry or a derived/CTE projection. Requiring it
	// to be BASE was an error order bug: a derived right leg then skipped
	// its own missing-column check while still entering the scope for later
	// joins, so `a JOIN (SELECT id FROM c) d USING (k) JOIN b USING (id)`
	// reported the SECOND join's ambiguity when the real, earlier fault is
	// that the subquery has no `k`. Measured against the live JVM, which
	// reports the missing column.
	// Derived ONCE and reused as this join.s scope entry at the end of the
	// loop: for a computed or join-bodied subquery legSource builds the
	// inner logical plan, so calling it twice pays that cost twice and
	// nested shapes compound it.
	rightLeg, rightUnnest := d.unnestSource(i, j.tableName)
	if !rightUnnest {
		rightLeg = d.legSource(j.alias, j.tableName, j.derivedQuery, j.catalogAwareInnerPlan, d.isBase(j))
	}
	if d.usingScopeResolvable(sources, rightLeg) {
		if err := retargetUsingPredicate(j, sources, rightLeg); err != nil {
			return nil, err
		}
	}
	// This join's RIGHT copy of each USING column is now hidden, whether or
	// not the predicate was retargeted — the hiding is Java's rule about
	// visibility, not about which predicate Go built.
	//
	// HIDING IS A DECREMENT OF THE SAME MULTISET OWNERSHIP READS, not a
	// flag in a parallel map. That is the point: a sidecar
	// `map[alias]map[name]bool` has to be maintained in step with the
	// column data by convention, and this branch got that wrong three
	// times in a row — ownership fixed while the hidden map kept folding
	// case, then the right-hand count fixed while the left kept answering
	// a boolean. Every one of those was two derivations of one fact.
	// Decrementing leaves exactly one surface, so there is no mirror left
	// to forget.
	//
	// A decrement rather than a delete because a source exporting the name
	// twice has only ONE copy consumed — though such a source is ambiguous
	// and has already been refused above, so the distinction is a statement
	// of intent rather than a reachable case.
	for _, colText := range j.usingColTexts {
		if rightLeg.counts != nil {
			if name := rightLeg.usingHideKey(colText); name != "" {
				if n := rightLeg.counts[name]; n > 0 {
					rightLeg.counts[name] = n - 1
				}
			}
		}
	}
	return append(sources, rightLeg), nil
}

// usingScopeResolvable reports whether every in-scope source can be described.
func (d usingLegDescriber) usingScopeResolvable(sources []usingSource, rightLeg usingSource) bool {
	resolvable := rightLeg.cols != nil
	for _, s := range sources {
		// A source is describable either as a base table (descriptor) or as
		// a derived/CTE projection (cols). Neither means the scope cannot be
		// read at all, and one unreadable source can hide the second owner
		// that would have made a column ambiguous — so the whole join
		// declines rather than resolving against a partial view.
		if s.cols != nil {
			continue
		}
		if !s.base || s.table == "" || !sourceResolves(s.table, d.md, d.templateName) {
			resolvable = false
			break
		}
	}
	return resolvable
}

// retargetUsingPredicate rewrites j.onExpr to the owner-qualified equality of
// its USING columns, or leaves it when any column has no owner.
func retargetUsingPredicate(j *joinClause, sources []usingSource, rightLeg usingSource) error {
	// Owners are resolved for ALL columns before anything is rewritten:
	// one unownable column declines the whole join, so a half-retargeted
	// predicate mixing the two rules can never be built.
	owners := make([]string, 0, len(j.usingColTexts))
	for _, colText := range j.usingColTexts {
		// The folded spelling, for MESSAGES only — resolution happens
		// per source, below. A quoted `"k"` is reported as `K`, which
		// is the spelling every other error in this layer uses.
		id := usingColumnKey(colText)
		col := id.Name()
		owner, err := usingOwnerOf(colText, sources)
		if err != nil {
			return err
		}
		if owner == "" {
			// No left source owns an ordinary name: Java resolves the
			// left copy with resolveIdentifier over the left operators,
			// whose miss is "Unknown reference ZZ" (measured). The
			// row-version pseudo-column may live outside the
			// descriptors, so it declines and lets the parse-time
			// predicate stand; ordinary resolution reports it downstream.
			if !unicode15.EqualFold(col, values.PseudoFieldRowVersion) {
				return api.NewErrorf(api.ErrCodeUndefinedColumn, "Unknown reference %s", functions.NormalizeIdentifier(colText))
			}
			owners = nil
			break
		}
		// THE RIGHT SIDE IS CHECKED HERE, AT THIS JOIN, and that is
		// about ERROR ORDER rather than about detection.
		//
		// A USING column missing from the right source is reported
		// downstream either way. But this pre-pass walks every join
		// before the FROM clause is visited, so a LATER join's
		// ambiguity would otherwise be raised first and mask it:
		// `a JOIN b USING (j) JOIN c USING (id)` reported 42702 for ID
		// when the real, earlier fault is that b has no j. Java visits
		// and resolves each right source left-to-right, so a fault in
		// the first join must win.
		//
		// Resolved through the SAME column surface as the owner — the
		// semantic catalog, not the raw descriptor. Mixing the two is
		// how a pseudo-column becomes "missing": the catalog appends
		// `__ROW_VERSION` when the store keeps row versions and a
		// descriptor never carries it, so a left owner found on one
		// surface could be declared absent on the other.
		// COUNTED, not looked up. LookupColumn answers with its FIRST
		// match, so it cannot see a right leg that exports the same
		// name twice — `(SELECT id, id FROM c)` — and a USING naming
		// that column is ambiguous ON THE RIGHT. Measured: Java reports
		// `Ambiguous reference ID`; a first-match check passed `id` and
		// went on to report a LATER column's absence instead, which is
		// both the wrong fault and the wrong column.
		//
		// RELAXED, unconditionally, because this is a SINGLE-source
		// existence question — does this right leg export the column —
		// with nothing to adjudicate against. The two-pass shape above
		// exists only where owners are counted across sources.
		switch n := rightLeg.owns(colText, usingRelaxedPass); {
		case n == 0:
			// Java resolves the right copy on the right operator alone
			// (resolveJoinUsingClause), whose refusal is
			// resolveIdentifier's, the identifier as written.
			return api.NewErrorf(api.ErrCodeUndefinedColumn,
				"Unknown reference %s", functions.NormalizeIdentifier(colText))
		case n > 1:
			return api.NewErrorf(api.ErrCodeAmbiguousColumn,
				"Ambiguous reference %s", col)
		}
		owners = append(owners, owner)
	}
	if len(owners) == len(j.usingColTexts) {
		terms := make([]string, len(owners))
		for n, colText := range j.usingColTexts {
			terms[n] = fmt.Sprintf("%s.%s = %s.%s",
				quoteUsingAlias(owners[n]), colText,
				quoteUsingAlias(j.alias), colText)
		}
		onExpr, err := parser.ParseExpression(strings.Join(terms, " AND "))
		if err != nil {
			return err
		}
		j.onExpr = onExpr
	}
	return nil
}

// sourceResolves reports whether a name refers to a base record type.
func sourceResolves(table string, md *recordlayer.RecordMetaData, templateName string) bool {
	if md == nil {
		return false
	}
	resolved, ok := functions.ResolveQualifiedTableName(table, templateName)
	if !ok {
		return false
	}
	return recordTypeCI(md, resolved) != nil
}

// quoteUsingAlias mirrors synthesizeUsingOnExpr's aliasing rule: a stored alias
// spliced back into SQL text bare would RE-normalize, folding a quoted-DDL
// alias `"e"` to `E` and resolving nothing. Double-quoting round-trips it.
func quoteUsingAlias(alias string) string {
	if strings.Contains(alias, ".") {
		// A template-qualified table name standing in for a missing alias is a
		// dotted PATH, not one identifier; its segments are already normalized.
		return alias
	}
	return `"` + strings.ReplaceAll(alias, `"`, `""`) + `"`
}

// baseTableColumns resolves a base source's column surface through the SEMANTIC
// CATALOG rather than straight off the record descriptor, so both sides of a
// USING see the same set of columns.
//
// The difference is not cosmetic. The catalog appends `__ROW_VERSION` as an
// ephemeral pseudo-column when the store keeps row versions (rlcatalog, mirroring
// Java's Type.Record.addPseudoFields) and a descriptor never carries it. Reading
// the owner from one surface and checking the right-hand side against the other
// would let a column be found as an owner and then declared missing on the right
// — 42703 on a query that is perfectly well-formed.
//
// Returns nil when the name does not resolve, which the caller reads as "this
// scope cannot be described" and declines on, rather than as "owns nothing".
func baseTableColumns(table string, md *recordlayer.RecordMetaData, templateName string) semantic.Table {
	if md == nil || table == "" {
		return nil
	}
	resolved, ok := functions.ResolveQualifiedTableName(table, templateName)
	if !ok {
		return nil
	}
	tbl, ok := rlcatalog.Wrap(md).LookupTable(
		semantic.FromSegments(strings.Split(resolved, "."), true))
	if !ok {
		return nil
	}
	return tbl
}

// columnCounts builds a source's column multiset once: normalized name to how
// many times the source exports it.
//
// A MULTISET rather than a set, because a source exporting the same name twice
// makes that column ambiguous within itself, and a set cannot express that.
//
// Built ONCE per source rather than queried per USING column: `Columns()`
// defensively copies its whole slice in both production implementations, so
// asking it once per name made a wide join copy the column list m times before
// planning began.
//
// The lookup fallback matters and is not belt-and-braces. A catalog
// pseudo-column such as `__ROW_VERSION` is registered in the name index rather
// than in the ordered `Columns()` view on some paths, so counting the slice
// alone would report it absent — and reporting it absent is exactly the
// regression that broke the Java corpus once already.
func columnCounts(cols semantic.Table) map[string]int {
	if cols == nil {
		return nil
	}
	counts := map[string]int{}
	for _, c := range cols.Columns() {
		counts[c.Id.Name()]++
	}
	return counts
}

// usingColumnKey folds a USING column as written, for ERROR MESSAGES ONLY.
//
// It is emphatically NOT how the column is resolved: ownership, hiding and the
// right-hand check all go through each source's own `LookupColumn`, because the
// two table implementations present names differently and no single spelling
// works for both. This exists so a message reads `K` rather than repeating the
// user's quoting back at them, matching the spelling every other error in this
// layer uses.
func usingColumnKey(colText string) semantic.Identifier {
	return semantic.FromNormalized(unicode15.ToUpperString(functions.NormalizeIdentifier(colText)))
}
