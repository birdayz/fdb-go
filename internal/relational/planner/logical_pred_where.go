// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// SemanticAnalyzer.java, LogicalOperator.java, CountValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"errors"
	"strings"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/query/lower"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/query/semantic/rlcatalog"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
	recordlayer "fdb.dev/pkg/recordlayer"
)

// buildWherePredicateForTable converts the WHERE of a block over one table
// into a predicates.QueryPredicate using the expr walker, with a
// single-source scope over the table. Returns (nil, false) on
// any shape the walker can't handle, on a catalog lookup miss, or
// when metadata is nil.
//
// The (pred, true) branch is what callers attach to a LogicalFilter;
// the (nil, false) branch is the signal to fall back to the
// canonical source text. Error discrimination is intentionally
// coarse — unsupported shape, catalog miss, nil metadata all land
// in the same (nil, false) bucket — because every error at this
// boundary has the same handling: use text. The one error it returns is the
// planner's own (a clause with no AST node), which is never a shape to decline.
func buildWherePredicateForTable(md *recordlayer.RecordMetaData, sq *selectQuery) (predicates.QueryPredicate, bool, error) {
	if md == nil || sq.tableName == "" || sq.whereCondition() == nil {
		return nil, false, nil
	}
	pred, ok, err := buildTableWherePredicate(md, sq.tableName, sq.tableAlias, sq.sourceSegments, sq.walkWhere)
	return pred, ok, internalWalkError(err)
}

// buildWherePredicateForTableE is buildWherePredicateForTable that also carries
// a structured *api.Error from the predicate walk (e.g. DATATYPE_MISMATCH from a
// bare non-boolean WHERE, RFC-146). The DML (DELETE/UPDATE) paths use it so
// `DELETE FROM t WHERE <non-boolean>` surfaces 42804 — the same SQLSTATE the
// SELECT/ON paths give — instead of swallowing it into a generic DML translation
// error. A non-api walk failure (an unhandled shape that should soft-fall-back
// to the text builder) returns a nil error, preserving existing behaviour.
func buildWherePredicateForTableE(
	md *recordlayer.RecordMetaData,
	tableName, tableAlias string,
	tablePath []string,
	whereExpr antlrgen.IWhereExprContext,
) (predicates.QueryPredicate, bool, error) {
	if md == nil || tableName == "" || whereExpr == nil || whereExpr.Expression() == nil {
		return nil, false, nil
	}
	return buildTableWherePredicate(md, tableName, tableAlias, tablePath, func(r *expr.Resolver) (predicates.QueryPredicate, error) {
		return walkPredicate(r, whereExpr.Expression())
	})
}

// buildTableWherePredicate is the walk of a WHERE, which walk makes, in a
// single-source scope over the named table. The walk's failure comes back mapped
// when it is a recognized one, as buildWherePredicateForTableE returns it.
func buildTableWherePredicate(
	md *recordlayer.RecordMetaData,
	tableName, tableAlias string,
	tablePath []string,
	walk func(*expr.Resolver) (predicates.QueryPredicate, error),
) (predicates.QueryPredicate, bool, error) {
	cat := rlcatalog.Wrap(md)
	analyzer := semantic.NewAnalyzer(cat, false)
	// The table's parse-time segments when the caller has them: a quoted name
	// holding a dot is ONE segment. Without them (legacy callers), split on
	// '.' so a template-qualified "schema.t" reaches FromSegments as
	// ["schema", "t"].
	segments := tablePath
	if segments == nil {
		segments = strings.Split(tableName, ".")
	}
	tbl, err := analyzer.ResolveTable(semantic.FromSegments(segments, true))
	if err != nil {
		return nil, false, nil
	}
	alias := semantic.FromNormalized(tableAlias)
	if tableAlias == "" {
		alias = semantic.FromNormalized(tableName)
	}
	scope := semantic.NewScope(nil)
	if err := scope.AddSource(semantic.ScopeSource{
		Table:           tbl,
		Alias:           alias,
		CorrelationName: alias.Name(),
	}); err != nil {
		return nil, false, nil
	}
	resolver := expr.New(analyzer, scope)
	pred, err := walk(resolver)
	if err != nil {
		// Classify with the shared mapper (the same the SELECT WHERE / JOIN-ON paths
		// use) so a bare semantic failure — undefined column (ColumnNotFoundError →
		// 42703), ambiguous column, bad source — surfaces the specific SQLSTATE the
		// SELECT path gives, plus structured *api.Error (e.g. 42804 DATATYPE_MISMATCH).
		// The DML caller returns it instead of swallowing it into a generic 0AF00 "DML
		// Cascades translation failed". An unclassifiable shape failure (mapped == nil)
		// still soft-falls-back, preserving existing behaviour.
		if mapped := mapPredicateWalkError(err); mapped != nil {
			return nil, false, mapped
		}
		return nil, false, nil
	}
	// The predicate reaches Cascades as walked; constants fold only in the
	// planner, as in Java (RFC-257 WS-E 5.4(a)).
	return pred, true, nil
}

