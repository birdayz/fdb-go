// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// SemanticAnalyzer.java, LogicalOperator.java, CountValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"errors"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/query/lower"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/query/semantic/rlcatalog"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
	recordlayer "fdb.dev/pkg/recordlayer"
)

// selectIsAggregate reports whether a query block aggregates, Java's
// visitSimpleTable test: a GROUP BY, or an aggregate in the select list.
func selectIsAggregate(sq *selectQuery) bool {
	return sq.countStar || len(sq.aggCols) > 0 || len(sq.groupBy) > 0
}

// aggregateClauseResolver is the resolver an aggregate query block's select
// list, GROUP BY, HAVING and ORDER BY resolve through: Java replaces the
// block's operators with generateSelectWhere's before visiting them, one
// operator with preserved expression names and no name, so every source is
// Unnamed (semantic.Scope.WithUnnamedSources). Any other block resolves them
// through its FROM scope, which the resolver is returned as.
func aggregateClauseResolver(resolver *expr.Resolver, sq *selectQuery, md *recordlayer.RecordMetaData) *expr.Resolver {
	if resolver == nil || resolver.Scope() == nil || sq == nil || !selectIsAggregate(sq) {
		return resolver
	}
	return expr.New(semantic.NewAnalyzer(rlcatalog.Wrap(md), false), resolver.Scope().WithUnnamedSources())
}

// selectListResolvers are the resolvers a query block's select list resolves
// through, in Java's order: a non-aggregate block's FROM scope; an aggregate
// block's unnamed view (aggregateClauseResolver), preceded, when the block has
// no GROUP BY, by the FROM scope itself. Java decides a GROUP BY-less block
// aggregates by visiting its select list against the FROM operators
// (QueryVisitor.hasAggregations, which a GROUP BY short-circuits), so a
// reference that reading refuses fails with its error first: `SELECT
// MAX(x.x.f) FROM x` is 42702, where the unnamed reading alone is 42703
// (measured).
func selectListResolvers(resolver *expr.Resolver, sq *selectQuery, md *recordlayer.RecordMetaData) []*expr.Resolver {
	if resolver == nil {
		return nil
	}
	clause := aggregateClauseResolver(resolver, sq, md)
	if clause == resolver || len(sq.groupBy) > 0 {
		return []*expr.Resolver{clause}
	}
	return []*expr.Resolver{resolver, clause}
}

func aggregateCallDraftValue(call logical.AggregateCall, operand values.Value) values.Value {
	var op values.AggregateOp
	switch unicode15.ToUpperString(call.Func) {
	case "COUNT":
		if call.Star {
			op = values.AggCountStar
		} else {
			op = values.AggCount
		}
	case "SUM":
		op = values.AggSum
	case "MIN":
		op = values.AggMin
	case "MAX":
		op = values.AggMax
	case "AVG":
		op = values.AggAvg
	case "ARRAY_AGG":
		return values.NewArrayAggValue(operand, call.IgnoreNulls, call.Limit)
	default:
		return nil
	}
	return &values.AggregateValue{Op: op, Operand: operand}
}

// aggregateNativeOutputName is the name at one ordinal of the aggregate's
// native output row: a group key first (by its resolved Value, else its Bare,
// else its Display), then a call by its CanonicalName.
//
// VERBATIM on every arm. Those are the same three inputs — key.Bare,
// key.Display, CanonicalName() — that the translator's aggregateOutputColumns
// publishes, and the two must spell one row the same way. The output reaches
// SortKey.Expr and the explain name, so a fold here renames a column the
// authority named otherwise.
func aggregateNativeOutputName(agg *logical.LogicalAggregate, ordinal int) string {
	if agg == nil || ordinal < 0 {
		return ""
	}
	if ordinal < len(agg.GroupKeys) {
		key := agg.GroupKeys[ordinal]
		if key.Value != nil {
			return aggregateGroupKeyOutputName(key.Value)
		}
		if key.Bare != "" {
			return key.Bare
		}
		return key.Display
	}
	callIdx := ordinal - len(agg.GroupKeys)
	if callIdx < 0 || callIdx >= len(agg.Calls) {
		return ""
	}
	return agg.Calls[callIdx].CanonicalName()
}

