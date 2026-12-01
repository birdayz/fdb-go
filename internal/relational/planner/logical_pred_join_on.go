// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// SemanticAnalyzer.java, LogicalOperator.java, CountValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/query/lower"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/query/semantic/rlcatalog"
	"fdb.dev/internal/relational/relapi"
	recordlayer "fdb.dev/pkg/recordlayer"
)

// bindingOrAlias resolves a FROM leg's binding correlation name: the
// parser-minted duplicate-leg id when present, else the alias. The single
// mint authority (assignFromLegBindingIDs)
// sets bindingID only on LATER duplicate legs; every non-duplicate leg keeps
// its alias as the correlation, so the resolver emits QOV(binding) addressing
// the leg's own quantifier — never the colliding alias namespace. Every scope
// builder reads THIS one helper so no site re-derives the fallback.
func bindingOrAlias(bindingID string, aliasID semantic.Identifier) string {
	if bindingID != "" {
		return bindingID
	}
	return aliasID.Name()
}

// bindJoinOns walks the logical plan tree to find LogicalJoin nodes and gives
// each its OnPredicate, the ON condition of its AST resolved in the full join
// scope. The join nodes are created in order matching sq.joins, so we match them
// sequentially by walking the left-child spine (the builder chains joins
// left-to-right with op = NewJoin(op, right, ...)).
func bindJoinOns(op logical.LogicalOperator, sq *selectQuery, md *recordlayer.RecordMetaData, templateName string, cteScopes map[string]semantic.ScopeSource, cteOnScopes map[string]semantic.ScopeSource, cteProducers ...logical.CTERegistry) error {
	cat := rlcatalog.Wrap(md)
	analyzer := semantic.NewAnalyzer(cat, false)

	// Collect LogicalJoin nodes from the left-child spine. The builder
	// chains joins left-to-right: Join(Join(Scan, R0), R1), so the
	// outermost join wraps the LAST sq.joins entry. We collect them
	// and then match in reverse.
	joins := collectLeftSpineJoins(op)

	sources, ok, err := buildJoinOnScopeSources(sq, md, templateName, analyzer, cteScopes, cteOnScopes)
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}

	// Match collected joins with sq.joins in reverse order.
	for i, j := range joins {
		sqIdx := len(sq.joins) - 1 - i
		if sqIdx < 0 || sqIdx >= len(sq.joins) {
			break
		}
		if err := bindJoinOn(j, sqIdx, sources, analyzer, sq, md, templateName, cteScopes, cteOnScopes, cteProducers); err != nil {
			return err
		}
	}
	attachBoundJoinPredicates(joins, sq, sources)
	return nil
}

// collectLeftSpineJoins returns the LogicalJoin nodes on the left-child spine, outermost first.
func collectLeftSpineJoins(op logical.LogicalOperator) []*logical.LogicalJoin {
	var joins []*logical.LogicalJoin
	for cur := op; cur != nil; {
		j, ok := cur.(*logical.LogicalJoin)
		if !ok {
			ch := cur.Children()
			if len(ch) > 0 {
				cur = ch[0]
				continue
			}
			break
		}
		joins = append(joins, j)
		cur = j.Left
	}
	return joins
}

// joinOnScopeBuilder accumulates the full FROM scope the ON predicates resolve against.
// scopeDropRisk marks scope failures where the query could still PLAN and return
// silently-wrong cross-product rows (see buildJoinOnScopeSources).
type joinOnScopeBuilder struct {
	scope              *semantic.Scope
	analyzer           *semantic.Analyzer
	md                 *recordlayer.RecordMetaData
	cteScopes          map[string]semantic.ScopeSource
	cteOnScopes        map[string]semantic.ScopeSource
	resolvesToTable    tableResolver
	addUnnestSourceRaw func(j joinClause) bool
	scopeDropRisk      bool
}

