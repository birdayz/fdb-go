// Portions derived from FoundationDB Record Layer (
// ImplementNestedLoopJoinRule.java, FieldValue.java, PartitionSelectRule.java,
// RewriteOuterJoinRule.java, and others),
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2021 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"fmt"
	"slices"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
)

// retainedWindowTypesAt returns the exact types of the sources a selected
// plan's layout retains INSIDE its row under `alias`. They are the readings at
// that correlation which are NOT the row, and they are what keeps a
// same-spelled retained source from looking like a second, irreconcilable
// declaration of the row itself.
//
// A nil layout yields nothing, which restores the pre-layout behaviour: every
// QOV at the alias is then a row candidate.
func retainedWindowTypesAt(
	layout values.OrdinalLayout,
	alias values.CorrelationIdentifier,
) []values.Type {
	if layout == nil {
		return nil
	}
	var out []values.Type
	for _, source := range layout.WindowSources() {
		if source == nil || source.Correlation() != alias {
			continue
		}
		out = append(out, source.FlowedType())
	}
	return out
}

// translatePredicateLogicalSource retargets a logical source declaration recovered
// from predicates to its selected physical edge: their root record identities may
// differ even when ordinal paths and leaf types agree.
//
// retainedWindows identifies sources retained inside the row under the same alias.
// For `FROM t, t.arr AS x, x.sub AS y`, QOV(Y, row).ID and QOV(Y, INT) are distinct:
// retarget the row, but preserve the retained scalar element's exact type.
func translatePredicateLogicalSource(
	preds []predicates.QueryPredicate,
	alias values.CorrelationIdentifier,
	target values.QuantifiedObjectValue,
	retainedWindows []values.Type,
) ([]predicates.QueryPredicate, error) {
	isRetainedWindow := func(root values.QuantifiedObjectValue) bool {
		for _, window := range retainedWindows {
			if window != nil && values.FlowedTypeEquals(root, window) {
				return true
			}
		}
		return false
	}
	var declaration values.QuantifiedObjectValue
	var conflicting values.QuantifiedObjectValue
	for predicateIndex, predicate := range preds {
		_, err := predicates.TransformEmbeddedValuesChecked(
			predicate,
			func(value values.Value) (values.Value, error) {
				values.WalkValue(value, func(node values.Value) bool {
					if conflicting != nil {
						return false
					}
					root, ok := values.AsQuantifiedObjectValue(node)
					if !ok || root.Correlation() != alias || isRetainedWindow(root) {
						return true
					}
					if declaration == nil {
						declaration = root
						return true
					}
					if !values.FlowedTypesEqual(declaration, root) {
						// Stop this Value walk; the error is returned after it.
						conflicting = root
						return false
					}
					return true
				})
				return value, nil
			},
		)
		if err != nil {
			return nil, fmt.Errorf("predicate %d logical source scan: %w", predicateIndex, err)
		}
		if conflicting != nil {
			return nil, fmt.Errorf(
				"predicate logical source %s has conflicting exact types %s and %s",
				alias.Name(), declaration.FlowedType(), conflicting.FlowedType(),
			)
		}
	}
	if declaration == nil {
		return append([]predicates.QueryPredicate(nil), preds...), nil
	}
	translated := make([]predicates.QueryPredicate, len(preds))
	for i, predicate := range preds {
		var err error
		translated[i], err = predicates.TransformEmbeddedValuesChecked(
			predicate,
			func(value values.Value) (values.Value, error) {
				return values.TranslateLogicalSourceRoot(value, declaration, target)
			},
		)
		if err != nil {
			return nil, fmt.Errorf("predicate %d logical source %s: %w", i, alias.Name(), err)
		}
	}
	return translated, nil
}