// aggColOperandText recomputes one parsed aggregate column's operand text, by
// the same derivation the producer uses before it applies its qualifier strip.
// It is the value `AggCallProvenance.Operand` was recorded from, so the two
// agree exactly whenever the column has not moved.
//
// Exactly one spelling. The recorded value is derived by these exact lines, so
// it matches this spelling by construction; any alternative spelling (e.g. the
// argument with its leading segment removed) could only match when this one
// does not — precisely when the column has changed, which is the event being
// watched. A call recorded as `X` would then validate clean against a column
// now rendering `A.X` (RFC-241).
func aggColOperandText(ac aggSelectCol) string {
	arg := ac.aggArg
	if arg == "" && ac.aggExpr != nil {
		arg = aggOperandCanonicalText(ac.aggExpr)
	}
	if arg == "" {
		arg = "*"
	}
	return arg
}

// validateAggCallProvenance refuses a recorded call-to-column correspondence
// that no longer describes the columns in hand.
//
// The correspondence is recorded by the producer and consumed here, and the two
// are separated by the whole of logical building — so the table is only as good
// as the assumption that `aggCols` did not move underneath it. Rather than
// forbid from the outside every code shape that could move it (a list keyed on
// an identifier cannot see a write that never names it — a whole-struct
// assignment replaces the slice header while mentioning nothing), this asserts
// the correspondence still holds where it is about to be USED.
//
// The operand comparison is EXACT and must stay exact. A case-insensitive one
// is the RFC-241 defect itself, and putting it back here would reintroduce that
// defect inside the guard against it.
//
// It is a checksum on a structural bind, not a selector: the recorded index
// decides which call a column feeds, and this only refuses. Both sides derive
// the operand text through the same renderer, which is what makes the check
// sound rather than vacuous: a change to that renderer moves both sides and the
// check keeps passing — correctly, since re-rendering does not invalidate the
// correspondence — while a change to `aggCols` moves one side only, which is
// precisely the event being watched.
//
// Blind in exactly one case, by subsumption rather than by hope: two columns
// sharing function, DISTINCT-ness and canonical operand text. The bind is then
// interchangeable, because the resolved Value is identical either way.
func validateAggCallProvenance(agg *logical.LogicalAggregate, aggCols []aggSelectCol) error {
	if !agg.HasCallProvenance {
		// Built by a producer that resolves its own operands (the correlated
		// scalar-subquery path) and never needs this pass. Nothing to check.
		//
		// Tested on the FLAG, not on the slice being nil: this pass nils the
		// slice when it is done with it, so nil alone would mean both "never
		// recorded" and "already consumed" — and the second would resolve
		// nothing, silently.
		return nil
	}
	if agg.CallProvenance == nil {
		return api.NewErrorf(api.ErrCodeInternalError,
			"aggregate call provenance was recorded and has already been consumed; "+
				"operand resolution ran twice on one aggregate")
	}
	if len(agg.CallProvenance) != len(agg.Calls) {
		return api.NewErrorf(api.ErrCodeInternalError,
			"aggregate call provenance is %d entries for %d calls",
			len(agg.CallProvenance), len(agg.Calls))
	}
	if agg.CallProvenanceCols != len(aggCols) {
		return api.NewErrorf(api.ErrCodeInternalError,
			"aggregate columns moved between lowering and operand resolution: "+
				"recorded %d, have %d", agg.CallProvenanceCols, len(aggCols))
	}
	for i, prov := range agg.CallProvenance {
		if prov.AggColIdx < 0 {
			continue // synthesized COUNT(*): no parsed column, no operand
		}
		if prov.AggColIdx >= len(aggCols) {
			return api.NewErrorf(api.ErrCodeInternalError,
				"aggregate call %d names parsed column %d of %d",
				i, prov.AggColIdx, len(aggCols))
		}
		ac, call := aggCols[prov.AggColIdx], agg.Calls[i]
		if call.Func != unicode15.ToUpperString(ac.aggFunc) || call.Distinct != ac.aggDistinct {
			return api.NewErrorf(api.ErrCodeInternalError,
				"aggregate call %d (%s, distinct=%v) no longer matches parsed column %d (%s, distinct=%v)",
				i, call.Func, call.Distinct, prov.AggColIdx, unicode15.ToUpperString(ac.aggFunc), ac.aggDistinct)
		}
		// Compared on the PRE-STRIP text recorded by the producer, never on
		// call.Operand: the producer applies a qualifier strip this side cannot
		// reproduce, so comparing the stripped form against a recomputed
		// unstripped one rejects valid queries — `SUM(d.a + d.b)` over a derived
		// table renders `D.A+D.B`, stores `A+D.B`, and matches no spelling.
		if want := aggColOperandText(ac); prov.Operand != want {
			return api.NewErrorf(api.ErrCodeInternalError,
				"aggregate call %d recorded operand %q but parsed column %d now renders %q",
				i, prov.Operand, prov.AggColIdx, want)
		}
	}
	return nil
}