func (b *joinOnScopeBuilder) addTableSource(tableName, alias, bindingID string, path, namePath []string, source logical.ScanSource) bool {
	cte, isCTE := selectSourceCTEScope(tableName, path, source, b.cteOnScopes, b.cteScopes)
	segments := selectSourceSegments(tableName, path)
	// TEMPLATE-QUALIFIED source (`"S"."LA"` over template S): the visitor path's sq
	// keeps the dotted spelling (normalizeQualifiedSelectSources
	// runs only on the catalog sub-build path), so resolveTable failed
	// and the silent unresolvable-table decline below dropped the ON —
	// but the downstream scan SUCCEEDS after the tree-side demotion, so
	// the "unresolvable table errors precisely downstream" assumption
	// that keeps the decline silent is FALSE for this form: every
	// explicit join with a template-qualified leg silently cross-producted
	// (review-caught by the Q37 pin). Strip the schema segment the same
	// way the normalizer does, keeping a defaulted alias in lockstep; an
	// unaliased qualified source is then named by the whole identifier
	// (namePath), as buildSelectScope's addSource names it.
	if len(segments) == 2 && b.resolvesToTable(segments) {
		if alias == tableName {
			namePath = segments
			alias = segments[1]
		}
		tableName = segments[1]
		segments = segments[1:]
	}
	var tbl semantic.Table
	if isCTE {
		tbl = cte.Table
	} else {
		tbl, _ = b.analyzer.ResolveTable(semantic.FromSegments(segments, true))
	}
	if tbl == nil {
		// A DECLARED CTE whose schema derivation declined (join/unnest
		// body the deriver cannot type) is resolvable-but-unscopable —
		// the same drop-risk class as a JOIN-bodied derived table: the
		// query still PLANS (translation resolves the CTE body), no
		// downstream error fires, and the dropped ON turns the join into
		// a silent cross product. An unresolvable REAL table stays a
		// silent decline (the downstream scan raises the precise
		// UndefinedTable error this generic one must not preempt).
		if isCTE {
			b.scopeDropRisk = true
		}
		return false
	}
	aliasID := semantic.FromNormalized(alias)
	if alias == "" {
		aliasID = semantic.FromNormalized(tableName)
	}
	// The binding correlation: the parser-minted duplicate-leg id when
	// present, else the alias. Duplicate
	// PLAIN aliases REGISTER (per-attribute resolution owns the
	// ambiguity); only a shadowing (unnest) duplicate still errors, and
	// that keeps the drop-risk taxonomy exactly as before for the class
	// AddSource can still reject.
	binding := bindingOrAlias(bindingID, aliasID)
	if b.scope.AddSource(semantic.ScopeSource{
		Table:           tbl,
		Alias:           aliasID,
		NamePath:        namePathIdentifiers(namePath),
		CorrelationName: binding,
	}) != nil {
		b.scopeDropRisk = true // shadowing-duplicate alias: resolvable, unscopable
		return false
	}
	return true
}

// A derived-table JOIN source (`... JOIN (SELECT ...) AS x ON ...`) is NOT a
// real table — register its virtual column schema (derived from the
// subquery body) so the ON predicate referencing `x.col` resolves. Without
// this the scope build aborts, the ON resolver never runs, and the join's
// ON predicate is silently DROPPED → the outer join degrades to a cartesian
// product that still null-pads (a wrong result). Mirrors the lateral-unnest
// leg registration above.
func (b *joinOnScopeBuilder) addDerivedSource(j joinClause) bool {
	src, err := boundDerivedSource(b.md, j.alias, j.bindingID, j.catalogAwareInnerPlan, b.cteScopes)
	if err != nil {
		b.scopeDropRisk = true // join-bodied derived decline: plans, then cross-products
		return false
	}
	if j.bindingID != "" {
		src.CorrelationName = j.bindingID
	}
	if b.scope.AddSource(src) != nil {
		b.scopeDropRisk = true
		return false
	}
	return true
}

func (b *joinOnScopeBuilder) addInlineSource(item antlrgen.ITableSourceItemContext, alias, bindingID string, hidden []string) bool {
	src, ok := parsedInlineValuesScopeSource(item, alias, bindingID, b.md)
	if !ok {
		b.scopeDropRisk = true
		return false
	}
	src.HiddenColumns = hiddenColumnSet(hidden)
	if b.scope.AddSource(src) != nil {
		b.scopeDropRisk = true
		return false
	}
	return true
}

