// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// SemanticAnalyzer.java, DdlVisitor.java, LogicalOperator.java, and others),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"errors"
	"strconv"
	"strings"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
)

// visitSelectGroupBy builds the aggregate/GROUP BY/HAVING shell around
// the current operator using the selectClassification from
// classifySelectElements.
//
// Returns the wrapped operator and a stripPrefix (non-empty for derived
// table queries where column names need prefix stripping).
func (v *PlanVisitor) visitSelectGroupBy(op logical.LogicalOperator, cls *selectClassification, fs *fromSource) (logical.LogicalOperator, string, error) {
	if cls == nil {
		return op, "", nil
	}

	// Determine strip prefix for derived tables and table aliases.
	stripPrefix := ""
	if fs != nil && fs.derivedQuery != nil {
		stripPrefix = unicode15.ToUpperString(fs.tableName) + "."
	}
	aliasPrefix := ""
	if fs != nil && fs.tableAlias != "" && len(fs.joins) == 0 {
		aliasPrefix = unicode15.ToUpperString(fs.tableAlias) + "."
	}

	strip := func(s string) string {
		upper := unicode15.ToUpperString(s)
		if stripPrefix != "" && strings.HasPrefix(upper, stripPrefix) {
			return s[len(stripPrefix):]
		}
		if aliasPrefix != "" && strings.HasPrefix(upper, aliasPrefix) {
			return s[len(aliasPrefix):]
		}
		return s
	}

	// Three aggregate shapes collapse here:
	//   - Bare COUNT(*): no group keys, single COUNT(*) aggregate.
	//   - GROUP BY without aggregates: just the group keys.
	//   - Mixed: aggCols carries both group-col and agg-function entries.
	if !cls.countStar && len(cls.aggCols) == 0 && len(cls.groupBy) == 0 {
		return op, stripPrefix, nil
	}

	keys := logicalGroupKeys(cls.groupBy)
	for i := range keys {
		stripped := strip(keys[i].Display)
		if stripped != keys[i].Display {
			keys[i] = stripGroupKeyLeadingSegments(keys[i], stripped)
		}
	}
	// DUPLICATE GROUPING EXPRESSIONS reject 42702 (Java: the grouping
	// value is pulled up over the GroupByExpression's result when the
	// output is rebound — LogicalOperator.generateGroupBy,
	// LogicalOperator.java:454 — and a grouping value containing the same
	// expression twice maps it to TWO output columns, failing
	// Expressions.pullUp's one-column assertion with AMBIGUOUS_COLUMN,
	// Expressions.java:112). The identity is the RESOLVED VALUE, which is
	// why `GROUP BY category, T_G1.category` rejects too — the strip()
	// above has already folded a single-source qualifier away, so column
	// keys compare by the same post-strip identity the slot-matching loop
	// uses (buildAggregateOutputSlots). EXPRESSION keys resolve with the
	// walk that builds them (value context, Java's visitGroupByItem) and
	// compare by value; one that does not resolve fails on its own error
	// in upgradeAggregateOperands. A scope that cannot be built has so far
	// meant an unresolvable FROM, which fails on its own. Measured live
	// (DuplicateGroupByJavaProbe): Java 42702s every duplicate shape
	// BEFORE planning; the check therefore sits at aggregate BUILD time,
	// not in the planner.
	if err := v.rejectDuplicateGroupKeys(cls, fs, keys); err != nil {
		return nil, "", err
	}
	if fs != nil && fs.enclosingScope != nil {
		sq := selectQueryFromClassification(cls, fs)
		if resolver := buildSelectScope(sq, v.md, v.templateName, v.cteScopes); resolver != nil {
			if err := correlatedStarColumnsToExpressions(cls.aggCols, outerColumnSegsFilter(sq, resolver)); err != nil {
				return nil, "", err
			}
		}
	}
	aggOp, outputAggCols := newAggregateOperator(op, cls, fs, keys, strip)
	op = aggOp

	// Every SQL aggregate has one public output boundary. It is deliberately
	// deferred until after ORDER BY so hidden sort/HAVING accumulators remain
	// available on the canonical [keys..., calls...] row.
	if proj, antlr, slotCols := buildPostAggregateProjection(op, outputAggCols, strip); proj != nil {
		cls.postAggSlotCols = slotCols
		cls.postSortStripProj = append([]string(nil), proj.Projections...)
		cls.postSortStripAliases = append([]string(nil), proj.Aliases...)
		cls.postSortAggregateOutputOrdinals = append([]int(nil), proj.AggregateOutputOrdinals...)
		cls.postSortIsComputed = append([]bool(nil), proj.IsComputed...)
		cls.postSortSQLNames = append([]string(nil), proj.SQLNames...)
		cls.postAggExprs = antlr
	}

	return op, stripPrefix, nil
}