// normalizeCorrelatedExplodeCollectionPlan retargets the collection program of
// a correlated physical Explode onto the exact runtime row type that its
// enclosing FlatMap binds for sourceAlias. Logical UNNEST keeps the storage
// record's nominal name (T1), while the selected physical scan publishes the
// executor carrier for the same row (normally anonymous). Once runtime binding
// admission is exact, leaving the collection on the logical declaration makes
// T1.ARR unbindable even though every resolved ordinal and leaf type agrees.
//
// This walk is deliberately narrow. Explode owns the correlation-bearing
// program; PredicatesFilter is the one transparent wrapper produced for a
// filtered WITH ORDINALITY leg. Other plans are unchanged. The checked logical
// source bridge permits only top-level record-name normalization with the same
// alias, complete ordinal path, and exact leaf types.
func normalizeCorrelatedExplodeCollectionPlan(
	plan plans.RecordQueryPlan,
	sourceAlias values.CorrelationIdentifier,
	target values.QuantifiedObjectValue,
) (plans.RecordQueryPlan, bool, error) {
	if plan == nil || sourceAlias.IsZero() || target == nil {
		return plan, false, nil
	}
	switch typed := plan.(type) {
	case *plans.RecordQueryExplodePlan:
		collection := typed.GetCollectionValue()
		normalized, err := values.TranslateLogicalSourceNameNormalization(
			collection, sourceAlias, target,
		)
		if err != nil {
			return nil, false, fmt.Errorf(
				"correlated Explode source %s: %w", sourceAlias.Name(), err,
			)
		}
		normalized, err = values.TranslateProjectionInputNameNormalizationToCorrelation(
			normalized, sourceAlias, target.FlowedType(),
		)
		if err != nil {
			return nil, false, fmt.Errorf(
				"correlated Explode projection input %s: %w", sourceAlias.Name(), err,
			)
		}
		if normalized == collection {
			return plan, false, nil
		}
		rebuilt, err := typed.WithCollection(normalized)
		if err != nil {
			return nil, false, err
		}
		return rebuilt, true, nil

	case *plans.RecordQueryPredicatesFilterPlan:
		inner, changed, err := normalizeCorrelatedExplodeCollectionPlan(
			typed.GetInner(), sourceAlias, target,
		)
		if err != nil || !changed {
			return plan, changed, err
		}
		rebuilt, err := plans.NewRecordQueryPredicatesFilterPlanWithAlias(
			inner, typed.GetPredicates(), typed.GetInnerAlias(),
		)
		if err != nil {
			return nil, false, err
		}
		return rebuilt, true, nil

	default:
		return plan, false, nil
	}
}

// normalizeCorrelatedScanComparisonPlan aligns correlated access programs with
// the selected outer carrier without admitting field, width, or type drift.
func normalizeCorrelatedScanComparisonPlan(
	plan plans.RecordQueryPlan,
	sourceAlias values.CorrelationIdentifier,
	target values.QuantifiedObjectValue,
) (plans.RecordQueryPlan, bool, error) {
	if plan == nil || sourceAlias.IsZero() || target == nil {
		return plan, false, nil
	}
	comparisonTransform := func(value values.Value) (values.Value, error) {
		return values.TranslateLogicalSourceNameNormalization(value, sourceAlias, target)
	}
	programTransform := func(value values.Value) (values.Value, error) {
		normalized, err := comparisonTransform(value)
		if err != nil {
			return nil, err
		}
		return values.TranslateProjectionInputNameNormalizationToCorrelation(
			normalized, sourceAlias, target.FlowedType(),
		)
	}
	return translateCorrelatedAccessPrograms(plan, comparisonTransform, programTransform)
}