func upgradeAggregateOperands(op logical.LogicalOperator, sq *selectQuery, md *recordlayer.RecordMetaData, templateName string, cteScopes map[string]semantic.ScopeSource) error {
	agg := findAggregate(op)
	if agg == nil {
		return nil
	}
	// The side table is parse-time provenance and this is its only consumer, so
	// it stops existing when this function returns — however it returns. The
	// resolver-nil path below is the one that matters: it leaves a POPULATED
	// table on a live aggregate that nothing validated, which is exactly the
	// state a later reader would most reasonably trust.
	defer func() {
		agg.CallProvenance = nil
		agg.CallProvenanceCols = 0
	}()
	if err := validateAggCallProvenance(agg, sq.aggCols); err != nil {
		return err
	}
	resolver := buildProjectionResolverWithCTEScopes(sq, md, templateName, cteScopes)
	if resolver == nil {
		return nil
	}
	operands, err := resolveAggregateCallOperands(resolver, agg, sq)
	if err != nil {
		return err
	}
	agg.AggregateOperands = operands

	// Resolve GROUP BY key Values. Two sources:
	//   - COMPUTED keys (`GROUP BY x.col1 + x.col2`) carry a parse expr in
	//     sq.groupByExprs[i] → resolve through the key's walk.
	//   - SIMPLE column keys (`GROUP BY V`) do NOT populate groupByExprs, so they
	//     fall through to the translator's bare FieldValue{V} fallback. For a bare
	//     key that binds to a lateral-unnest SHADOWING source (`FROM t, t.arr AS V,
	//     u` where a LATER FROM item u also has a column V), that bare FieldValue
	//     reads the merged row's bare `V` key — which mergeRows overwrites
	//     last-leg-wins with u.V — so grouping happens on the LATER table's column,
	//     not the shadowing unnest element (P2a, silent-wrong
	//     grouping). Route the simple key through ResolveColumnShadowingQualified —
	//     the SAME helper the projection (buildSelectShell) and ORDER-BY
	//     (qualifyShadowedSortKeys) paths use — so a key that binds to the unnest
	//     resolves to the QUALIFIED `V.V` (which mergeRows preserves verbatim),
	//     grouping on the unnest element. An explicitly-qualified `u.V` key binds to
	//     u's real source (not Shadowing) → ok=false → left for the bare fallback,
	//     so the control (group by the later column) is unaffected. RFC-142.
	if err := resolveAggregateGroupKeyValues(resolver, agg, sq); err != nil {
		return err
	}
	if err := groupByOutputConstructionPullUp(agg); err != nil {
		return err
	}
	return validateGroupColumnCoverage(sq, agg)
}

