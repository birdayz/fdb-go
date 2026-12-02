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

// aggColOperandText is one parsed aggregate column's operand text, before the
// producer applies its qualifier strip: its bare-column argument, else its
// expression's canonical text, else "*".
func aggColOperandText(ac aggSelectCol) string {
	arg := ac.aggArg
	if arg == "" && ac.aggExpr != nil {
		tapAgg(siteOperand, ac.aggExpr)
		arg = aggOperandCanonicalText(ac.aggExpr)
	}
	if arg == "" {
		arg = "*"
	}
	return arg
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