// translateCorrelatedAccessPrograms translates scan ranges, filters and projections
// through selected child edges; relinking preserves their aliases, kinds and stages.
func translateCorrelatedAccessPrograms(
	plan plans.RecordQueryPlan,
	comparisonTransform, programTransform func(values.Value) (values.Value, error),
) (plans.RecordQueryPlan, bool, error) {
	if plan == nil {
		return nil, false, nil
	}
	plan, changed, err := translateCorrelatedChildPrograms(plan, comparisonTransform, programTransform)
	if err != nil {
		return nil, false, err
	}
	switch typed := plan.(type) {
	case *plans.RecordQueryScanPlan:
		comparisons, moved, err := translateCorrelatedComparisonRanges(typed.GetScanComparisons(), comparisonTransform)
		if err != nil {
			return nil, false, err
		}
		if moved {
			return typed.WithScanComparisons(comparisons), true, nil
		}
	case *plans.RecordQueryIndexPlan:
		comparisons, moved, err := translateCorrelatedComparisonRanges(typed.GetScanComparisons(), comparisonTransform)
		if err != nil {
			return nil, false, err
		}
		if moved {
			return typed.WithScanComparisons(comparisons), true, nil
		}
	case *plans.RecordQueryCoveringIndexPlan:
		// The index is a field, not a quantifier child (as in Java).
		index, ok := plans.IndexPlanOf(typed)
		if !ok {
			return nil, false, fmt.Errorf("correlated covering access has no index plan")
		}
		translated, moved, err := translateCorrelatedAccessPrograms(index, comparisonTransform, programTransform)
		if err != nil {
			return nil, false, err
		}
		if moved {
			return typed.WithIndexPlan(translated.(*plans.RecordQueryIndexPlan)), true, nil
		}
	case *plans.RecordQueryTextIndexPlan:
		translated, moved, err := translateCorrelatedTextIndexPlan(typed, comparisonTransform)
		if err != nil {
			return nil, false, err
		}
		if moved {
			return translated, true, nil
		}
	case *plans.RecordQueryMapPlan:
		// A query block's result, as Java's RecordQueryMapPlan translates its
		// result value with the rest of the plan.
		translated, err := programTransform(typed.GetResultValue())
		if err != nil {
			return nil, false, fmt.Errorf("correlated access map result: %w", err)
		}
		if translated != typed.GetResultValue() {
			rebuilt, err := plans.NewRecordQueryMapPlanFromQuantifier(typed.GetInnerQuantifier(), translated)
			return rebuilt, true, err
		}
	case *plans.RecordQueryPredicatesFilterPlan:
		translated, moved, err := translateCorrelatedAccessPredicates(typed.GetPredicates(), programTransform)
		if err != nil {
			return nil, false, err
		}
		if moved {
			rebuilt, err := plans.NewRecordQueryPredicatesFilterPlanWithAliasFromQuantifier(
				typed.GetQuantifiers()[0], translated, typed.GetInnerAlias(),
			)
			return rebuilt, true, err
		}
	case *plans.RecordQueryFilterPlan:
		translated, moved, err := translateCorrelatedAccessPredicates(typed.GetPredicates(), programTransform)
		if err != nil {
			return nil, false, err
		}
		if moved {
			rebuilt, err := plans.NewRecordQueryFilterPlanFromQuantifier(translated, typed.GetQuantifiers()[0])
			return rebuilt, true, err
		}
	}
	return plan, changed, nil
}

func translateCorrelatedChildPrograms(
	plan plans.RecordQueryPlan,
	comparisonTransform, programTransform func(values.Value) (values.Value, error),
) (plans.RecordQueryPlan, bool, error) {
	children, quantifiers := plan.GetChildren(), plan.GetQuantifiers()
	if len(children) != len(quantifiers) {
		return nil, false, fmt.Errorf("correlated access translation: %T has %d children and %d quantifiers",
			plan, len(children), len(quantifiers))
	}
	changed := false
	for i, child := range children {
		translated, childChanged, err := translateCorrelatedAccessPrograms(child, comparisonTransform, programTransform)
		if err != nil {
			return nil, false, err
		}
		if !childChanged {
			continue
		}
		stage := expressions.StageCanonical
		if ref := quantifiers[i].GetRangesOver(); ref != nil {
			stage = ref.Stage()
		}
		if !changed {
			// GetQuantifiers may return the plan's own storage.
			quantifiers = slices.Clone(quantifiers)
		}
		quantifiers[i] = expressions.RebuildQuantifier(quantifiers[i], expressions.FinalOfAtStage(translated, stage))
		changed = true
	}
	if !changed {
		return plan, false, nil
	}
	relinked, err := plan.WithQuantifiers(quantifiers)
	if err != nil {
		return nil, false, fmt.Errorf("correlated access translation relinking %T: %w", plan, err)
	}
	relinkedPlan, ok := relinked.(plans.RecordQueryPlan)
	if !ok {
		return nil, false, fmt.Errorf("correlated access translation relinking %T produced %T", plan, relinked)
	}
	return relinkedPlan, true, nil
}