// resolveAggregateCallOperands resolves each aggregate column's operand Value
// into the calls it produced.
func resolveAggregateCallOperands(resolver *expr.Resolver, agg *logical.LogicalAggregate, sq *selectQuery) ([]values.Value, error) {
	operands := make([]values.Value, len(agg.Calls))
	for aggColIdx, ac := range sq.aggCols {
		// A PLAIN-column aggregate arg (`MIN(pid)`, `MIN(c2.pid)`) carries
		// aggArg only — the parser's resolveArg captures no aggExpr for a bare
		// FullColumnName. It must STILL resolve here: the translator's
		// bare-column lazy read keeps a qualified arg as ONE opaque dotted
		// FieldValue{"C2.PID"}, which key-misses the scan row's bare "PID" at
		// accumulation and silently aggregates NULL (a sub-planned scalar
		// subquery's rows carry bare keys only). COUNT(*) has neither and skips.
		if ac.aggFunc == "" || (ac.aggExpr == nil && ac.aggArg == "") {
			continue
		}
		// A HAVING that repeats a SELECT-list aggregate
		// (`SELECT SUM(x) … HAVING SUM(x) > k`) can create a SECOND slot with
		// the same call shape, so a column may feed several calls; leaving any
		// of them unresolved makes the translator fall back to the lazy
		// bare-column read, whose flat dotted operand refs the ordinal frontier
		// cannot resolve.
		//
		// Which calls this column produced is a fact the producer RECORDED, not
		// one to be reconstructed from a rendering. Reconstructing it by folding
		// the operand text is the RFC-241 defect: that text carries identifiers
		// and string literals alike, and a fold matched `…'us'…` against
		// `…'US'…`, so both columns wrote both slots and the second clobbered
		// the first. `spellings` survives only to VALIDATE the recorded index
		// (see validateAggCallProvenance), never to choose one.
		idxs := agg.CallsFromAggCol(aggColIdx)
		if len(idxs) == 0 {
			continue
		}
		v, ok, err := aggColOperandValue(resolver, ac)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		for _, idx := range idxs {
			operands[idx] = v
		}
		if len(ac.aggOrderBy) > 0 {
			return nil, aggOrderByError(resolver, ac)
		}
	}
	return operands, nil
}

// aggColOperandValue resolves one aggregate column's operand; ok is false when
// the column is left to the translator's text path.
func aggColOperandValue(resolver *expr.Resolver, ac aggSelectCol) (v values.Value, ok bool, _ error) {
	if ac.aggExpr != nil {
		walked, err := walkExpression(resolver, ac.aggExpr)
		if err != nil {
			if mapped := mapPredicateWalkError(err); mapped != nil {
				return nil, false, mapped
			}
			return nil, false, nil
		}
		v = walked
	} else {
		// Plain-column arg: resolve through the semantic scope
		// (ResolveIdentifier — the same resolution a WHERE reference gets),
		// so a qualified `c2.pid` binds against its FROM source instead of
		// surviving as opaque dotted text. Unresolvable → fall through to
		// the text path (fail-soft).
		bareArg := ac.aggArgBare
		if bareArg == "" {
			bareArg = ac.aggArg
		}
		qv, rerr := resolver.ResolveIdentifierPath(
			colRefIdentifiers(bareArg, ac.aggArgQualifier, ac.aggArgQualified, ac.aggArgSegs),
		)
		if rerr != nil || qv == nil {
			var unresArg *expr.UnresolvableOrdinalError
			if errors.As(rerr, &unresArg) {
				return nil, false, unresArg
			}
			return nil, false, nil
		}
		v = qv
	}
	return v, true, nil
}

// aggOrderByError resolves an aggregate's ORDER BY keys and reports the
// diagnostic for the clause (ARRAY_AGG ORDER BY is unsupported).
func aggOrderByError(resolver *expr.Resolver, ac aggSelectCol) error {
	for _, ob := range ac.aggOrderBy {
		if _, err := walkExpression(resolver, ob); err != nil {
			if mapped := mapPredicateWalkError(err); mapped != nil {
				return mapped
			}
			return err
		}
	}
	return api.NewError(api.ErrCodeUnsupportedQuery, "an ORDER BY clause is not supported for ARRAY_AGG()")
}