// buildWherePredicate is the selectQuery-shaped adapter over the
// walker. Single-table FROM uses buildWherePredicateForTable;
// JOIN-shape FROM (sq.joins non-empty) builds a multi-source scope
// — one ScopeSource per primary + JOIN. Derived-table FROM routes
// through buildWherePredicateForDerived which synthesises a virtual
// ScopeSource from the inner query's projection schema (basic
// shapes only — see buildDerivedTableSource).
func buildWherePredicate(
	md *recordlayer.RecordMetaData,
	templateName string,
	sq *selectQuery,
) (predicates.QueryPredicate, bool, error) {
	if sq == nil {
		return nil, false, nil
	}
	if selectHasInlineValuesSource(sq) {
		resolver, err := buildSelectScopeChecked(sq, md, templateName, nil)
		if ie := internalWalkError(err); ie != nil {
			return nil, false, ie
		}
		if resolver == nil || sq.whereCondition() == nil {
			return nil, false, nil
		}
		pred, err := sq.walkWhere(resolver)
		if err != nil {
			return nil, false, internalWalkError(err)
		}
		return pred, true, nil
	}
	if sq.derivedQuery != nil {
		return buildWherePredicateForDerived(md, sq)
	}
	if len(sq.joins) == 0 {
		return buildWherePredicateForTable(md, sq)
	}
	return buildWherePredicateForJoins(md, templateName, sq)
}

// buildWherePredicateForDerived handles `FROM (SELECT ...) AS alias`.
// Synthesises a virtual ScopeSource from the inner query's projection
// schema (via buildDerivedTableSource — basic shapes only) and then
// walks the WHERE under that scope.
//
// Anything richer than `(SELECT col1, col2 FROM realtable) AS alias`
// — joins, derived-of-derived, SELECT *, aggregates, computed
// projections — declines and the caller falls back to the text
// builder. Phase 4.0 Type hierarchy port unlocks computed
// projections (the seed has no way to infer the projected
// expression's result type).
func buildWherePredicateForDerived(md *recordlayer.RecordMetaData, sq *selectQuery) (predicates.QueryPredicate, bool, error) {
	if md == nil || sq == nil || sq.tableName == "" || sq.derivedQuery == nil || sq.whereCondition() == nil {
		return nil, false, nil
	}
	src, sourceErr := boundDerivedSource(md, sq.tableName, sq.bindingID, sq.catalogAwareInnerPlan, nil)
	if sourceErr != nil {
		return nil, false, nil
	}
	cat := rlcatalog.Wrap(md)
	analyzer := semantic.NewAnalyzer(cat, false)
	scope := semantic.NewScope(sq.enclosingScope)
	if err := scope.AddSource(src); err != nil {
		return nil, false, nil
	}
	resolver := expr.New(analyzer, scope)
	pred, err := sq.walkWhere(resolver)
	if err != nil {
		return nil, false, internalWalkError(err)
	}
	return pred, true, nil
}

// whereFaultFirst is Java's clause order on a failed SELECT build: the WHERE
// is resolved before the select list, so when the build failed and the WHERE
// alone fails to resolve, the WHERE's fault is the one reported. A WHERE with
// a subquery is not re-walked (its subqueries need the clause's planner); a
// WHERE that resolves leaves err as it is. A join's ON is resolved with the
// FROM, before the WHERE, so an ON's fault comes first. When both faults are 42703 on one column (a
// select list and a WHERE naming d.cc), err's qualified rendering is kept.
func whereFaultFirst(resolver *expr.Resolver, sq *selectQuery, err error) error {
	if err == nil || resolver == nil || sq == nil {
		return err
	}
	// The FROM, its ONs included, resolves first, in join order. A USING
	// join's synthesized ON is checked by its own pre-pass.
	for i, j := range sq.joins {
		if j.onExpr == nil || len(j.usingColTexts) != 0 {
			continue
		}
		if onErr := onClauseFault(resolver, sq, i, err); onErr != nil {
			return onErr
		}
	}
	if sq.whereCondition() == nil {
		return err
	}
	if whereErr := whereClauseFault(resolver, sq, err); whereErr != nil {
		return whereErr
	}
	return err
}