// rejectDuplicateGroupKeys rejects duplicate grouping expressions with 42702.
func (v *PlanVisitor) rejectDuplicateGroupKeys(cls *selectClassification, fs *fromSource, keys []logical.GroupKey) error {
	exprKeyVals := make([]values.Value, len(cls.groupBy))
	if exprKeyCount := func() (n int) {
		for _, k := range cls.groupBy {
			if k.bare == "" && k.expr != nil {
				n++
			}
		}
		return n
	}(); exprKeyCount > 1 {
		if resolver := buildSelectScope(selectQueryFromClassification(cls, fs), v.md, v.templateName, v.cteScopes); resolver != nil {
			for i, k := range cls.groupBy {
				if k.bare != "" || k.expr == nil {
					continue
				}
				if val, walkErr := resolver.WalkExpressionForProjection(k.expr); walkErr == nil {
					// The comparison below reads the keys' literals and
					// parameters, so the plan holds only for these values.
					expr.PinConstants(val)
					exprKeyVals[i] = val
				}
			}
		}
	}
	for i := range keys {
		for j := i + 1; j < len(keys); j++ {
			same := groupKeysEquivalent(keys[i], keys[j])
			if exprKeyVals[i] != nil && exprKeyVals[j] != nil {
				// Both walks resolved in the SAME scope, so leaf
				// correlations already agree — the identity alias map.
				same = values.SemanticEqualsUnderAliasMap(exprKeyVals[i], exprKeyVals[j], nil)
			}
			if same {
				return api.NewErrorf(api.ErrCodeAmbiguousColumn,
					"Ambiguous columns for %s", keys[j].Display)
			}
		}
	}
	return nil
}

// newAggregateOperator wraps op in the canonical [keys..., calls...] aggregate
// and returns it with the visible output columns.
func newAggregateOperator(op logical.LogicalOperator, cls *selectClassification, fs *fromSource, keys []logical.GroupKey, strip func(string) string) (*logical.LogicalAggregate, []aggSelectCol) {
	aggCalls, aggProvenance, hasDistinct := logicalAggregateCalls(cls.aggCols, cls.countStar, strip)
	outputAggCols := visibleAggregateOutputColumns(cls.aggCols, cls.countStar, cls.countStarAlias)
	// Every aggregate's internal ABI is canonical and alias-free:
	// [group keys..., aggregate calls...]. SQL aliases belong exclusively to
	// the final visible Project. Besides preventing key/alias collisions, this
	// keeps memo identity honest because AggregateSpec aliases are not part of
	// GroupByExpression equality/hash.
	aggAliases := make([]string, len(aggCalls))
	aggOp := logical.NewAggregate(op, keys, aggCalls, aggAliases, cls.havingExpr != nil)
	aggOp.OuterCorrelations = aggregateOuterCorrelations(fs.enclosingScope, op)
	aggOp.CallProvenance = aggProvenance
	aggOp.HasCallProvenance = true
	aggOp.CallProvenanceCols = len(cls.aggCols)
	aggOp.HasDistinctAggregate = hasDistinct
	aggOp.OutputSlots = buildAggregateOutputSlots(keys, outputAggCols, strip)
	return aggOp, outputAggCols
}

