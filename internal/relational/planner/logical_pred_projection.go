// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// SemanticAnalyzer.java, LogicalOperator.java, CountValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"errors"

	"fdb.dev/internal/recordlayer/protoname"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/query/lower"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/relapi"
	recordlayer "fdb.dev/pkg/recordlayer"
)

// upgradeProjectionValues walks the unary spine from op to find the
// LogicalProject node, then attempts to resolve each projExpr through
// the expr.Resolver to produce a values.Value tree. Successful slots
// are stored in LogicalProject.ProjectedValues; failed slots remain nil
// (the Cascades translator treats nil as "plain column reference" when
// the text isn't a computed expression, or "cannot translate" otherwise).
func upgradeProjectionValues(op logical.LogicalOperator, sq *selectQuery, md *recordlayer.RecordMetaData, templateName string, cteScopes map[string]semantic.ScopeSource, subqPlanner *existsSubqueryPlanner) error {
	var clause *subqueryClause
	if subqPlanner != nil {
		clause = subqPlanner.newClause()
		// An aggregate block's select list resolves against its unnamed view,
		// so a subquery in it has that view as its outer query. The planner
		// is shared with the WHERE, which resolves against the FROM scope.
		if selectIsAggregate(sq) {
			if r := buildProjectionResolverWithCTEScopes(sq, md, templateName, cteScopes); r != nil {
				whereOuter := subqPlanner.outerScope
				subqPlanner.outerScope = r.Scope()
				defer func() { subqPlanner.outerScope = whereOuter }()
			}
		}
	}
	if err := resolveProjectionValues(op, sq, md, templateName, cteScopes, clause); err != nil {
		return err
	}
	if err := validateSelectOutputNames(sq); err != nil {
		return err
	}
	publishInheritedProjectionNames(findProjection(op), sq)
	if err := recordProjectionNameAuthorship(findProjection(op), sq, md, templateName, cteScopes); err != nil {
		return err
	}
	if clause != nil {
		if proj := findProjection(op); proj != nil {
			return clause.admitValues(proj.ProjectedValues)
		}
	}
	return nil
}

// recordProjectionNameAuthorship states, per output slot, whether the name the
// slot publishes was written by the statement (LogicalProject.SQLNameAuthored):
// an explicit `AS`; an un-aliased reference to a column whose own name was,
// read from the column the reference resolves to (semantic.Column.SQLAuthored);
// or a star-expanded column that is. A descriptor column, a struct field below
// one, and a computed item without `AS` are not, so a derived table or CTE
// over them keeps the relaxed pass for them.
//
// Every slot is recorded. The parsed output items and the projection's slots
// are one list, so a width disagreement is a builder invariant broken, refused
// rather than left unrecorded: an unrecorded slot reads as not authored, the
// Go-only fold, which would answer a spelling Java refuses.
func recordProjectionNameAuthorship(proj *logical.LogicalProject, sq *selectQuery, md *recordlayer.RecordMetaData, templateName string, cteScopes map[string]semantic.ScopeSource) error {
	if proj == nil || sq == nil {
		return nil
	}
	var resolver *expr.Resolver
	resolvesAuthored := func(bare, qualifier string, qualified bool, segs []string) bool {
		if bare == "" {
			return false
		}
		if resolver == nil {
			if resolver = buildProjectionResolverWithCTEScopes(sq, md, templateName, cteScopes); resolver == nil {
				return false
			}
		}
		column, _, nested, err := resolver.Scope().ResolvePathNested(colRefIdentifiers(bare, qualifier, qualified, segs))
		return err == nil && len(nested) == 0 && column.SQLAuthored
	}
	authored := make([]bool, len(proj.Projections))
	if sq.countStar || len(sq.aggCols) > 0 {
		outputs := sq.postAggSlotCols
		if len(outputs) != len(authored) {
			return api.NewErrorf(api.ErrCodeInternalError,
				"projection name provenance: %d aggregate outputs for %d slots", len(outputs), len(authored))
		}
		for i, ac := range outputs {
			switch {
			case ac.outputAliased:
				authored[i] = ac.outName != ""
			case ac.groupCol != "" && ac.aggFunc == "" && ac.outExpr == nil:
				authored[i] = resolvesAuthored(ac.groupColBare, ac.groupColQualifier, ac.groupColQualified, ac.groupColSegs)
			}
		}
		proj.SQLNameAuthored = authored
		return nil
	}
	if len(sq.projItems) != len(authored) {
		return api.NewErrorf(api.ErrCodeInternalError,
			"projection name provenance: %d output items for %d slots", len(sq.projItems), len(authored))
	}
	for i, item := range sq.projItems {
		col := item.col
		switch {
		case item.isStar():
		case col.bound != nil:
			authored[i] = col.sqlAuthored
		case item.alias != "":
			authored[i] = true
		case item.expr != nil:
			// An un-aliased expression item: only a bare column reference
			// inherits a name (splitColumnRef walks the typed tree).
			if bare, qualifier, qualified, segs := splitColumnRef(item.expr); len(segs) > 0 {
				authored[i] = resolvesAuthored(bare, qualifier, qualified, segs)
			}
		default:
			authored[i] = resolvesAuthored(col.bare, col.qualifier, col.qualified, col.segs)
		}
	}
	proj.SQLNameAuthored = authored
	return nil
}