// whereClauseFault is onClauseFault for the WHERE of sq, walked over its AST. A
// condition with a subquery is not walked: it needs the clause's planner. An EXISTS
// is walked with none, and fails.
func whereClauseFault(resolver *expr.Resolver, sq *selectQuery, err error) error {
	walker, key, lookupErr := sq.whereKey()
	if lookupErr != nil {
		return lookupErr
	}
	// skip deliberately means "no fault from this clause", not "walked and passed".
	skip := func(lower.Walk) (predicates.QueryPredicate, error) { return nil, nil }
	_, walkErr := lower.WhereBy(walker, resolver, key, lower.WherePaths{
		Plain:    func(walk lower.Walk) (predicates.QueryPredicate, error) { return walk() },
		Subquery: skip,
	})
	return faultOf(walkErr, err)
}

// onClauseFault is clauseFault for the ON of sq.joins[i], walked over its AST. A
// condition with an EXISTS is walked too, as its own walk with no subquery
// planner fails, unless it holds a subquery as well.
func onClauseFault(resolver *expr.Resolver, sq *selectQuery, i int, err error) error {
	walker, site, on, lookupErr := sq.joinOn(i)
	if lookupErr != nil {
		return lookupErr
	}
	// skip deliberately means "no fault from this clause", not "walked and passed".
	skip := func(lower.Walk) (predicates.QueryPredicate, error) { return nil, nil }
	_, walkErr := lower.JoinOn(walker, resolver, site, on, lower.OnPaths{
		Plain:    func(walk lower.Walk) (predicates.QueryPredicate, error) { return walk() },
		Subquery: skip,
		Exists: func(walk lower.Walk) (predicates.QueryPredicate, error) {
			if expr.ContainsSubqueryAtomAST(on) {
				return nil, nil
			}
			return walk()
		},
	})
	return faultOf(walkErr, err)
}

// faultOf is the fault a clause's failed walk reports, or nil when the walk did
// not fail with a fault of the clause. err is the build's own failure.
func faultOf(walkErr, err error) error {
	if walkErr == nil {
		return nil
	}
	whereErr := mapPredicateWalkError(walkErr)
	if whereErr == nil && !errors.As(walkErr, &whereErr) {
		return nil
	}
	var buildErr *api.Error
	if errors.As(err, &buildErr) && buildErr.Code == api.ErrCodeUndefinedColumn && whereErr.Code == api.ErrCodeUndefinedColumn {
		var missing *semantic.ColumnNotFoundError
		if errors.As(walkErr, &missing) && strings.HasSuffix(unicode15.ToUpperString(buildErr.Message),
			unicode15.ToUpperString("."+missing.Id.Name())) {
			return err
		}
	}
	return whereErr
}

