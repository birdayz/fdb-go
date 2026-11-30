// Portions derived from FoundationDB Record Layer (ComparisonRange.java,
// MatchInfo.java, ObjectValue.java, ValueCompensation.java, and others),
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2020 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2024 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"sort"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// quantifierPartialMatch records one branch selected from the Cartesian
// product of compatible child PartialMatches.
type quantifierPartialMatch struct {
	quantifier   expressions.Quantifier
	partialMatch PartialMatch
}

// tryMergeRegularMatchInfo is the Go counterpart of Java
// RegularMatchInfo.tryMerge. It combines child metadata with the metadata
// produced at the current expression, rejecting conflicts instead of silently
// choosing one branch.
func tryMergeRegularMatchInfo(
	bindingAliasMap *AliasMap,
	children []quantifierPartialMatch,
	parameterBindingMap map[values.CorrelationIdentifier]*predicates.ComparisonRange,
	predicateMap *PredicateMultiMap,
	maxMatchMap *MaxMatchMap,
	additionalGroupByMappings *GroupByMappings,
	rollUpToGroupingValues []values.Value,
	additionalPlanConstraint *QueryPlanConstraint,
) (*RegularMatchInfo, bool) {
	return tryMergeRegularMatchInfoWithPrimaryKeyDistinct(
		bindingAliasMap,
		children,
		parameterBindingMap,
		predicateMap,
		maxMatchMap,
		additionalGroupByMappings,
		rollUpToGroupingValues,
		additionalPlanConstraint,
		false,
	)
}

// tryMergeRegularMatchInfoWithPrimaryKeyDistinct is the node-local merge path
// for semantic mappings that require a primary-key distinct repair. The flag
// is supplied by the current expression only; child flags must not leak into a
// parent whose own mapping preserves cardinality.
func tryMergeRegularMatchInfoWithPrimaryKeyDistinct(
	bindingAliasMap *AliasMap,
	children []quantifierPartialMatch,
	parameterBindingMap map[values.CorrelationIdentifier]*predicates.ComparisonRange,
	predicateMap *PredicateMultiMap,
	maxMatchMap *MaxMatchMap,
	additionalGroupByMappings *GroupByMappings,
	rollUpToGroupingValues []values.Value,
	additionalPlanConstraint *QueryPlanConstraint,
	requiresPrimaryKeyDistinct bool,
) (*RegularMatchInfo, bool) {
	if bindingAliasMap == nil {
		bindingAliasMap = EmptyAliasMap()
	}
	if !validateMergeChildren(bindingAliasMap, children) {
		return nil, false
	}

	mergedParameters, ok := mergeChildParameterBindings(children, parameterBindingMap)
	if !ok {
		return nil, false
	}

	regularChildren := make([]quantifierPartialMatch, 0, len(children))
	for _, child := range children {
		if child.quantifier.Kind() == expressions.QuantifierForEach ||
			child.quantifier.Kind() == expressions.QuantifierPhysical {
			regularChildren = append(regularChildren, child)
		}
	}

	var orderingParts []*MatchedOrderingPart
	if len(regularChildren) == 1 {
		orderingParts = regularChildren[0].partialMatch.
			GetMatchInfo().
			GetMatchedOrderingParts()
	}

	groupByMappings, ok := pullUpAndMergeGroupByMappings(
		bindingAliasMap,
		children,
		additionalGroupByMappings,
	)
	if !ok {
		return nil, false
	}

	resolvedRollUp, ok := resolveMergedRollUp(rollUpToGroupingValues, regularChildren)
	if !ok {
		return nil, false
	}

	mi := newRegularMatchInfo(
		mergedParameters,
		bindingAliasMap,
		predicateMap,
		orderingParts,
		maxMatchMap,
		groupByMappings,
		resolvedRollUp,
		additionalPlanConstraint,
		requiresPrimaryKeyDistinct,
	)
	for _, child := range children {
		mi.SetChildPartialMatch(
			child.quantifier.GetAlias(),
			child.partialMatch,
		)
	}
	return mi, true
}