// resolveAggregateGroupKeyValues resolves each grouping key's Value in place.
func resolveAggregateGroupKeyValues(resolver *expr.Resolver, agg *logical.LogicalAggregate, sq *selectQuery) error {
	walker, keys, err := sq.groupKeys(len(agg.GroupKeys))
	if err != nil {
		return err
	}
	keyValues, err := lower.GroupKeys(walker, resolver, keys, func(i int, walk lower.KeyWalk) (values.Value, error) {
		if agg.GroupKeys[i].Value != nil {
			return agg.GroupKeys[i].Value, nil
		}
		return resolveAggregateGroupKey(resolver, sq, agg.GroupKeys[i], walk)
	})
	if err != nil {
		return err
	}
	for i := range agg.GroupKeys {
		if keyValues[i] != nil {
			agg.GroupKeys[i].Value = keyValues[i]
		}
	}
	return nil
}

// resolveAggregateGroupKey resolves one unresolved grouping key to a Value;
// nil leaves the key to the translator's bare FieldValue fallback. walk is the
// walk of the key's expression, nil for a key with none.
func resolveAggregateGroupKey(resolver *expr.Resolver, sq *selectQuery, gk logical.GroupKey, walk lower.KeyWalk) (values.Value, error) {
	if walk != nil {
		v, err := walk()
		if err != nil {
			if mapped := mapPredicateWalkError(err); mapped != nil {
				return nil, mapped
			}
			return nil, err
		}
		return v, nil
	}
	// Structured segments, never a re-parse of the display text: a
	// delimited identifier containing a dot stays one bare segment.
	ref := colRef{table: gk.Qualifier, col: gk.Bare}
	if gk.Bare == "" {
		ref = colRef{col: gk.Display}
	}
	// THE STRUCT-DESCENT ARM. A grouping key whose segments descend INTO a
	// struct column (`GROUP BY r.v.z`) is resolved by the SAME identifier
	// resolver every other column reference uses, producing ONE fused
	// multi-accessor FieldValue — Java's ofFieldsAndFuseIfPossible. The
	// arms below all read a qualified key as `source . column`, which for
	// `r.v.z` asks the scope for a source named "R.V"; nothing answers, and
	// the key degraded to a flat dotted FieldValue{"R.V.Z"} that no runtime
	// row can address (`ordinal -1 … malformed plan`). That degraded mint —
	// not a missing capability in the aggregate pipeline — is what made a
	// nested grouping key unsupported: the executor already evaluates the
	// key Value against the row (Java's StreamGrouping.evalGroupingKey), so
	// a correctly-minted nested key needs nothing downstream.
	//
	// It is a CO-EQUAL candidate, not a fallback tried after the others
	// fail. The one-population ambiguity rule lives inside the shared
	// resolver (ResolveColumnRefPath counts every prefix split once and
	// spends 42702 when two resolve — SemanticAnalyzer.java:430,:436), so
	// asking it FIRST is what keeps order of attempt from becoming a
	// semantics. Resolving the collision by which arm ran first is exactly
	// what TestScope_NestedDescent_CollidesWithSourceAliasAsAmbiguity
	// forbids.
	//
	// The predicate is the one the retired refusal used, so the arm covers
	// exactly the set that refusal turned away and no other key changes
	// route.
	if gk.Qualified && gk.Bare != "" {
		dv, err := groupKeyStructDescentValue(resolver, sq, gk, ref)
		if err != nil {
			return nil, err
		}
		if dv != nil {
			return dv, nil
		}
	}
	var qualID semantic.Identifier
	if gk.Qualified {
		qualID = semantic.FromNormalized(gk.Qualifier)
		qv, err := qualifiedGroupKeyValue(resolver, sq, ref, qualID)
		if err != nil {
			return nil, err
		}
		if qv != nil {
			return qv, nil
		}
	}
	var out values.Value
	qv, ok, err := resolver.ResolveColumnShadowingQualified(qualID, semantic.FromNormalized(ref.bare()))
	if err == nil && ok {
		out = qv
	}
	var unresShadow *expr.UnresolvableOrdinalError
	if errors.As(err, &unresShadow) {
		return nil, unresShadow
	}
	// A BARE non-shadowed group key resolves through the scope so it
	// carries the construction-bound ordinal, by the SAME shape rule as
	// every other binding site (resolveBaked). Field stays the bare
	// column, so the aggregate's OUTPUT column name
	// (AggregateKeyColumnName = Field) and every downstream name-keyed
	// consumer are unchanged. Qualified keys and unresolvable names keep
	// the translator's name emission.
	//
	// Multi-source resolutions bind here too: resolveBaked's child-bearing
	// arm admits them (RFC-223).
	if out == nil && !ref.isQualified() {
		rv, rerr := resolver.ResolveIdentifier(semantic.Identifier{}, semantic.FromNormalized(ref.bare()))
		if rerr == nil {
			if fv := resolveBaked(rv, true); fv != nil {
				out = fv
			}
		}
		var unresKey *expr.UnresolvableOrdinalError
		if errors.As(rerr, &unresKey) {
			return nil, unresKey
		}
	}
	return out, nil
}