// mapPredicateWalkError converts a predicate walk failure into the
// SQLSTATE-classified *api.Error it should surface as, or nil when the error is
// not one of the recognized semantic / IN-shape errors (the caller then decides
// whether to fall back to a text predicate or fail closed). Shared by the
// WHERE-clause and JOIN-ON resolution paths so both classify column, ambiguity,
// source, and IN-shape failures identically — and a structured *api.Error from a
// nested subquery build surfaces verbatim.
//
// A bare ColumnNotFoundError maps to ErrCodeUndefinedColumn so a WHERE-clause
// correlated subquery's BuildExists can fall back to buildCorrelatedExists with
// its richer outer scope (RFC-141/RFC-142); in the JOIN-ON path the same mapping
// is simply the correct 42703 for an ON column that does not exist.
func mapPredicateWalkError(walkErr error) *api.Error {
	var tableNotFound *semantic.TableNotFoundError
	if errors.As(walkErr, &tableNotFound) {
		return api.WrapErrorf(walkErr, api.ErrCodeUndefinedTable, "Unknown table %s", tableNotFound.Name.Name())
	}
	var ambigErr *semantic.AmbiguousColumnError
	if errors.As(walkErr, &ambigErr) {
		// Java's exact SemanticAnalyzer text, from the reference as written.
		return api.NewErrorf(api.ErrCodeAmbiguousColumn, "Ambiguous reference %s", ambigErr.Reference())
	}
	var inListNull *expr.InListNullError
	if errors.As(walkErr, &inListNull) {
		return api.NewError(api.ErrCodeWrongObjectType, "NULL values are not allowed in the IN list")
	}
	var nonStructStar *expr.NonStructStarError
	if errors.As(walkErr, &nonStructStar) {
		return api.NewError(api.ErrCodeInvalidColumnReference, nonStructStar.Error())
	}
	var srcNotFound *semantic.SourceNotFoundError
	if errors.As(walkErr, &srcNotFound) {
		return unknownSourceError(srcNotFound)
	}
	var colNotFound *semantic.ColumnNotFoundError
	if errors.As(walkErr, &colNotFound) {
		return api.NewErrorf(api.ErrCodeUndefinedColumn, "Attempting to query non existing column %s", colNotFound.Reference())
	}
	var shadowErr *semantic.CorrelatedShadowError
	if errors.As(walkErr, &shadowErr) {
		// A correlated reference shadowed by a same-named FROM source that lacks the
		// column is a RESOLUTION failure (undefined column in the bound scope) →
		// 42703, recognized by type BEFORE the CorrelatedExistsError fallback.
		return api.NewError(api.ErrCodeUndefinedColumn, shadowErr.Error())
	}
	var inColRef *expr.InColumnRefError
	if errors.As(walkErr, &inColRef) {
		return api.NewError(api.ErrCodeUnsupportedOperation, inColRef.Error())
	}
	var enumErr *values.InvalidEnumValueError
	if errors.As(walkErr, &enumErr) {
		// Java ExceptionUtil leaves INVALID_ENUM_VALUE in INTERNAL_ERROR.
		return api.WrapStatedError(api.ErrCodeInternalError, enumErr.Error(), walkErr)
	}
	var uuidErr *values.InvalidUUIDValueError
	if errors.As(walkErr, &uuidErr) {
		// And INVALID_UUID_VALUE.
		return api.WrapStatedError(api.ErrCodeInternalError, uuidErr.Error(), walkErr)
	}
	var binErr *expr.InvalidBinaryLiteralError
	if errors.As(walkErr, &binErr) {
		return api.NewError(api.ErrCodeInvalidBinaryRepresentation, binErr.Error())
	}
	// A nested planner may deliberately carry the more specific
	// UnsupportedQuery (0AF00) classification through a correlation wrapper.
	// Preserve it before the generic CorrelatedExistsError fallback maps
	// message-only unsupported shapes to UnsupportedOperation (0A000).
	var carriedAPI *api.Error
	if errors.As(walkErr, &carriedAPI) && carriedAPI.Code == api.ErrCodeUnsupportedQuery {
		return carriedAPI
	}
	var corrExistsErr *CorrelatedExistsError
	if errors.As(walkErr, &corrExistsErr) {
		// Every GENUINE semantic resolution error (Ambiguous / ColumnNotFound /
		// SourceNotFound / …) is mapped to 42703/42702 ABOVE via the cause chain.
		// A CorrelatedExistsError reaching HERE therefore wraps NO recognized
		// resolution error — it is a deliberate unsupported-shape decline (a
		// Message-only rejection, an Unsupported=true decline, or one wrapping a
		// NON-semantic unsupported cause like COUNT(DISTINCT …)) → 0A000. Classifying
		// by the recognized-cause TYPE (not the Unsupported flag or a Cause==nil
		// heuristic) is what keeps every path's SQLSTATE consistent.
		return api.NewError(api.ErrCodeUnsupportedOperation, corrExistsErr.Error())
	}
	var apiErr *api.Error
	if errors.As(walkErr, &apiErr) {
		return apiErr
	}
	return nil
}

// buildWherePredicateFromCTEScope builds a predicate using a CTE-derived
// ScopeSource. Used when the main query's FROM references a CTE — the
// CTE's column schema was derived from its body's SELECT projection and
// the underlying table's metadata.
func buildWherePredicateFromCTEScope(
	src semantic.ScopeSource,
	tableAlias string,
	sq *selectQuery,
	md *recordlayer.RecordMetaData,
) (predicates.QueryPredicate, bool, error) {
	if sq.whereCondition() == nil || md == nil {
		return nil, false, nil
	}
	cat := rlcatalog.Wrap(md)
	analyzer := semantic.NewAnalyzer(cat, false)
	scope := semantic.NewScope(nil)
	if tableAlias != "" {
		src = cteSourceAs(src, semantic.FromNormalized(tableAlias), tableAlias)
	}
	if err := scope.AddSource(src); err != nil {
		return nil, false, nil
	}
	resolver := expr.New(analyzer, scope)
	pred, err := sq.walkWhere(resolver)
	if err != nil {
		return nil, false, internalWalkError(err)
	}
	return pred, true, nil
}