// validateMergeChildren reports whether the children bind distinct, mapped
// aliases to distinct partial matches.
func validateMergeChildren(bindingAliasMap *AliasMap, children []quantifierPartialMatch) bool {
	seenAliases := make(map[values.CorrelationIdentifier]struct{}, len(children))
	seenChildren := make(map[*PartialMatchImpl]struct{}, len(children))
	for _, child := range children {
		alias := child.quantifier.GetAlias()
		if _, duplicate := seenAliases[alias]; duplicate {
			return false
		}
		seenAliases[alias] = struct{}{}
		if _, bound := bindingAliasMap.GetTargetOrEmpty(alias); !bound {
			return false
		}
		childImpl, ok := child.partialMatch.(*PartialMatchImpl)
		if !ok {
			return false
		}
		if _, duplicate := seenChildren[childImpl]; duplicate {
			return false
		}
		seenChildren[childImpl] = struct{}{}
	}
	return true
}

// mergeChildParameterBindings merges the children's parameter bindings with
// the node's own.
func mergeChildParameterBindings(
	children []quantifierPartialMatch,
	parameterBindingMap map[values.CorrelationIdentifier]*predicates.ComparisonRange,
) (map[values.CorrelationIdentifier]*predicates.ComparisonRange, bool) {
	parameterMaps := make(
		[]map[values.CorrelationIdentifier]*predicates.ComparisonRange,
		0,
		len(children)+1,
	)
	for _, child := range children {
		if child.partialMatch == nil ||
			child.partialMatch.GetRegularMatchInfo() == nil {
			return nil, false
		}
		parameterMaps = append(
			parameterMaps,
			child.partialMatch.GetRegularMatchInfo().GetParameterBindingMap(),
		)
	}
	parameterMaps = append(parameterMaps, parameterBindingMap)
	return tryMergeParameterBindings(parameterMaps...)
}

// resolveMergedRollUp resolves the roll-up grouping values of a merge: the
// node's own, or the single one a regular child carries.
func resolveMergedRollUp(
	rollUpToGroupingValues []values.Value,
	regularChildren []quantifierPartialMatch,
) ([]values.Value, bool) {
	resolvedRollUp := rollUpToGroupingValues
	if rollUpToGroupingValues != nil {
		for _, child := range regularChildren {
			if child.partialMatch.GetRegularMatchInfo().
				GetRollUpToGroupingValues() != nil {
				return nil, false
			}
		}
	} else {
		for _, child := range regularChildren {
			childRollUp := child.partialMatch.GetRegularMatchInfo().
				GetRollUpToGroupingValues()
			if childRollUp == nil {
				continue
			}
			if resolvedRollUp != nil {
				return nil, false
			}
			resolvedRollUp = childRollUp
		}
	}
	return resolvedRollUp, true
}

// tryMergeParameterBindings intersects parameter ranges from every child and
// the current expression. A residual/conflicting merge rejects only this
// child branch; another branch may still be viable.
func tryMergeParameterBindings(
	parameterMaps ...map[values.CorrelationIdentifier]*predicates.ComparisonRange,
) (map[values.CorrelationIdentifier]*predicates.ComparisonRange, bool) {
	result := make(map[values.CorrelationIdentifier]*predicates.ComparisonRange)
	for _, parameterMap := range parameterMaps {
		for alias, incoming := range parameterMap {
			if incoming == nil {
				return nil, false
			}
			existing, ok := result[alias]
			if !ok {
				result[alias] = incoming
				continue
			}
			merged, ok := mergeComparisonRanges(existing, incoming)
			if !ok {
				return nil, false
			}
			result[alias] = merged
		}
	}
	return result, true
}