// groupKeyStructDescentValue resolves a grouping key whose segments descend
// into a struct column; nil when the key is not a descent that resolves.
func groupKeyStructDescentValue(resolver *expr.Resolver, sq *selectQuery, gk logical.GroupKey, ref colRef) (values.Value, error) {
	descentIDs := colRefIdentifiers(ref.bare(), gk.Qualifier, gk.Qualified, gk.Segs)
	if nested, derr := resolver.DescendsIntoStructPath(descentIDs); derr == nil && nested {
		var dv values.Value
		if len(sq.joins) > 0 {
			// Over a join the descent's ROOT must be the
			// quantifier-addressed source-relative bake, exactly as the
			// qualified projection binds it: a childless bake carries an
			// ordinal relative to its own source row and would misread
			// another leg's slot over the merged row.
			dv = resolveQualifiedBakedPath(resolver, descentIDs)
		} else if v, derr2 := resolver.ResolveIdentifierPath(descentIDs); derr2 == nil {
			dv = v
		} else {
			var unresDescent *expr.UnresolvableOrdinalError
			if errors.As(derr2, &unresDescent) {
				return nil, unresDescent
			}
		}
		return dv, nil
	}
	return nil, nil
}

// qualifiedGroupKeyValue resolves a qualified grouping key through the scope;
// nil when no qualified arm answers.
func qualifiedGroupKeyValue(resolver *expr.Resolver, sq *selectQuery, ref colRef, qualID semantic.Identifier) (values.Value, error) {
	// The dup-alias twin: a qualified key
	// binding a LATER duplicate-alias leg must group by the BINDING
	// correlation (`Q$DUP1.QID`) — the join row's actual namespace —
	// never the display alias, whose bare FieldValue fallback misses
	// and silently groups every row under NULL. Same helper as the
	// projection and ORDER-BY paths (qualifyShadowedSortKeys), so the
	// three cannot diverge; nil for every non-duplicate reference.
	// An AmbiguousColumnError here is DISCARDED on purpose: the
	// upstream group-key reference validation already terminated an
	// ambiguous key with 42702 before this pass runs (the ladder's
	// >=2 arm is owned there, not here).
	qv, qerr := resolver.ResolveQualifiedProjection(qualID, semantic.FromNormalized(ref.bare()))
	if qerr == nil && qv != nil {
		return qv, nil
	}
	var unres *expr.UnresolvableOrdinalError
	if errors.As(qerr, &unres) {
		// Born-baked (slice 2): never fall to the name channel.
		return nil, unres
	}
	// Every other QUALIFIED group key resolves through
	// the scope to the quantifier-addressed source-relative baked
	// reference (QOV(leg).col with the construction-bound ordinal) —
	// the executor binds the leg's window off the merged row's own leg
	// boundaries (rowLegsBinder), so the key resolves positionally
	// instead of through a flat dotted "ALIAS.COL" name
	// read. The group-key OUTPUT column is labeled by the BARE field
	// (AggregateKeyColumnName) — the unified Java label rule.
	if bv := resolveQualifiedBaked(resolver, ref); bv != nil {
		return bv, nil
	}
	// A qualified reference over ONE source resolves to the same
	// childless source-relative bake as its unqualified twin: the
	// qualifier is redundant once the scope proves there is no leg
	// choice. resolveQualifiedBaked intentionally accepts only
	// QOV-addressed multi-source references, so retain this exact
	// single-source result explicitly. On a join, childless would lose
	// the defining leg and remains forbidden.
	if len(sq.joins) == 0 {
		rv, rerr := resolver.ResolveIdentifier(qualID, semantic.FromNormalized(ref.bare()))
		if rerr == nil {
			if fv := resolveBaked(rv, true); fv != nil {
				return fv, nil
			}
		}
		var unresKey *expr.UnresolvableOrdinalError
		if errors.As(rerr, &unresKey) {
			return nil, unresKey
		}
	}
	return nil, nil
}