// A shape that RESOLVED as a lateral unnest but cannot be scoped (its
// AS/AT alias collides with an existing source — AddSource duplicate) is
// resolvable-but-unscopable: a drop risk by the same taxonomy (review
// catch: the shared adder closure predates the flag and its dup-alias arm
// escaped it — `FROM t AS x, t.arr AS x JOIN u ON …` silently dropped the
// ON).
func (b *joinOnScopeBuilder) addUnnestSource(j joinClause) bool {
	if !b.addUnnestSourceRaw(j) {
		b.scopeDropRisk = true
		return false
	}
	return true
}

// addSources registers the primary FROM source and every join leg, reporting
// whether the whole scope was built.
func (b *joinOnScopeBuilder) addSources(sq *selectQuery) bool {
	var scopeOK bool
	if sq.inlineValues != nil {
		scopeOK = b.addInlineSource(sq.inlineValues, sq.tableAlias, sq.bindingID, nil)
	} else if sq.derivedQuery != nil {
		// Primary FROM source is a derived table (`FROM (SELECT ...) x JOIN ...`).
		if src, err := boundDerivedSource(b.md, sq.tableAlias, sq.bindingID, sq.catalogAwareInnerPlan, b.cteScopes); err == nil {
			scopeOK = b.scope.AddSource(src) == nil
			if !scopeOK {
				b.scopeDropRisk = true
			}
		} else {
			b.scopeDropRisk = true
		}
	} else if clause := primaryUnnestClause(sq.tableName, sq.tableAlias, sq.tableAliasExplicit, sq.tableAtAlias, sq.sourceSegments, sq.bindingID); primaryIsCorrelatedUnnest(sq.enclosingScope, clause, b.resolvesToTable) {
		scopeOK = b.addUnnestSourceRaw(clause)
	} else {
		scopeOK = b.addTableSource(sq.tableName, sq.tableAlias, sq.bindingID, sq.sourceSegments, sq.tableNamePath, sq.resolvedSource)
	}
	for _, j := range sq.joins {
		if !scopeOK {
			break
		}
		if j.inlineValues != nil {
			scopeOK = b.addInlineSource(j.inlineValues, j.alias, j.bindingID, j.usingHiddenCols)
			continue
		}
		if j.derivedQuery != nil {
			scopeOK = b.addDerivedSource(j)
			continue
		}
		if isLateralUnnestJoin(j, b.resolvesToTable) {
			scopeOK = b.addUnnestSource(j)
			continue
		}
		scopeOK = b.addTableSource(j.tableName, j.alias, j.bindingID, j.segments, j.namePath, j.resolvedSource)
	}
	return scopeOK
}