// publishInheritedProjectionNames preserves Expression.fromColumn's inherited
// SQL name after resolution. Output aliases are names, not evidence of SELECT
// AS syntax; that fact stays in projItem.alias and aggregate outputAliased.
func publishInheritedProjectionNames(proj *logical.LogicalProject, sq *selectQuery) {
	if proj == nil {
		return
	}
	var names []string
	for i, item := range sq.projItems {
		col := item.col
		if i >= len(proj.Projections) || i >= len(proj.ProjectedValues) || proj.ProjectedValues[i] == nil {
			continue
		}
		name := col.bare
		_, isField := values.AsFieldValue(proj.ProjectedValues[i])
		if !col.qualified && (col.bound != nil || isField) {
			// Expression.fromColumn inherits the selected ATTRIBUTE'S name, not
			// the one-segment reference spelling that reached it. This distinction
			// is live for Go's case-insensitive lookup extension: `"keepcase"` may
			// bind declared `KeepCase`, but the output remains `KeepCase`. A
			// qualified reference already carries its structural bare leaf in
			// col.bare; its pre-bake Value rendering can still be X.K and must not
			// become the output name. A scalar QOV reference keeps col.bare:
			// its correlation names a runtime binding, not a SQL attribute.
			name = values.DisplayColumnName(proj.ProjectedValues[i], "")
		}
		if name == "" {
			if col.bound == nil {
				continue
			}
			// Star can carry an unnamed expression from a derived/CTE source.
			// Its physical label belongs to this output position, not the input
			// field's generated label; neither becomes a semantic SQL name.
			if proj.SQLNames == nil {
				proj.SQLNames = projectionOutputNames(sq)
			}
			name = values.OrdinalFieldName(i)
		}
		if item.expr != nil {
			continue
		}
		if i < len(proj.Aliases) && proj.Aliases[i] != "" || i < len(proj.AliasMinted) && proj.AliasMinted[i] {
			continue
		}
		if names == nil {
			names = make([]string, len(proj.Projections))
			copy(names, proj.Aliases)
		}
		names[i] = name
	}
	if names != nil {
		proj.Aliases = names
	}
}

// validateSelectOutputNames mirrors Type.Record.Field's storage-name construction
// after binding. Executor keys and ignored trailing SELECT identifiers are not
// authored names; only the captured AS names cross this materialization boundary.
func validateSelectOutputNames(sq *selectQuery) error {
	validate := func(name string) error {
		if name == "" {
			return nil
		}
		if _, err := protoname.ToProtoBufCompliantName(name); err != nil {
			return api.WrapStatedError(api.ErrCodeInvalidName, err.Error(), err)
		}
		return nil
	}
	for _, item := range sq.projItems {
		if err := validate(item.alias); err != nil {
			return err
		}
	}
	if err := validate(sq.countStarAlias); err != nil {
		return err
	}
	for _, ac := range sq.aggCols {
		if ac.outputAliased {
			if err := validate(ac.outName); err != nil {
				return err
			}
		}
	}
	return nil
}

func resolveProjectionValues(op logical.LogicalOperator, sq *selectQuery, md *recordlayer.RecordMetaData, templateName string, cteScopes map[string]semantic.ScopeSource, subqPlanner *subqueryClause) error {
	proj := findProjection(op)
	if proj == nil {
		return nil
	}
	// Post-aggregation projections: walk through the Resolver using base
	// table scope, then rewrite AggregateValues to FieldValue references.
	if len(sq.postAggExprs) > 0 {
		return resolvePostAggregateProjection(op, proj, sq, md, templateName, cteScopes, subqPlanner)
	}

	// Regular projections.
	if len(sq.projItems) == 0 {
		return nil
	}
	return resolveRegularProjection(proj, sq, md, templateName, cteScopes, subqPlanner)
}