// groupKeysEquivalent compares already-bound keys by source value. Keys not
// yet bound retain their structured (qualified, qualifier, bare) comparison
// until the semantic construction-time check. Equal output labels alone cannot
// collapse two bound sources. Duplicate grouping values raise Java's 42702
// (Expressions.pullUp's ambiguity assertion). Unbound expression keys are
// handled by the caller, never guessed from their display strings here.
func groupKeysEquivalent(a, b logical.GroupKey) bool {
	if a.Value != nil && b.Value != nil {
		return groupKeysPullUpEqual(a.Value, b.Value)
	}
	if a.Bare != "" && b.Bare != "" {
		return a.Qualified == b.Qualified &&
			unicode15.EqualFold(a.Bare, b.Bare) &&
			(!a.Qualified || unicode15.EqualFold(a.Qualifier, b.Qualifier))
	}
	return false
}

// visitOrderBy builds the LogicalSort operator by reading ORDER BY
// expressions directly from the ANTLR parse tree. Handles positional
// references (ORDER BY 1), plain column names, aggregate function
// references, expression ORDER BY, direction (ASC/DESC), NULLS
// FIRST/LAST, and duplicate detection.
//
// selectCols/selectAliases are the pre-aggregate-classification
// column names from the SELECT list, used for positional reference
// resolution. aggCols is the aggregate classification from
// classifySelectElements, used as a fallback when the SELECT list
// was reclassified (projCols nil, aggCols non-nil).
func (v *PlanVisitor) visitOrderBy(op logical.LogicalOperator, simpleTable *antlrgen.SimpleTableContext, selectCols, selectAliases []string, aggCols []aggSelectCol, stripPrefix string, groupBy []string, groupByAliases map[string]int, deferredStripProj, deferredStripAliases []string, deferredOutputOrdinals []int) logical.LogicalOperator {
	orderByCtx := simpleTable.OrderByClause()
	if orderByCtx == nil {
		return op
	}
	sc := orderBySortContext{
		selectCols:             selectCols,
		selectAliases:          selectAliases,
		aggCols:                aggCols,
		stripPrefix:            stripPrefix,
		groupBy:                groupBy,
		groupByAliases:         groupByAliases,
		deferredStripProj:      deferredStripProj,
		deferredStripAliases:   deferredStripAliases,
		deferredOutputOrdinals: deferredOutputOrdinals,
	}

	obExprs := orderByCtx.AllOrderByExpression()
	if len(obExprs) == 0 {
		return op
	}

	// Preserve every key: duplicate-name validation follows semantic resolution,
	// and rebasing a label does not merge its source identity.
	keys := make([]logical.SortKey, 0, len(obExprs))

	for _, obExpr := range obExprs {
		key, ok := sc.sortKey(obExpr)
		if !ok {
			break
		}
		keys = append(keys, key)
	}

	if len(keys) == 0 {
		return op
	}
	return logical.NewSort(op, keys)
}

// orderBySortContext carries the SELECT-list and aggregate state ORDER BY keys
// are resolved against.
type orderBySortContext struct {
	selectCols, selectAliases []string
	aggCols                   []aggSelectCol
	stripPrefix               string
	groupBy                   []string
	groupByAliases            map[string]int
	deferredStripProj         []string
	deferredStripAliases      []string
	deferredOutputOrdinals    []int
}

func (c orderBySortContext) strip(s string) string {
	if c.stripPrefix != "" && strings.HasPrefix(unicode15.ToUpperString(s), c.stripPrefix) {
		return s[len(c.stripPrefix):]
	}
	return s
}

// resolveGroupByAlias rewrites a GROUP BY alias to the underlying
// column name. Returns the resolved name and true when the alias
// matched; otherwise returns the original name and false.
func (c orderBySortContext) resolveGroupByAlias(name string) (string, bool) {
	if c.groupByAliases == nil {
		return name, false
	}
	idx, ok := c.groupByAliases[unicode15.ToUpperString(name)]
	if !ok || idx >= len(c.groupBy) {
		return name, false
	}
	return c.groupBy[idx], true
}