func translateCorrelatedTextIndexPlan(
	typed *plans.RecordQueryTextIndexPlan,
	comparisonTransform func(values.Value) (values.Value, error),
) (plans.RecordQueryPlan, bool, error) {
	scan := typed.GetTextScan()
	suffix, moved, err := translateCorrelatedComparisonRanges(scan.Suffix, comparisonTransform)
	if err != nil {
		return nil, false, err
	}
	scan.Suffix = suffix
	var operands []*values.Value
	for i := range scan.Grouping {
		operands = append(operands, &scan.Grouping[i])
	}
	if scan.Predicate != nil && scan.Predicate.Operand != nil {
		operands = append(operands, &scan.Predicate.Operand)
	}
	for _, operand := range operands {
		translated, err := comparisonTransform(*operand)
		if err != nil {
			return nil, false, fmt.Errorf("correlated text scan operand: %w", err)
		}
		if translated != *operand {
			*operand, moved = translated, true
		}
	}
	if !moved {
		return nil, false, nil
	}
	return typed.WithTextScan(scan), true, nil
}

func translateCorrelatedAccessPredicates(
	original []predicates.QueryPredicate,
	transform func(values.Value) (values.Value, error),
) ([]predicates.QueryPredicate, bool, error) {
	translated := make([]predicates.QueryPredicate, len(original))
	changed := false
	for i, predicate := range original {
		var err error
		translated[i], err = predicates.TransformEmbeddedValuesChecked(predicate, transform)
		if err != nil {
			return nil, false, fmt.Errorf("correlated access predicate %d: %w", i, err)
		}
		changed = changed || translated[i] != predicate
	}
	return translated, changed, nil
}

// normalizeCorrelatedScanComparisonPlanForOuterLayout normalizes every exact
// outer object which the selected FlatMap input can bind at runtime. The whole
// outer row is bound under bindingAlias, while a gathered/materialized join may
// additionally retain buried source windows (for example PA and B inside
// B$BOX). Correlated scan comparisons can read either namespace. Restricting
// normalization to bindingAlias leaves a nominal PA QOV beside the selected
// anonymous PA window and the exact runtime binder correctly rejects it.
//
// Each rewrite still uses normalizeCorrelatedScanComparisonPlan's checked
// top-level-name bridge. The selected layout is only the target authority; it
// does not authorize foreign aliases, narrower windows, path drift, or leaf
// type drift.
func normalizeCorrelatedScanComparisonPlanForOuterLayout(
	plan plans.RecordQueryPlan,
	bindingAlias values.CorrelationIdentifier,
	bindingTarget values.QuantifiedObjectValue,
	outerLayout values.OrdinalLayout,
) (plans.RecordQueryPlan, bool, error) {
	if plan == nil || bindingAlias.IsZero() || bindingTarget == nil || outerLayout == nil {
		return plan, false, nil
	}
	normalized, changed, err := normalizeCorrelatedScanComparisonPlan(
		plan, bindingAlias, bindingTarget,
	)
	if err != nil {
		return nil, false, err
	}
	for _, source := range outerLayout.WindowSources() {
		if source == nil || source.Correlation().IsZero() {
			continue
		}
		var sourceChanged bool
		normalized, sourceChanged, err = normalizeCorrelatedScanComparisonPlan(
			normalized, source.Correlation(), source,
		)
		if err != nil {
			return nil, false, fmt.Errorf(
				"correlated retained source %s comparison: %w",
				source.Correlation().Name(), err,
			)
		}
		changed = changed || sourceChanged
	}
	return normalized, changed, nil
}