// splitNonExistsPredicatesFromWalked extracts conjuncts without existential
// consumers. A disjunction containing EXISTS cannot be split.
func splitNonExistsPredicatesFromWalked(p predicates.QueryPredicate) predicates.QueryPredicate {
	if p == nil {
		return nil
	}
	if _, ok := predicates.IsExistentialPredicate(p); ok {
		return nil
	}
	if _, ok := predicates.IsNotExistentialPredicate(p); ok {
		return nil
	}
	if and, ok := p.(*predicates.AndPredicate); ok {
		var nonExists []predicates.QueryPredicate
		for _, sub := range and.SubPredicates {
			if ne := splitNonExistsPredicatesFromWalked(sub); ne != nil {
				nonExists = append(nonExists, ne)
			}
		}
		if len(nonExists) == 1 {
			return nonExists[0]
		}
		if len(nonExists) > 1 {
			return predicates.NewAnd(nonExists...)
		}
		return nil
	}
	if predicates.ContainsExistentialPredicate(p) {
		return nil
	}
	return p
}

// stripNonExistsPredicates retains whole conjuncts containing existential
// consumers, preserving their OR siblings.
func stripNonExistsPredicates(p predicates.QueryPredicate) predicates.QueryPredicate {
	if p == nil {
		return nil
	}
	if _, ok := predicates.IsExistentialPredicate(p); ok {
		return p
	}
	if _, ok := predicates.IsNotExistentialPredicate(p); ok {
		return p
	}
	if and, ok := p.(*predicates.AndPredicate); ok {
		var existsPreds []predicates.QueryPredicate
		for _, sub := range and.SubPredicates {
			if ep := stripNonExistsPredicates(sub); ep != nil {
				existsPreds = append(existsPreds, ep)
			}
		}
		if len(existsPreds) == 1 {
			return existsPreds[0]
		}
		if len(existsPreds) > 1 {
			return predicates.NewAnd(existsPreds...)
		}
	}
	if predicates.ContainsExistentialPredicate(p) {
		return p
	}
	return nil
}

// upgradeFirstFilterExistsSubqueries walks the single-child chain from op and,
// at the first LogicalFilter, attaches the EXISTS subquery plans. Returns true
// when a Filter was found.
func upgradeFirstFilterExistsSubqueries(op logical.LogicalOperator, subqueries []logical.ExistsSubquery) bool {
	for cur := op; cur != nil; {
		if f, ok := cur.(*logical.LogicalFilter); ok {
			f.ExistsSubqueries = subqueries
			return true
		}
		ch := cur.Children()
		if len(ch) != 1 {
			return false
		}
		cur = ch[0]
	}
	return false
}

// projectionHasExistsValue reports whether the LogicalProject on op's unary
// spine carries a projected ExistsValue (RFC-141 Phase 2). Walks the projected
// Value trees TYPED — no GetText / text matching — so `NOT EXISTS` (NotValue
// over ExistsValue), CASE branches, etc. are all detected structurally.
func projectionHasExistsValue(op logical.LogicalOperator) bool {
	proj := findProjection(op)
	if proj == nil {
		return false
	}
	for _, v := range proj.ProjectedValues {
		if v == nil {
			continue
		}
		found := false
		values.WalkValue(v, func(node values.Value) bool {
			if _, ok := node.(*values.ExistsValue); ok {
				found = true
				return false
			}
			return true
		})
		if found {
			return true
		}
	}
	return false
}