// sortKey builds the sort key of one ORDER BY item; ok is false when the
// positional resolution failed and the keys built so far are all there is.
func (c orderBySortContext) sortKey(obExpr antlrgen.IOrderByExpressionContext) (logical.SortKey, bool) {
	ascending := true
	var nullsFirst *bool
	if oc := obExpr.OrderClause(); oc != nil {
		if oc.DESC() != nil {
			ascending = false
		}
		if oc.NULLS() != nil {
			f := oc.FIRST() != nil
			nullsFirst = &f
		}
	}

	dir := logical.SortAsc
	if !ascending {
		dir = logical.SortDesc
	}
	nf := ascending // default: ASC → NULLS FIRST, DESC → NULLS LAST
	if nullsFirst != nil {
		nf = *nullsFirst
	}

	// Handle positional references `ORDER BY N`.
	posName, pos, isPos, posErr := resolveSelectListPosition("ORDER BY", obExpr.Expression(), c.selectCols, c.selectAliases, c.aggCols, false)
	if posErr != nil {
		// Error during positional resolution — this was already
		// validated by classifySelectElements, so this shouldn't
		// happen. Build what we have so far.
		return logical.SortKey{}, false
	}
	if isPos {
		return c.positionalSortKey(posName, pos, dir, nf), true
	}

	// Prefer plain column / aggregate lookup.
	colName, nameErr := columnNameFromExpr(obExpr.Expression(), "ORDER BY expression")
	if nameErr == nil {
		return c.columnSortKey(obExpr, colName, dir, nf), true
	}
	// Expression ORDER BY — use canonical text to get
	// proper spacing (GetText concatenates without whitespace).
	return logical.SortKey{Expr: canonicalTextOf(obExpr.Expression()), Dir: dir, NullsFirst: nf}, true
}

func (c orderBySortContext) positionalSortKey(posName string, pos int, dir logical.SortDir, nf bool) logical.SortKey {
	// Pos carries the SELECT-list position: a positional key IS an
	// output ordinal by SQL definition, so the translator bakes it
	// directly to the projection's output slot. Under a DEFERRED
	// strip the sort input is the aggregate's INTERNAL layout whose
	// slots differ from the visible ones. Retain the selected output
	// position and its native aggregate ordinal through rebasing.
	if len(c.deferredStripProj) > 0 && pos >= 1 && pos <= len(c.deferredStripProj) {
		sk := logical.SortKey{Expr: c.deferredStripProj[pos-1], Dir: dir, NullsFirst: nf, Pos: pos}
		if pos <= len(c.deferredOutputOrdinals) && c.deferredOutputOrdinals[pos-1] >= 0 {
			sk.AggregateOutputOrdinal = c.deferredOutputOrdinals[pos-1]
			sk.HasAggregateOutputOrdinal = true
		}
		return sk
	}
	// The positional name is ALIAS-preferred but this sort sits
	// BELOW the final projection, where the alias does not exist
	// and may collide with a same-named SOURCE column. Rebase to
	// the item's UNDERLYING text (selectCols) as the no-catalog
	// fallback. Pos is pure INFORMATION (the ordinal into THIS
	// select's list): upgradeSortKeyValues resolves it into the
	// OUTER projection's typed item Value (clearing Pos), and the
	// translator bakes a surviving Pos only into a select-list-
	// carrying input (aggregate reshaping projection or union).
	expr := c.strip(posName)
	if pos >= 1 && pos <= len(c.selectCols) && c.selectCols[pos-1] != "" {
		expr = c.strip(c.selectCols[pos-1])
	}
	return logical.SortKey{Expr: expr, Dir: dir, NullsFirst: nf, Pos: pos}
}