// resolvePostAggregateProjection resolves the post-aggregation projection
// expressions and publishes the native aggregate draft Values.
func resolvePostAggregateProjection(op logical.LogicalOperator, proj *logical.LogicalProject, sq *selectQuery, md *recordlayer.RecordMetaData, templateName string, cteScopes map[string]semantic.ScopeSource, subqPlanner *subqueryClause) error {
	resolver := buildProjectionResolverWithCTEScopes(sq, md, templateName, cteScopes)
	if resolver == nil {
		return nil
	}
	if subqPlanner != nil {
		setSubqueryPlanner(resolver, subqPlanner)
	}
	vals := make([]values.Value, len(proj.Projections))
	copy(vals, proj.ProjectedValues)
	agg := findAggregate(op)
	if agg == nil || len(proj.AggregateOutputOrdinals) != len(proj.Projections) {
		return api.NewError(api.ErrCodeUnsupportedQuery,
			"post-aggregate projection has no complete native output-slot layout")
	}
	aggSlots := make([]bool, len(proj.Projections))
	for i, ordinal := range proj.AggregateOutputOrdinals {
		aggSlots[i] = ordinal >= len(agg.GroupKeys)
		if ordinal >= 0 {
			// A native output slot is metadata until translateProject has
			// constructed the quantifier that actually owns the aggregate row.
			// Publishing a childless/current-root FieldValue here would erase
			// precisely that ownership. The translator resolves this ordinal
			// against its real input quantifier.
			vals[i] = nil
		}
	}
	walker, keys, err := sq.itemKeys(sq.postAggExprs[:min(len(sq.postAggExprs), len(vals))])
	if err != nil {
		return err
	}
	err = lower.Projection(walker, resolver, keys, func(i int, item lower.Item) error {
		if !item.Present() {
			return nil
		}
		v, err := item.AsExpression()
		if err != nil {
			// Propagate real semantic errors (e.g. 42703 undefined
			// column from a correlated scalar subquery). Only
			// UnsupportedExpressionShapeError should be swallowed.
			var apiErr *api.Error
			if errors.As(err, &apiErr) {
				return err
			}
			return nil
		}
		aggSlots[i] = containsAggregate(v) // pre-rewrite: aggregate nodes still present
		if err = validatePostAggregateValueDraft(v, agg); err != nil {
			return err
		}
		vals[i] = v
		return nil
	})
	if err != nil {
		return err
	}
	proj.ProjectedValues = vals
	proj.AggregateSlots = aggSlots
	publishAggregateDraftValues(proj, agg)
	return nil
}

// publishAggregateDraftValues publishes the exact logical draft Values of the
// direct group/aggregate slots.
func publishAggregateDraftValues(proj *logical.LogicalProject, agg *logical.LogicalAggregate) {
	// ORDER BY and aggregate-index DDL need the SELECT output instances,
	// including direct group/aggregate slots. They cannot be published as
	// owner-bound FieldValues yet, but the exact logical draft Values are
	// stable identity tokens for this pre-translation contract. The
	// translator still binds the parallel AggregateOutputOrdinals onto its
	// real quantifier; these pointers never escape as runtime reads.
	for i, ordinal := range proj.AggregateOutputOrdinals {
		if i >= len(proj.ProjectedValues) || proj.ProjectedValues[i] != nil || ordinal < 0 {
			continue
		}
		if ordinal < len(agg.GroupKeys) {
			proj.ProjectedValues[i] = agg.GroupKeys[ordinal].Value
			continue
		}
		call := ordinal - len(agg.GroupKeys)
		if call >= 0 && call < len(agg.Calls) {
			var operand values.Value
			if call < len(agg.AggregateOperands) {
				operand = agg.AggregateOperands[call]
			}
			proj.ProjectedValues[i] = aggregateCallDraftValue(agg.Calls[call], operand)
		}
	}
}

// resolveRegularProjection resolves the regular (non-aggregate) projection
// expressions into proj's slots.
func resolveRegularProjection(proj *logical.LogicalProject, sq *selectQuery, md *recordlayer.RecordMetaData, templateName string, cteScopes map[string]semantic.ScopeSource, subqPlanner *subqueryClause) error {
	resolver := buildProjectionResolverWithCTEScopes(sq, md, templateName, cteScopes)
	if resolver == nil {
		return nil
	}
	if subqPlanner != nil {
		setSubqueryPlanner(resolver, subqPlanner)
	}
	vals := make([]values.Value, len(proj.Projections))
	copy(vals, proj.ProjectedValues)
	aggSlots := make([]bool, len(proj.Projections))
	walker, keys, err := sq.itemKeys(sq.projectionExprs(len(vals)))
	if err != nil {
		return err
	}
	err = lower.Projection(walker, resolver, keys, func(i int, item lower.Item) error {
		if !item.Present() {
			bindProjectionSourceRow(resolver, proj, sq, vals, i)
			return nil
		}
		v, err := item.AsProjection()
		if err != nil {
			return classifyProjectionWalkError(err)
		}
		if fn := unsafeScalarFunctionName(v); fn != "" {
			// Java rejects the call by NAME, during encapsulation:
			// "Unsupported operator IF". Report it here, where the name is in
			// hand. Dropping the slot instead leaves the projection with no
			// resolved Value, and the translator's later refusal can only say
			// `projection slot 0 has no resolved Value` — which names neither
			// the function nor the query's actual problem, and is the same
			// sentence an unrelated resolution gap produces.
			return api.NewError(api.ErrCodeUnsupportedQuery, "Unsupported operator "+fn)
		}
		aggSlots[i] = containsAggregate(v) // pre-rewrite: aggregate nodes still present
		if aggSlots[i] {
			return api.NewError(api.ErrCodeUnsupportedQuery,
				"aggregate expression reached a projection without an aggregate output owner")
		}
		vals[i] = v
		return nil
	})
	if err != nil {
		return err
	}
	proj.ProjectedValues = vals
	proj.AggregateSlots = aggSlots
	return nil
}