// attachOrSynthesizeExistsFilter attaches the projected-EXISTS subqueries to
// the first LogicalFilter on op's unary spine; if there is none (a projected
// EXISTS with no WHERE builds no filter), it synthesizes a LogicalFilter (nil
// predicate) directly above the base LogicalScan to hold them — the same
// position a WHERE filter occupies — so the translator attaches the existential
// quantifier and builds the FlatMap. Returns the (possibly new) plan root.
func attachOrSynthesizeExistsFilter(op logical.LogicalOperator, subqueries []logical.ExistsSubquery) logical.LogicalOperator {
	if upgradeFirstFilterExistsSubqueries(op, subqueries) {
		return op
	}
	if _, isScan := op.(*logical.LogicalScan); isScan {
		f := logical.NewFilterWithPredicate(op, nil, "")
		f.ExistsSubqueries = subqueries
		return f
	}
	// Walk the unary spine to the deepest unary operator and synthesize the
	// existential filter as its child — directly above the scan OR the join.
	// The filter MUST land UNDER the projection (between the last unary op and
	// the leaf/join), never above it: a filter above the projection runs the
	// projection — and its projected ExistsValue — BEFORE the FlatMap, where the
	// existential binding is dead (the join-from leak). With the filter
	// below the projection, translateProject's findExistsFilterUnderUnaryChain
	// reaches the existential filter and folds the projection into the
	// existential SelectExpression's result value (RFC-141), handling a JOIN
	// input via buildExistentialSelect's join flatten.
	for cur := op; cur != nil; {
		child, ok := unaryInput(cur)
		if !ok {
			// op itself is non-unary (e.g. a bare LogicalJoin with no project).
			// Wrap it directly; there is no projection above to displace.
			f := logical.NewFilterWithPredicate(op, nil, "")
			f.ExistsSubqueries = subqueries
			return f
		}
		// child is the deepest unary's input when it is a scan OR a join (any
		// non-unary). Either way the synthesized filter must sit on top of that
		// child, below cur, so the spine becomes ...cur -> Filter(child).
		if _, childUnary := unaryInput(child); !childUnary {
			f := logical.NewFilterWithPredicate(child, nil, "")
			f.ExistsSubqueries = subqueries
			setUnaryInput(cur, f)
			return op
		}
		cur = child
	}
	return op
}

// upgradeFirstFilterScalarSubqueries walks the single-child chain
// from op and, at the first LogicalFilter, attaches the scalar
// subquery plans. Returns true when a Filter was found.
func upgradeFirstFilterScalarSubqueries(op logical.LogicalOperator, subqueries []logical.ScalarSubquery) bool {
	for cur := op; cur != nil; {
		if f, ok := cur.(*logical.LogicalFilter); ok {
			f.ScalarSubqueries = subqueries
			return true
		}
		ch := cur.Children()
		if len(ch) != 1 {
			return false
		}
		cur = ch[0]
	}
	return false
}

// upgradeFirstFilterCorrelatedScalarSubqueries attaches correlated scalar
// plans to the WHERE filter that owns their ScalarSubqueryValue references.
// Unlike uncorrelated scalars these plans are not pre-evaluated: the Cascades
// translator materializes each scalar per outer row through the strict
// LEFT-scalar join lowering.
func upgradeFirstFilterCorrelatedScalarSubqueries(op logical.LogicalOperator, subqueries []logical.CorrelatedScalarSubquery) bool {
	for cur := op; cur != nil; {
		if f, ok := cur.(*logical.LogicalFilter); ok {
			f.CorrelatedScalarSubqueries = subqueries
			return true
		}
		ch := cur.Children()
		if len(ch) != 1 {
			return false
		}
		cur = ch[0]
	}
	return false
}

// upgradeFirstFilter walks the single-child chain from op and, at
// the first LogicalFilter, sets Predicate. Stops at the first
// non-unary node. Returns true when a Filter was found and upgraded.
func upgradeFirstFilter(op logical.LogicalOperator, pred predicates.QueryPredicate) bool {
	for cur := op; cur != nil; {
		if f, ok := cur.(*logical.LogicalFilter); ok {
			f.Predicate = pred
			return true
		}
		ch := cur.Children()
		if len(ch) != 1 {
			return false
		}
		cur = ch[0]
	}
	return false
}

// installFirstWherePredicate is the checked form of upgradeFirstFilter for
// WHERE-bearing production builders. Those builders create a LogicalFilter
// before adding unary SELECT shells; if that structural invariant ever drifts,
// fail closed with a typed SQL error instead of returning a logical tree whose
// text-only filter cannot be translated.
func installFirstWherePredicate(op logical.LogicalOperator, pred predicates.QueryPredicate) error {
	if pred == nil {
		return api.NewError(api.ErrCodeUnsupportedQuery,
			"WHERE predicate could not be constructed")
	}
	if !upgradeFirstFilter(op, pred) {
		return api.NewError(api.ErrCodeUnsupportedQuery,
			"WHERE predicate could not be installed on the logical plan")
	}
	return nil
}