func (c orderBySortContext) columnSortKey(obExpr antlrgen.IOrderByExpressionContext, colName string, dir logical.SortDir, nf bool) logical.SortKey {
	bareRef := exprIsBareColumnRef(obExpr.Expression())
	kb, kq, kqf, ksegs := splitColumnRef(obExpr.Expression())
	origColName := colName
	outputPos := 0
	if len(c.deferredStripProj) > 0 {
		outputPos, _ = selectOutputAliasPosition(obExpr.Expression(), c.deferredStripAliases)
		if outputPos > 0 && outputPos <= len(c.deferredStripProj) {
			colName = c.deferredStripProj[outputPos-1]
		}
	}
	// Resolve GROUP BY alias (`ORDER BY z` where `GROUP BY
	// x.col1 AS z`) to the underlying column before building
	// the sort key, so the Cascades planner sees a field that
	// actually exists in the aggregate output schema.
	// An output alias already owns its rebased expression. Only an
	// unresolved authored bare name can name an ephemeral GROUP alias.
	if bareRef && outputPos == 0 {
		if resolved, ok := c.resolveGroupByAlias(colName); ok {
			colName = resolved
		}
	}
	// The selected output slot survives rebasing. Its rendered name is
	// diagnostic, not another alias to resolve in a subsequent pass.
	sk := logical.SortKey{Expr: c.strip(colName), Dir: dir, NullsFirst: nf, Pos: outputPos, BareRef: bareRef, Bare: kb, Qualifier: kq, Qualified: kqf, Segs: ksegs}
	if outputPos > 0 && outputPos <= len(c.deferredOutputOrdinals) && c.deferredOutputOrdinals[outputPos-1] >= 0 {
		sk.AggregateOutputOrdinal = c.deferredOutputOrdinals[outputPos-1]
		sk.HasAggregateOutputOrdinal = true
	}
	if kb != "" && (colName != origColName || sk.Expr != colName) {
		// A COLUMN key rebased/alias-resolved to an internal OUTPUT
		// name, or with its prefix stripped — BARE from here on
		// (the group-key strip rule); the parse-tree segments
		// describe the original reference, not this name.
		// Expression keys keep zero segments.
		sk.Bare, sk.Qualifier, sk.Qualified = sk.Expr, "", false
	}
	return sk
}