// buildJoinOnScopeSources builds the full scope for predicate resolution. ok is
// false when no ON predicate can be resolved (err is then the fail-closed error
// for a drop risk, else nil).
func buildJoinOnScopeSources(sq *selectQuery, md *recordlayer.RecordMetaData, templateName string, analyzer *semantic.Analyzer, cteScopes map[string]semantic.ScopeSource, cteOnScopes map[string]semantic.ScopeSource) ([]semantic.ScopeSource, bool, error) {
	// Build the full scope for predicate resolution. A lateral array unnest
	// leg (`FROM T1 INNER JOIN U ON …, T1.ARR AS V`) is NOT a real table —
	// Catalog lookup of T1.ARR fails. Without registering its virtual element/
	// ordinal source, the scope build would abort, the ON resolver would never
	// run, and the EXPLICIT JOIN's ON predicate (`U.ID = T1.ID`) would be silently
	// DROPPED → the T1/U join degrades to a CROSS join (silent-wrong). Register the
	// unnest leg via the SAME shared helpers every other scope builder uses so the
	// ON predicate still resolves against the real-table legs. RFC-142.
	b := &joinOnScopeBuilder{
		scope:       semantic.NewScope(sq.enclosingScope),
		analyzer:    analyzer,
		md:          md,
		cteScopes:   cteScopes,
		cteOnScopes: cteOnScopes,
	}
	b.addUnnestSourceRaw = unnestScopeSourceAdder(b.scope)
	b.resolvesToTable = newUnnestTableResolver(md, templateName)
	// scopeDropRisk marks scope failures where the query could still PLAN and
	// return silently-wrong cross-product rows if we fall through: a
	// resolvable-but-unscopable source (derived-table decline, duplicate
	// alias). An UNRESOLVABLE table (resolveTable nil) is NOT a drop risk —
	// the downstream scan produces its precise UndefinedDatabase/Table error,
	// which the fail-closed check below must not preempt with a generic one.
	if !b.addSources(sq) {
		// FAIL-CLOSED (guards a silent-wrong-rows bug class): the scope could
		// not be built, so no
		// ON predicate can be resolved. When the failure is a DROP RISK — a
		// resolvable-but-unscopable source (JOIN-bodied derived-table
		// decline, duplicate alias) — returning nil here would leave
		// OnPredicate nil and the translator silently degrades the join to a
		// CROSS PRODUCT (it never reads OnText for predicates): the same
		// failure class as the fixed subquery-in-ON bug and this function's
		// own fail-closed backstop below, which this early return used to
		// bypass. ON-less joins (comma cross joins, lateral unnest legs)
		// have nothing to drop, and UNRESOLVABLE-table failures keep the
		// silent decline — the downstream scan raises the precise
		// UndefinedDatabase/Table error this generic one must not preempt.
		if b.scopeDropRisk {
			for _, j := range sq.joins {
				if j.onExpr != nil {
					return nil, false, api.NewErrorf(api.ErrCodeUnsupportedQuery,
						"unsupported FROM shape: cannot resolve the join's sources for its ON clause (e.g. a JOIN-bodied derived table or duplicate unaliased source); dropping the ON condition would return cross-product rows")
				}
			}
		}
		return nil, false, nil
	}
	// The completed scope supplies source descriptors, not visibility. Each
	// ON gets its own immutable left-to-current frame, with the real parent.
	return b.scope.Sources(), true, nil
}