// mergeComparisonRanges merges the ranges two child branches bound to ONE
// parameter alias — Java's tryMergeParameterBindings, which merges through
// ComparisonRange.merge(ComparisonRange). Java's merge is total and carries
// its residuals; this caller cannot carry them ACROSS QUANTIFIER BOUNDARIES
// (a PartialMatch has no channel for a filter predicate that belongs to a
// sibling branch), so it fails closed on a non-empty residual list — the
// index candidate Java would keep (equality seek plus a residual filter) is
// not produced. Wrong plan, never wrong rows. Same-quantifier conjunctions do
// not come through here: they are folded into one range before binding
// (foldPlaceholderBindings), which is where Java's residuals ARE carried.
// Threading residuals through MatchInfo for the cross-quantifier case is the
// remaining scope of the ComparisonRange.MergeResult entry in TODO.md; the
// rejecting arms are pinned in
// TestMergeComparisonRanges_EqualityInequalityRejectsUnlikeJava.
func mergeComparisonRanges(
	left, right *predicates.ComparisonRange,
) (*predicates.ComparisonRange, bool) {
	if left == nil || right == nil {
		return nil, false
	}
	if partialMatchComparisonRangesEqual(left, right) {
		return left, true
	}
	merged := left.MergeRange(right)
	if !merged.Complete() {
		return nil, false
	}
	return merged.Range, true
}

// pullUpGroupByValue is the group-metadata-only counterpart of Java
// Value.pullUp(..., constantAliases, upperBaseAlias). Constant expressions
// retain their identity and override ordinary pull-up results, matching
// MatchConstantValueRule's last-yield-wins behavior. The general PullUpValue
// API intentionally remains unchanged because its other callers do not carry
// this constant-alias context.
//
// ok=false means the one-result Go representation encountered an ambiguous or
// unsafe pull-up and the metadata merge must fail closed. A nil value with
// ok=true is an ordinary unpullable value, which matched maps skip and
// unmatched maps handle according to their Java contract.
func pullUpGroupByValue(
	value values.Value,
	resultValue values.Value,
	upperAlias values.CorrelationIdentifier,
	constantAliases map[values.CorrelationIdentifier]struct{},
) (pulled values.Value, ok bool) {
	if groupPullUpValueIsConstant(value, constantAliases) {
		return value, true
	}
	if value == nil || resultValue == nil {
		return nil, true
	}

	if values.ValuesStructurallyEqual(value, resultValue) {
		return pullUpGroupByEqualResult(resultValue, upperAlias)
	}

	if result, isQOV := values.AsQuantifiedObjectValue(resultValue); isQOV {
		return rebaseGroupByValueOntoUpper(value, constantAliases, result.Correlation(), upperAlias)
	}

	switch result := resultValue.(type) {
	case *values.QuantifiedRecordValue:
		return rebaseGroupByValueOntoUpper(value, constantAliases, result.Alias, upperAlias)
	case *values.ObjectValue:
		// Java ObjectValue is a plain LeafValue, not a QuantifiedValue.
		// It has neither the quantified passthrough shortcut nor a
		// pull-up matcher rule.
		return nil, true
	}

	compensations := collectGroupPullUpCompensations(value, resultValue)
	if len(compensations) == 0 {
		// Retain the legacy pull-up behavior for value kinds outside the
		// Java rules ported below. Record constructors and field values are
		// deliberately not special-cased here: their recursive rule
		// traversal must detect every result, including ambiguity, before a
		// one-result API can return.
		pulled, err := values.PullUpValue(value, resultValue, upperAlias)
		return pulled, err == nil
	}

	upperBase, err := values.NewQuantifiedObjectValue(
		upperAlias,
		resultValue.Type(),
	)
	if err != nil {
		return nil, false
	}
	return uniqueGroupPullUpCompensation(compensations, upperBase)
}