// qualifyShadowedSortKeys redirects a BARE ORDER BY sort key that binds to a
// lateral-unnest SHADOWING scope source to the key QUALIFIED to that source's
// correlation (`FieldValue(QOV(v), v)`), the SORT-key analog of the bare-column
// PROJECTION qualification in buildSelectShell step (2). Without it, a bare sort
// key over `FROM t, t.arr AS v, u` (where a LATER FROM item `u` also has a column
// `v`) sorts by the merged row's BARE `v` key — which mergeRows overwrites
// last-leg-wins with `u.v` — instead of the unnest element under the protected
// qualified `v.v` key. The projection reads `v.v` (P2) but the sort read
// the clobbered bare key, so the rows came back in the WRONG ORDER (P2a,
// silent-wrong). Only a key whose Value is still UNSET (a bare column, not an
// alias/computed/raw-expr key already resolved by upgradeSortKeyValues) and that
// resolves to a Shadowing source is rewritten; everything else is untouched, so
// an explicitly-qualified `u.v` sort key and non-unnest queries are unaffected.
// Reuses ResolveColumnShadowingQualified — the same helper the projection path
// uses — so the two cannot diverge. RFC-142.
//
// PRE- vs POST-aggregate distinction (P2b). For a GROUPED /
// aggregate query (`SELECT V, COUNT(*) … GROUP BY V ORDER BY V DESC`) the sort
// sits ABOVE the aggregate, so the group-key sort key must read the aggregate's
// EXPOSED group-key column (the bare name `V`), NOT the FROM-scope-qualified
// `V.V`. That post-aggregate resolution is handled UPSTREAM in
// upgradeSortKeyValues (step 15): when the group key resolves to a lateral-unnest
// FieldValue it sets the sort key's Value to the aggregate OUTPUT column name
// (aggregateGroupKeyOutputName → the bare field), so the key arrives here already
// carrying a Value and is skipped by the `Value != nil` guard below. This
// function therefore only ever qualifies a PRE-aggregate (non-grouped) bare
// ORDER BY over an unnest — the shadowing case where the sort sits
// BELOW the merge and a later FROM item could clobber the bare key. RFC-142.
// A QUALIFIED sort key has the dup-alias twin of the same silent-wrong-order
// hazard: the sort sits BELOW the projection over the JOIN row, whose
// namespace carries the BINDING correlation (`Q$DUP1.QID`) for a later
// duplicate-alias leg — a key left as the SQL alias (`A.QID`)
// silently misses and the rows come back in scan order (the projection reads
// the binding, the sort read the display alias). Route qualified keys through
// ResolveQualifiedProjection — the SAME helper the projection path uses, so
// the two cannot diverge: it returns a value ONLY when the reference binds a
// later duplicate leg (binding != alias); every other qualified key (distinct
// aliases, first-occurrence legs) is untouched.
func qualifyShadowedSortKeys(op logical.LogicalOperator, resolver *expr.Resolver) error {
	sort := findSort(op)
	if sort == nil {
		return nil
	}
	for i := range sort.Keys {
		// A key already carrying a resolved Value (a projection alias, a computed
		// expression, an aggregate group key) is not a bare unnest column — leave it.
		if sort.Keys[i].Value != nil {
			continue
		}
		// Structured segments — an expression key has none (nothing to
		// resolve as an unnest column) and skips; the retired text re-parse
		// split a canonical rendering on its last dot.
		bare := sort.Keys[i].Bare
		if bare == "" {
			continue
		}
		id := semantic.FromNormalized(bare)
		if sort.Keys[i].Qualified {
			// An AmbiguousColumnError here is DISCARDED on purpose: the
			// upstream sort-key reference validation already terminated an
			// ambiguous key with 42702 before this qualification pass runs
			// (the ladder's >=2 arm is owned there, not here).
			qv, err := resolver.ResolveQualifiedProjection(semantic.FromNormalized(sort.Keys[i].Qualifier), id)
			if err == nil && qv != nil {
				sort.Keys[i].Value = qv
				continue
			}
			var unres *expr.UnresolvableOrdinalError
			if errors.As(err, &unres) {
				// Born-baked (slice 2): an unbindable ordinal must not
				// fall through to the name channel — that is the
				// reads-by-name failure the retirement killed.
				return err
			}
			// Every other QUALIFIED sort key resolves through the scope to
			// the quantifier-addressed source-relative baked reference so
			// the key resolves positionally through its leg window
			// (rowLegsBinder) instead of a flat dotted name read.
			if bv := resolveQualifiedBaked(resolver, colRef{table: sort.Keys[i].Qualifier, col: bare}); bv != nil {
				sort.Keys[i].Value = bv
			}
			continue
		}
		qv, ok, err := resolver.ResolveColumnShadowingQualified(semantic.Identifier{}, id)
		if err != nil || !ok {
			var unres *expr.UnresolvableOrdinalError
			if errors.As(err, &unres) {
				return err
			}
			continue
		}
		sort.Keys[i].Value = qv
	}
	return nil
}

// resolveLimitAtom resolves one LIMIT/OFFSET atom to an integer. A
// decimalLiteral that is not a valid integer (`0.0`, `0L`) is a hard 42601
// syntax error: the grammar accepts any decimalLiteral here, but a
// non-integer one is invalid and must be REJECTED, never silently dropped
// (the old code left the no-limit / zero-offset sentinel, so `LIMIT 0.0`
// returned ALL rows instead of none). A bound driver parameter supplies its
// integer; an unbound one fails here, never becoming the absent-limit/zero-offset
// sentinel on another builder path.
func resolveLimitAtom(atom antlrgen.ILimitClauseAtomContext) (val int64, ok bool, err error) {
	if atom == nil {
		return 0, false, nil
	}
	if pp, isParam := atom.PreparedStatementParameter().(*antlrgen.PreparedStatementParameterContext); isParam && pp != nil {
		if bound, ok := expr.BoundParameter(pp.GetStart()); ok {
			if c, isConst := bound.(*values.ConstantValue); isConst {
				// A LIMIT literal is unsigned; a negative binding must not
				// reach the no-limit sentinel.
				if n, isInt := c.Value.(int64); isInt && n >= 0 {
					return n, true, nil
				}
			}
			return 0, false, api.NewError(api.ErrCodeSyntaxError, "LIMIT/OFFSET parameter must be a non-negative integer")
		}
		return 0, false, api.NewError(api.ErrCodeUnsupportedQuery, "a query with a planning-time unresolved LIMIT/OFFSET is not supported")
	}
	text := atom.GetText()
	v, perr := strconv.ParseInt(text, 10, 64)
	if perr != nil {
		return 0, false, api.NewErrorf(api.ErrCodeSyntaxError,
			"LIMIT/OFFSET value must be an integer literal, got %q", text)
	}
	return v, true, nil
}