// bindJoinOn resolves one join's ON clause into its OnPredicate.
func bindJoinOn(j *logical.LogicalJoin, sqIdx int, sources []semantic.ScopeSource, analyzer *semantic.Analyzer, sq *selectQuery, md *recordlayer.RecordMetaData, templateName string, cteScopes map[string]semantic.ScopeSource, cteOnScopes map[string]semantic.ScopeSource, cteProducers []logical.CTERegistry) error {
	onScope := semantic.NewScope(sq.enclosingScope)
	unnamed := unnamedBeforeOn(sq.joins, sqIdx)
	for position, source := range sources[:min(len(sources), sqIdx+2)] {
		source.Unnamed = position < unnamed
		if err := onScope.AddSource(source); err != nil {
			return err
		}
	}
	resolver := expr.New(analyzer, onScope)
	if sq.joins[sqIdx].onExpr == nil || j.OnPredicate != nil {
		return nil
	}
	walker, site, on, err := sq.joinOn(sqIdx)
	if err != nil {
		return err
	}
	pred, err := lower.JoinOn(walker, resolver, site, on, lower.OnPaths{
		// EXISTS in a JOIN ON clause (RFC-154 §5, Java parity). For an INNER
		// join this IS EXISTS in WHERE (no null-extension): install a
		// subquery planner so the predicate walk builds the ON predicate's
		// ExistentialValuePredicate, then park the collected EXISTS subqueries
		// on the join for foldInnerOnExistsIntoWhere to move into the WHERE.
		//
		// OUTER joins are deferred (RFC-154 §5.2b): the ON-EXISTS is correlated
		// to the PRESERVED side and gates null-extension, which the semi-join
		// shape cannot express (the existential peel would drop preserved
		// rows whose EXISTS is false instead of null-extending). Reject
		// fail-closed so OUTER EXISTS-in-ON never returns wrong rows.
		Exists: func(walk lower.Walk) (predicates.QueryPredicate, error) {
			if j.Kind != logical.JoinInner {
				return nil, api.NewError(api.ErrCodeUnsupportedQuery,
					"EXISTS in an OUTER JOIN ON clause is not yet supported")
			}
			onPlanner := &existsSubqueryPlanner{
				bindings:     sq.bindings,
				outerScope:   onScope,
				md:           md,
				templateName: templateName,
				outerScopes:  buildOuterScopeSources(sq, md, templateName, cteScopes),
				cteScopes:    cteScopes,
				cteOnScopes:  cteOnScopes,
			}
			if len(cteProducers) > 0 {
				onPlanner.cteProducers = cteProducers[0]
			}
			pred, walkErr := walkSubqueryClause(resolver, onPlanner, walk)
			if walkErr != nil {
				if apiErr := mapPredicateWalkError(walkErr); apiErr != nil {
					return nil, apiErr
				}
				return nil, api.NewErrorf(api.ErrCodeUnsupportedQuery,
					"unsupported EXISTS in JOIN ON clause: %v", walkErr)
			}
			// Parked on the join for the block's last step,
			// foldInnerOnExistsIntoWhere, which moves the markers and the
			// subqueries into the WHERE (on_exists_fold.go): several EXISTS in
			// one ON are several WHERE-EXISTS, exactly as Java has them.
			j.OnExistsSubqueries = onPlanner.subqueries
			return pred, nil
		},
		// A scalar `(SELECT ...)` or `x IN (SELECT ...)` subquery in the ON
		// clause: Go (like Java) does not support correlated scalar subqueries
		// or IN-subqueries anywhere. The ON resolver installs no subquery planner,
		// so the predicate walk would decline with UnsupportedExpressionShapeError and
		// the fail-closed backstop below would surface it — but detect it
		// structurally first to emit a clear, position-specific message (mirroring
		// the EXISTS-in-ON rejection above) rather than leaking the resolver's
		// internal shape string.
		Subquery: func(lower.Walk) (predicates.QueryPredicate, error) {
			return nil, api.NewError(api.ErrCodeUnsupportedQuery,
				"subquery in a JOIN ON clause is not supported")
		},
		Plain: func(walk lower.Walk) (predicates.QueryPredicate, error) {
			pred, walkErr := walk()
			if walkErr != nil {
				// A recognized semantic / shape error (undefined or ambiguous column,
				// unknown source, bad IN list, a structured api.Error from a non-boolean
				// bare ON predicate like `ON a.amount`, RFC-146) is a real user error —
				// surface it with its correct SQLSTATE rather than dropping the ON
				// condition, which the translator silently degrades to a cross join (it
				// ignores OnText once OnPredicate is nil).
				if apiErr := mapPredicateWalkError(walkErr); apiErr != nil {
					return nil, apiErr
				}
				// FAIL-CLOSED: any other resolver failure means we could not build this
				// ON predicate (e.g. an UnsupportedExpressionShapeError from a shape this
				// resolver has no planner for). Dropping it is NEVER safe — it degrades
				// the join to a CROSS PRODUCT (silent wrong rows, the pre-existing bug in
				// TODO.md "Known gaps"). Surface a clean error instead of the historical
				// silent `continue`.
				return nil, api.NewErrorf(api.ErrCodeUnsupportedQuery,
					"unsupported expression in JOIN ON clause: %v", walkErr)
			}
			return pred, nil
		},
	})
	if err != nil {
		return err
	}
	j.OnPredicate = pred
	return nil
}

// attachBoundJoinPredicates records each join's bound ON predicate and the
// bindings visible to it.
func attachBoundJoinPredicates(joins []*logical.LogicalJoin, sq *selectQuery, sources []semantic.ScopeSource) {
	for i, join := range joins {
		pred, _ := join.OnPredicate.(predicates.QueryPredicate)
		origin := &logical.BoundJoinPredicate{Predicate: pred, Exists: append([]logical.ExistsSubquery(nil), join.OnExistsSubqueries...)}
		prefix := len(sq.joins) - i + 1
		for _, source := range sources[:min(len(sources), prefix)] {
			name := source.CorrelationName
			if name == "" {
				name = source.Alias.Name()
			}
			origin.VisibleBindings = append(origin.VisibleBindings, values.NamedCorrelationIdentifier(name))
		}
		join.BoundOn = origin
	}
}