// pullUpGroupByEqualResult pulls up a value structurally equal to the result.
func pullUpGroupByEqualResult(
	resultValue values.Value,
	upperAlias values.CorrelationIdentifier,
) (pulled values.Value, ok bool) {
	if quantifiedRecord, ok := resultValue.(*values.QuantifiedRecordValue); ok {
		// QuantifiedRecordValue's top-level QuantifiedValue.pullUp
		// shortcut translates the alias while preserving the concrete
		// queried-record carrier. The generic MatchValue rule would
		// instead produce a QuantifiedObjectValue.
		aliases, err := values.NewAliasMap([]values.AliasPair{{
			Source: quantifiedRecord.Alias,
			Target: upperAlias,
		}})
		if err != nil {
			return nil, false
		}
		// Checked, because `nil, true` in this function is the LEGITIMATE
		// "no pull-up available" answer: a rebase that failed would return
		// exactly that and be read as a lawful decline by the caller.
		rebased, rebaseErr := values.RebaseValueChecked(quantifiedRecord, aliases)
		if rebaseErr != nil {
			return nil, false
		}
		return rebased, true
	}
	qov, err := values.NewQuantifiedObjectValue(
		upperAlias,
		resultValue.Type(),
	)
	return qov, err == nil
}

// rebaseGroupByValueOntoUpper rebases a value correlated only to the result
// alias (and the constant aliases) onto the upper alias.
func rebaseGroupByValueOntoUpper(
	value values.Value,
	constantAliases map[values.CorrelationIdentifier]struct{},
	resultAlias values.CorrelationIdentifier,
	upperAlias values.CorrelationIdentifier,
) (pulled values.Value, ok bool) {
	if containsUnanchoredFieldValue(value) {
		return nil, true
	}
	allowedAliases := copyCorrelationSet(constantAliases)
	allowedAliases[resultAlias] = struct{}{}
	if !correlationSetContainsAll(
		allowedAliases,
		values.GetCorrelatedToOfValue(value),
	) {
		return nil, true
	}
	aliases, err := values.NewAliasMap([]values.AliasPair{{
		Source: resultAlias,
		Target: upperAlias,
	}})
	if err != nil {
		return nil, false
	}
	rebased, rebaseErr := values.RebaseValueChecked(value, aliases)
	if rebaseErr != nil {
		return nil, false
	}
	return rebased, true
}

// uniqueGroupPullUpCompensation applies every compensation to the upper base
// and returns the single distinct result; more than one fails closed.
func uniqueGroupPullUpCompensation(
	compensations []groupPullUpCompensation,
	upperBase values.Value,
) (values.Value, bool) {
	var unique []values.Value
	for _, compensation := range compensations {
		candidate := compensation(upperBase)
		if candidate == nil {
			continue
		}
		duplicate := false
		for _, existing := range unique {
			if values.ValuesStructurallyEqual(existing, candidate) {
				duplicate = true
				break
			}
		}
		if duplicate {
			continue
		}
		unique = append(unique, candidate)
		if len(unique) > 1 {
			// Java retains every compensation in a multimap and the
			// MatchInfo consumers require exactly one. Reject instead of
			// selecting an arbitrary constructor path.
			return nil, false
		}
	}
	if len(unique) == 0 {
		return nil, true
	}
	return unique[0], true
}

// groupPullUpCompensation is the direct Go counterpart of Java's
// ValueCompensation. It rewrites the upper result value through the path that
// exposed a requested lower value.
type groupPullUpCompensation func(values.Value) values.Value

func collectGroupPullUpCompensations(
	requested values.Value,
	result values.Value,
) []groupPullUpCompensation {
	if requested == nil || result == nil {
		return nil
	}
	if values.ValuesStructurallyEqual(requested, result) {
		return []groupPullUpCompensation{
			func(upper values.Value) values.Value { return upper },
		}
	}
	if resultField, isField := values.AsFieldValue(result); isField {
		// MatchOrCompensateFieldValueRule also consumes a field
		// compensation produced by the result's child. The most important
		// form is field(record{x: lower}, x): simplify the constructor
		// projection first, then compare canonical ordinal paths.
		if simplified := values.SimplifyValue(result); simplified != result {
			return collectGroupPullUpCompensations(requested, simplified)
		}
		return collectGroupFieldCompensations(requested, resultField)
	}

	switch result := result.(type) {
	case *values.RecordConstructorValue:
		return collectRecordConstructorCompensations(requested, result)

	default:
		return collectQuantifiedResultCompensations(requested, result)
	}
}