// bindProjectionSourceRow binds a bare name that is no column but a FROM
// source to the row.
func bindProjectionSourceRow(resolver *expr.Resolver, proj *logical.LogicalProject, sq *selectQuery, vals []values.Value, i int) {
	// A bare name that is no column but a FROM source is the row.
	if i < len(sq.projItems) && !sq.projItems[i].isStar() && sq.projItems[i].col.bound == nil && !sq.projItems[i].col.qualified {
		if v, err := resolver.ResolveIdentifier(semantic.Identifier{}, semantic.FromNormalized(sq.projItems[i].col.bare)); err == nil {
			if row, ok := v.(*values.RecordConstructorValue); ok {
				vals[i] = row
				if i < len(proj.IsComputed) {
					proj.IsComputed[i] = true
				}
			}
		}
	}
}

// classifyProjectionWalkError returns the error a failed projection walk
// surfaces, or nil when the slot is left unresolved.
func classifyProjectionWalkError(err error) error {
	var apiErr *api.Error
	if errors.As(err, &apiErr) {
		return err
	}
	var corrErr *CorrelatedExistsError
	if errors.As(err, &corrErr) {
		// Route through the SAME classifier the WHERE-EXISTS path uses so a
		// GENUINE resolution failure in the ON (missing column/source) reports
		// 42703/42702 and only a DELIBERATE Unsupported decline reports 0A000 —
		// the projected and WHERE forms then agree on the SQLSTATE.
		if mapped := mapPredicateWalkError(err); mapped != nil {
			return mapped
		}
		return api.NewError(api.ErrCodeUnsupportedOperation, corrErr.Error())
	}
	// RFC-141 R4 (P1b): a SELECT item with a NESTED EXISTS is not
	// foldable; reject cleanly rather than fall through to the text path
	// (which would evaluate the ExistsValue with a dead binding → wrong).
	var nestedExists *expr.NestedExistsProjectionError
	if errors.As(err, &nestedExists) {
		return api.NewError(api.ErrCodeUnsupportedQuery, nestedExists.Error())
	}
	// A resolved expression's semantic failure is not an unsupported
	// syntax decline. Preserve it instead of leaving an empty value slot.
	if mapped := mapPredicateWalkError(err); mapped != nil {
		return mapped
	}
	return nil
}

// unsafeScalarFunctionName returns the name of the first scalar function in v
// that Java's Cascades planner has no catalogue entry for, or "" when the whole
// tree is supported.
//
// It reports the NAME rather than a bool because that name is the whole
// rejection Java gives ("Unsupported operator IF"), and a caller that only
// learns "unsupported" has to drop the slot and let something downstream
// report a projection with no resolved Value — which names neither the
// function nor anything the user can act on.
func unsafeScalarFunctionName(v values.Value) string {
	var unsupported string
	values.WalkValue(v, func(node values.Value) bool {
		if sf, ok := node.(*values.ScalarFunctionValue); ok {
			if !cascadesSafeScalarFunction(sf.FuncName) {
				unsupported = sf.FuncName
				return false
			}
		}
		return true
	})
	return unsupported
}

func cascadesSafeScalarFunction(name string) bool {
	return values.IsCascadesSafeScalarFunction(name)
}

func findProjection(op logical.LogicalOperator) *logical.LogicalProject {
	for cur := op; cur != nil; {
		if p, ok := cur.(*logical.LogicalProject); ok {
			return p
		}
		ch := cur.Children()
		if len(ch) != 1 {
			return nil
		}
		cur = ch[0]
	}
	return nil
}

// colBareOrName: the structured bare segment, or the whole name as one
// opaque label for computed/rebased entries — never a dot split.
func colBareOrName(c projCol) string {
	if c.bare != "" {
		return c.bare
	}
	return c.name
}