// validateGroupColumnCoverage requires every visible expanded group column to
// match a resolved grouping key.
func validateGroupColumnCoverage(sq *selectQuery, agg *logical.LogicalAggregate) error {
	// Expanded attributes already have source identity. Validate that identity
	// against the resolved grouping values; a same-named key of another source
	// cannot make the attribute composable above the aggregate.
	for _, ac := range sq.aggCols {
		if ac.groupColValue == nil || !ac.visible {
			continue
		}
		grouped := false
		for _, key := range agg.GroupKeys {
			if key.Value != nil && groupKeysPullUpEqual(ac.groupColValue, key.Value) {
				grouped = true
				break
			}
		}
		if !grouped {
			return api.NewErrorf(api.ErrCodeGroupingError,
				"column %q must appear in the GROUP BY clause or be used in an aggregate function", ac.groupCol)
		}
	}
	return nil
}

func findAggregate(op logical.LogicalOperator) *logical.LogicalAggregate {
	for cur := op; cur != nil; {
		if a, ok := cur.(*logical.LogicalAggregate); ok {
			return a
		}
		ch := cur.Children()
		if len(ch) != 1 {
			return nil
		}
		cur = ch[0]
	}
	return nil
}

// aggregateGroupKeyOutputName returns the OUTPUT column name a group-key Value is
// keyed by in the aggregate's result row — the exact mirror of the executor's
// aggKeyName (executor.go): a FieldValue group key flows under its bare Field
// name (`V`), every other (computed) group key under its ExplainValue. The
// name is carried VERBATIM, which is what makes "mirror" true: aggKeyName
// delegates to expressions.AggregateKeyColumnName, and that authority stopped
// folding under RFC-237. Two of the three arms here kept folding while the
// nested arm did not, so this function disagreed with its declared authority on
// two shapes out of three — under a doc sentence asserting they agree, which is
// the failure class rather than a typo.
// Load-bearing for a lateral-unnest SHADOWING group key, whose resolved Value is
// a QUALIFIED FieldValue(QOV(V), V): its bare field name `V` (not the explain
// `V.V`) is the aggregate output column. RFC-142.
//
// A NESTED key takes its resolved PATH for the same reason
// expressions.AggregateKeyColumnName does, and through the same predicate: this
// function is that authority's mirror, and a mirror that disagrees on one shape
// is how a reference comes to read a slot the executor keyed differently.
func aggregateGroupKeyOutputName(gkv values.Value) string {
	if path, nested := values.NestedResolvedPath(gkv); nested {
		return path
	}
	if fv, ok := values.AsFieldValue(gkv); ok {
		return fv.DisplayName()
	}
	return values.ColumnNameValue(gkv)
}