// collectGroupFieldCompensations is the field-result arm of
// collectGroupPullUpCompensations once the result's constructor projection has
// been simplified away.
func collectGroupFieldCompensations(
	requested values.Value,
	resultField values.FieldValue,
) []groupPullUpCompensation {
	requestedField, ok := values.AsFieldValue(requested)
	if !ok {
		return nil
	}
	resultBase, resultPath, resultOK := decomposeGroupFieldPath(resultField)
	requestedBase, requestedPath, requestedOK := decomposeGroupFieldPath(requestedField)
	if !resultOK || !requestedOK || resultBase == nil ||
		!values.ValuesStructurallyEqual(resultBase, requestedBase) {
		return nil
	}
	suffix, prefixOK := stripGroupFieldPathPrefix(requestedPath, resultPath)
	if !prefixOK {
		return nil
	}
	return []groupPullUpCompensation{
		func(upper values.Value) values.Value {
			return applyGroupFieldPath(upper, suffix, requested.Type())
		},
	}
}

// collectRecordConstructorCompensations pulls the requested value up through
// each field of a record-constructor result.
func collectRecordConstructorCompensations(
	requested values.Value,
	result *values.RecordConstructorValue,
) []groupPullUpCompensation {
	var compensations []groupPullUpCompensation
	for ordinal, field := range result.Fields {
		childCompensations := collectGroupPullUpCompensations(
			requested,
			field.Value,
		)
		for _, childCompensation := range childCompensations {
			fieldName := field.Name
			fieldOrdinal := ordinal
			fieldType := field.Value.Type()
			downstream := childCompensation
			compensations = append(
				compensations,
				func(upper values.Value) values.Value {
					fieldValue := applyGroupFieldPath(
						upper,
						[]groupFieldPathStep{{
							field:    fieldName,
							ordinal:  fieldOrdinal,
							resolved: true,
						}},
						fieldType,
					)
					return downstream(fieldValue)
				},
			)
		}
	}
	return compensations
}

// collectQuantifiedResultCompensations pulls the requested value up through a
// quantified-object result; any other result shape yields no compensation.
func collectQuantifiedResultCompensations(
	requested values.Value,
	result values.Value,
) []groupPullUpCompensation {
	resultQOV, isResultQOV := values.AsQuantifiedObjectValue(result)
	if !isResultQOV {
		return nil
	}
	if requestedField, ok := values.AsFieldValue(requested); ok {
		requestedBase, requestedPath, pathOK := decomposeGroupFieldPath(requestedField)
		if !pathOK ||
			requestedBase == nil ||
			!values.ValuesStructurallyEqual(result, requestedBase) {
			return nil
		}
		return []groupPullUpCompensation{
			func(upper values.Value) values.Value {
				return applyGroupFieldPath(
					upper,
					requestedPath,
					requested.Type(),
				)
			},
		}
	}
	if _, isQuantifiedObject := values.AsQuantifiedObjectValue(requested); isQuantifiedObject {
		return nil
	}
	correlatedTo := values.GetCorrelatedToOfValue(requested)
	if len(correlatedTo) != 1 {
		return nil
	}
	if _, matchesResultAlias := correlatedTo[resultQOV.Correlation()]; !matchesResultAlias {
		return nil
	}
	return []groupPullUpCompensation{
		func(upper values.Value) values.Value {
			translation := values.NewTranslationMapBuilder().
				When(resultQOV.Correlation()).
				Then(func(
					_ values.CorrelationIdentifier,
					_ values.Value,
				) values.Value {
					return upper
				}).
				Build()
			return values.TranslateCorrelations(requested, translation)
		},
	}
}

type groupFieldPathStep struct {
	field    string
	ordinal  int
	resolved bool
}