// parseLimitClause reads the LIMIT/OFFSET values from simpleTable's clause.
// Returns (-1, 0, nil) when absent (limit == -1 means "no LIMIT clause"; a pure
// OFFSET still returns limit -1 with offset > 0), or a 42601 error when a
// LIMIT/OFFSET literal is present but not a valid integer. Shared by visitLimit
// (the live ANTLR-direct path) and extractFromSimpleTable (the selectQuery path
// for union branches / derived tables) so a LIMIT in either position is parsed
// identically and never silently dropped (RFC-128).
//
// Grammar: `LIMIT limit=limitClauseAtom (OFFSET offset=limitClauseAtom)?` —
// both atoms are LABELED; there is no positional `LIMIT a, b` form, so the
// two labeled accessors cover every atom.
func parseLimitClause(simpleTable *antlrgen.SimpleTableContext) (limit, offset int64, err error) {
	limit = -1
	limitClauseCtx := simpleTable.LimitClause()
	if limitClauseCtx == nil {
		return limit, offset, nil
	}
	if v, ok, e := resolveLimitAtom(limitClauseCtx.GetLimit()); e != nil {
		return limit, offset, e
	} else if ok {
		limit = v
	}
	if v, ok, e := resolveLimitAtom(limitClauseCtx.GetOffset()); e != nil {
		return limit, offset, e
	} else if ok {
		offset = v
	}
	return limit, offset, nil
}

// visitLimit checks the ANTLR parse tree for a LIMIT clause. Go
// extension: LIMIT/OFFSET are supported (most-requested feature).
// Builds a LogicalLimit node; the Cascades translator turns it into a
// RecordQueryLimitPlan operator applied at its pipeline position (RFC-128).
func (v *PlanVisitor) visitLimit(op logical.LogicalOperator, simpleTable *antlrgen.SimpleTableContext) (logical.LogicalOperator, error) {
	limit, offset, err := parseLimitClause(simpleTable)
	if err != nil {
		return nil, err
	}
	if limit >= 0 || offset > 0 {
		return logical.NewLimit(op, limit, offset), nil
	}
	return op, nil
}

// visitFinalProjection consumes the same expanded slots used by positional
// grouping and ordering. Aggregate queries publish their projection through
// visitSelectGroupBy instead.
func (v *PlanVisitor) visitFinalProjection(op logical.LogicalOperator, cls *selectClassification, hasAggregate bool, stripPrefix string) logical.LogicalOperator {
	if hasAggregate || len(cls.projCols) == 0 {
		return op
	}
	projs := make([]string, len(cls.projCols))
	aliases := append([]string(nil), cls.projAliases...)
	computed := make([]bool, len(projs))
	refs := make([]logical.ColumnRef, len(projs))
	for i, col := range cls.projCols {
		if col.star {
			// A parse-only star is expanded once a source scope is available.
			continue
		}
		if cls.projExprs[i] != nil {
			projs[i] = canonicalTextOf(cls.projExprs[i])
			computed[i] = true
			continue
		}
		rendered := col.name
		if stripPrefix != "" && strings.HasPrefix(unicode15.ToUpperString(rendered), stripPrefix) {
			rendered = rendered[len(stripPrefix):]
		}
		projs[i] = rendered
		refs[i] = projColRef(col, rendered)
	}
	proj := logical.NewProject(op, projs, aliases)
	proj.IsComputed = computed
	proj.ProjectionRefs = refs
	return proj
}