// normalizeCorrelatedPredicatesForOuterLayout is the predicate twin of
// normalizeCorrelatedScanComparisonPlanForOuterLayout. It retargets logical
// top-level record names onto the complete row binding and every exact retained
// source the selected outer layout will install. Collision handling runs first,
// so a fresh whole-row binding and an authored retained-source alias are
// disjoint before this walk; no correlation-only choice is made here.
func normalizeCorrelatedPredicatesForOuterLayout(
	preds []predicates.QueryPredicate,
	bindingAlias values.CorrelationIdentifier,
	bindingTarget values.QuantifiedObjectValue,
	outerLayout values.OrdinalLayout,
) ([]predicates.QueryPredicate, bool, error) {
	if len(preds) == 0 || bindingAlias.IsZero() || bindingTarget == nil || outerLayout == nil {
		return preds, false, nil
	}
	normalized := append([]predicates.QueryPredicate(nil), preds...)
	changed := false
	for i, predicate := range preds {
		if predicate == nil {
			continue
		}
		rebuilt, err := predicates.TransformEmbeddedValuesChecked(
			predicate,
			func(value values.Value) (values.Value, error) {
				return values.TranslateLogicalSourceNameNormalization(
					value, bindingAlias, bindingTarget,
				)
			},
		)
		if err != nil {
			return nil, false, fmt.Errorf(
				"correlated predicate %d whole-row normalization: %w", i, err,
			)
		}
		for _, source := range outerLayout.WindowSources() {
			if source == nil || source.Correlation().IsZero() {
				continue
			}
			rebuilt, err = predicates.TransformEmbeddedValuesChecked(
				rebuilt,
				func(value values.Value) (values.Value, error) {
					return values.TranslateLogicalSourceNameNormalization(
						value, source.Correlation(), source,
					)
				},
			)
			if err != nil {
				return nil, false, fmt.Errorf(
					"correlated predicate %d retained source %s normalization: %w",
					i, source.Correlation().Name(), err,
				)
			}
		}
		if rebuilt != predicate {
			normalized[i] = rebuilt
			changed = true
		}
	}
	return normalized, changed, nil
}

// normalizeCorrelatedValueForOuterLayout applies the same exact, name-only
// phase bridge to one executable Value program. Existential result programs
// are evaluated in the outer FlatMap context just like correlated predicates;
// leaving a logical RECORD root there while the selected window publishes ELEM
// would make a projected retained field unbindable even when no predicate reads
// that source.
func normalizeCorrelatedValueForOuterLayout(
	value values.Value,
	bindingAlias values.CorrelationIdentifier,
	bindingTarget values.QuantifiedObjectValue,
	outerLayout values.OrdinalLayout,
) (values.Value, error) {
	if value == nil || bindingAlias.IsZero() || bindingTarget == nil || outerLayout == nil {
		return value, nil
	}
	normalized, err := values.TranslateLogicalSourceNameNormalization(
		value, bindingAlias, bindingTarget,
	)
	if err != nil {
		return nil, fmt.Errorf("existential result whole-row normalization: %w", err)
	}
	for _, source := range outerLayout.WindowSources() {
		if source == nil || source.Correlation().IsZero() {
			continue
		}
		normalized, err = values.TranslateLogicalSourceNameNormalization(
			normalized, source.Correlation(), source,
		)
		if err != nil {
			return nil, fmt.Errorf(
				"existential result retained source %s normalization: %w",
				source.Correlation().Name(), err,
			)
		}
	}
	return normalized, nil
}

func translateCorrelatedComparisonRanges(
	ranges []*predicates.ComparisonRange,
	transform func(values.Value) (values.Value, error),
) ([]*predicates.ComparisonRange, bool, error) {
	normalized := make([]*predicates.ComparisonRange, len(ranges))
	changed := false
	for i, comparisonRange := range ranges {
		if comparisonRange == nil || comparisonRange.IsEmpty() {
			normalized[i] = comparisonRange
			continue
		}
		var comparisons []*predicates.Comparison
		if comparisonRange.IsEquality() {
			comparisons = []*predicates.Comparison{comparisonRange.GetEqualityComparison()}
		} else {
			comparisons = comparisonRange.GetInequalityComparisons()
		}
		rebuilt := predicates.EmptyComparisonRange()
		rangeChanged := false
		for _, comparison := range comparisons {
			normalizedComparison := comparison
			if comparison != nil && comparison.Operand != nil {
				normalizedOperand, err := transform(comparison.Operand)
				if err != nil {
					return nil, false, fmt.Errorf("comparison %d operand: %w", i, err)
				}
				if normalizedOperand != comparison.Operand {
					copyOfComparison := *comparison
					copyOfComparison.Operand = normalizedOperand
					normalizedComparison = &copyOfComparison
					rangeChanged = true
				}
			}
			merged := rebuilt.Merge(normalizedComparison)
			if !merged.Complete() {
				return nil, false, fmt.Errorf(
					"comparison %d could not be rebuilt after translation", i,
				)
			}
			rebuilt = merged.Range
		}
		if rangeChanged {
			normalized[i] = rebuilt
			changed = true
		} else {
			normalized[i] = comparisonRange
		}
	}
	if !changed {
		return ranges, false, nil
	}
	return normalized, true, nil
}