// decomposeGroupFieldPath normalizes Go's canonical fused FieldValue and its
// legacy chained form into one root-to-leaf path. Childless fields remain
// unsafe here: an exact match can still be pulled through an explicitly known
// constructor output, but prefix arithmetic without a base could conflate two
// sources.
func decomposeGroupFieldPath(
	field values.FieldValue,
) (values.Value, []groupFieldPathStep, bool) {
	if field == nil || field.ChildValue() == nil || field.Path() == nil {
		return nil, nil, false
	}
	pathView := field.Path()
	if pathView.Len() == 0 {
		return nil, nil, false
	}
	path := make([]groupFieldPathStep, 0, pathView.Len())
	for i, ordinal := range pathView.Ordinals() {
		accessor, ok := pathView.Accessor(i)
		if !ok {
			return nil, nil, false
		}
		name, _ := accessor.DisplayName()
		path = append(path, groupFieldPathStep{
			field:    name,
			ordinal:  ordinal,
			resolved: true,
		})
	}
	return field.ChildValue(), path, true
}

func stripGroupFieldPathPrefix(
	path []groupFieldPathStep,
	prefix []groupFieldPathStep,
) ([]groupFieldPathStep, bool) {
	if len(prefix) > len(path) {
		return nil, false
	}
	for i := range prefix {
		if prefix[i].resolved != path[i].resolved {
			return nil, false
		}
		if prefix[i].resolved {
			if prefix[i].ordinal != path[i].ordinal {
				return nil, false
			}
			continue
		}
		if prefix[i].field != path[i].field {
			return nil, false
		}
	}
	return path[len(prefix):], true
}

func applyGroupFieldPath(
	base values.Value,
	path []groupFieldPathStep,
	resultType values.Type,
) values.Value {
	if len(path) == 0 {
		return base
	}
	ordinals := make([]int, len(path))
	for i, step := range path {
		if !step.resolved || step.ordinal < 0 {
			return nil
		}
		ordinals[i] = step.ordinal
	}
	resolved, err := values.ResolveFieldOrdinals(base, ordinals)
	if err != nil || !sameExactType(resolved.Type(), resultType) {
		return nil
	}
	return resolved
}

func groupPullUpValueIsConstant(
	value values.Value,
	constantAliases map[values.CorrelationIdentifier]struct{},
) bool {
	if value == nil ||
		!correlationSetContainsAll(
			constantAliases,
			values.GetCorrelatedToOfValue(value),
		) {
		return false
	}
	allowed := true
	values.WalkValue(value, func(node values.Value) bool {
		switch node.(type) {
		case *values.AggregateValue,
			*values.IndexOnlyAggregateValue,
			*values.QueriedValue:
			allowed = false
			return false
		default:
			if _, ok := values.AsFieldValue(node); ok {
				return true
			}
			return true
		}
	})
	return allowed
}

func containsUnanchoredFieldValue(value values.Value) bool {
	// Every admitted RFC-232 FieldValue is QOV-rooted by construction.
	return false
}

// composeQueryPlanConstraints produces a deterministic conjunction, omitting
// tautologies so nil and explicit TRUE have the same effective semantics.
func composeQueryPlanConstraints(
	constraints ...*QueryPlanConstraint,
) *QueryPlanConstraint {
	var conjuncts []predicates.QueryPredicate
	for _, constraint := range constraints {
		if constraint == nil || constraint.IsTautology() {
			continue
		}
		conjuncts = append(conjuncts, constraint.GetPredicate())
	}
	if len(conjuncts) == 0 {
		return Tautology()
	}
	if len(conjuncts) == 1 {
		return NewQueryPlanConstraint(conjuncts[0])
	}
	return NewQueryPlanConstraint(predicates.NewAnd(conjuncts...))
}

// sortedChildAliases keeps effective-constraint construction independent of
// Go map iteration order.
func sortedChildAliases(
	children map[values.CorrelationIdentifier]PartialMatch,
) []values.CorrelationIdentifier {
	aliases := make([]values.CorrelationIdentifier, 0, len(children))
	for alias := range children {
		aliases = append(aliases, alias)
	}
	sort.Slice(aliases, func(i, j int) bool {
		return aliases[i].Name() < aliases[j].Name()
	})
	return aliases
}
