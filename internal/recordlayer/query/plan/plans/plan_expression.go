// Portions derived from FoundationDB Record Layer (Quantifier.java,
// QueryPlan.java, RecordQueryPlan.java),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2020 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package plans

import (
	"errors"
	"fmt"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// This file makes a RecordQueryPlan BE a RelationalExpression, which is what
// Java has and Go did not:
//
//	QueryPlan<T> extends PlanHashable, RelationalExpression   (QueryPlan.java:51)
//	RecordQueryPlan extends QueryPlan<FDBQueriedRecord<Message>>
//	                                                     (RecordQueryPlan.java:73)
//
// plan.go's package doc claimed the opposite — "physical and logical plan
// trees live in different namespaces in Java" — and the whole
// cascades/physical_wrapper.go layer, plus the nil-inner shell bug class, descends
// from that misreading. Java does keep plans in a separate PACKAGE (which
// this package mirrors correctly); it does not keep them in a separate
// HIERARCHY.
//
// STEP 1 of RFC-183 P5. Plans still store their children as raw
// RecordQueryPlan pointers, so GetQuantifiers reports none — see the method
// comment. Step 2 replaces that storage with a Quantifier over a Reference,
// at which point the parent->child edge is stored ONCE and the shell state
// becomes unrepresentable rather than merely absent.

// PlanExprBase supplies the RelationalExpression methods that are identical
// across every plan type. Embed it; override anything a specific plan needs
// to answer differently (a set-op overrides ChildrenAsSet, a correlating
// operator overrides CanCorrelate and GetCorrelatedToWithoutChildren).
//
// resultValue is populated by the owning plan's fallible constructor. Keeping
// it here gives plans that merely pass through a child one stable result
// identity without forcing every such plan to repeat a field. A zero value is
// intentionally invalid: struct literals that bypass construction no longer
// receive an untyped, freshly-minted compatibility QOV.
type PlanExprBase struct {
	resultValue               values.Value
	ordinalPhysicalProperties OrdinalPhysicalProperties
	// hashMemo caches HashCodeWithoutChildren for the ONE plan that claims it. Set
	// exactly once, by the constructor below, and never reassigned — see
	// newHashMemoCell for why that immutability is what keeps this a plain pointer.
	hashMemo *hashMemoCell
}

// newPlanExprBaseWithProperties is the one admission point for a concrete
// result carrier and its physical-property view. Keeping the result Value and
// property in one returned base prevents a constructor from publishing a
// layout through ProvidedOutputLayout without publishing the same layout to
// physical-property selection (or vice versa).
func newPlanExprBaseWithProperties(
	owner string,
	resultValue values.Value,
	required []OrdinalLayoutRequirement,
	provided values.OrdinalLayout,
) (PlanExprBase, error) {
	if resultValue == nil {
		return PlanExprBase{}, fmt.Errorf("%s result Value: value is nil", owner)
	}
	resultType, err := values.ExactTypeForValue(resultValue)
	if err != nil {
		return PlanExprBase{}, fmt.Errorf("%s result Value: %w", owner, err)
	}
	if err := values.ValidateOrdinalLayoutAdmission(provided); err != nil {
		return PlanExprBase{}, fmt.Errorf("%s ordinal physical properties: %w", owner, err)
	}
	// This is the one place holding BOTH halves of a row's description, so it is
	// where they get joined. The layout states the row's physical shape; the
	// result value states which source owns which slots. A layout that publishes
	// a merged box as ONE window has no way to know the second, and a carrier
	// without it flows a row whose qualified reads resolve into the FIRST leg —
	// silently, because the type is the right width either way.
	provided = values.LayoutWithSeedLegs(provided, resultValue)
	carrier := provided.Carrier()
	// Shared graphs on both sides: this compares two rows and keeps neither.
	if !values.SharedExactType(resultType).Equals(values.SharedFlowedType(carrier)) {
		return PlanExprBase{}, fmt.Errorf(
			"%s ordinal physical properties: carrier type %s disagrees with result type %s",
			owner, carrier.FlowedType(), resultType.Type())
	}
	properties, err := NewOrdinalPhysicalProperties(required, nil, provided)
	if err != nil {
		return PlanExprBase{}, fmt.Errorf("%s ordinal physical properties: %w", owner, err)
	}
	return PlanExprBase{
		resultValue:               resultValue,
		ordinalPhysicalProperties: properties,
		hashMemo:                  newHashMemoCell(),
	}, nil
}

// newPlanExprBaseWithProvidedLayout publishes only an output layout. This is
// the honest default for leaves and output-producing operators whose retained
// Value closure has not yet been represented as an evaluation program.
func newPlanExprBaseWithProvidedLayout(
	owner string,
	resultValue values.Value,
	provided values.OrdinalLayout,
) (PlanExprBase, error) {
	return newPlanExprBaseWithProperties(owner, resultValue, nil, provided)
}

// newPassThroughPlanExprBase publishes the exact selected child layout as both
// the one required input and the provided output. It is intentionally usable
// only after a concrete child layout has been obtained; callers with a dynamic
// or unresolved child must not fabricate an input requirement from its type.
func newPassThroughPlanExprBase(
	owner string,
	resultValue values.Value,
	layout values.OrdinalLayout,
) (PlanExprBase, error) {
	requirement, err := RequireExactLayout(layout)
	if err != nil {
		return PlanExprBase{}, fmt.Errorf("%s required input layout: %w", owner, err)
	}
	return newPlanExprBaseWithProperties(
		owner, resultValue, []OrdinalLayoutRequirement{requirement}, layout)
}

func newPlanExprBaseForType(owner string, flowedType values.Type) (PlanExprBase, error) {
	exactType, err := values.SnapshotExactType(flowedType)
	if err != nil {
		return PlanExprBase{}, fmt.Errorf("%s result Value: %w", owner, err)
	}
	layout, err := newIdentityOutputLayout(exactType.Type())
	if err != nil {
		if isExactErasedRecord(exactType.Type()) {
			resultValue, resultErr := values.NewQuantifiedObjectValue(
				values.UniqueCorrelationIdentifier(), exactType.Type())
			if resultErr != nil {
				return PlanExprBase{}, fmt.Errorf("%s result Value: %w", owner, resultErr)
			}
			return PlanExprBase{resultValue: resultValue, hashMemo: newHashMemoCell()}, nil
		}
		return PlanExprBase{}, fmt.Errorf("%s provided output layout: %w", owner, err)
	}
	return newPlanExprBaseWithProvidedLayout(owner, layout.Carrier(), layout)
}

func newPlanExprBaseForQuantifier(owner string, quantifier expressions.Quantifier) (PlanExprBase, error) {
	resultValue, err := quantifier.RequireFlowedObjectValue()
	if err != nil {
		return PlanExprBase{}, fmt.Errorf("%s result Value: %w", owner, err)
	}
	selectedChild := selectedPlanFromQuantifier(quantifier)
	child := selectedChild
	if child == nil {
		child = planTypeFromQuantifier(quantifier)
	}
	if child != nil {
		layout, layoutErr := child.ProvidedOutputLayout()
		if layoutErr == nil {
			// A physical pass-through emits the child's carrier unchanged. Reuse
			// that exact current handle as both the result Value and provided
			// layout owner. Publishing the child-edge QOV here would claim a
			// source binding the preserved layout does not provide; evaluating it
			// against the emitted row would then fail UnboundCorrelation.
			if !resultValue.Type().Equals(values.PhysicalCarrierType(layout)) {
				return PlanExprBase{}, fmt.Errorf(
					"%s provided output layout: carrier type %s disagrees with child-edge type %s",
					owner, values.PhysicalCarrierType(layout), resultValue.Type())
			}
			if selectedChild != nil {
				return newPassThroughPlanExprBase(owner, layout.Carrier(), layout)
			}
			// A live exploratory group has not selected one physical child yet.
			// Preserve the existing provided-layout view used for type/shape
			// planning, but do not turn one currently visible alternative into a
			// required input contract. Reconstruction after winner selection
			// atomically replaces this with the exact requirement above.
			return newPlanExprBaseWithProvidedLayout(owner, layout.Carrier(), layout)
		}
		var unavailable *OrdinalLayoutUnavailableError
		if !errors.As(layoutErr, &unavailable) || unavailable.Code != OrdinalLayoutDynamicCarrier {
			return PlanExprBase{}, fmt.Errorf("%s provided output layout: %w", owner, layoutErr)
		}
		return PlanExprBase{resultValue: resultValue, hashMemo: newHashMemoCell()}, nil
	}
	// A physical quantifier without a selected child layout can state only the
	// ordinary identity carrier for its exact flowed type. It still must not
	// publish the edge QOV alongside a layout that cannot bind that alias.
	return newPlanExprBaseForType(owner, resultValue.Type())
}

func newPlanExprBaseForFirstQuantifier(owner string, quantifiers []expressions.Quantifier) (PlanExprBase, error) {
	if len(quantifiers) == 0 {
		return PlanExprBase{}, fmt.Errorf("%s result Value: at least one input quantifier is required", owner)
	}
	base, err := newPlanExprBaseForQuantifier(owner, quantifiers[0])
	if err != nil {
		return PlanExprBase{}, err
	}
	firstType := base.resultValue.Type()
	for i := 1; i < len(quantifiers); i++ {
		flowedType, err := quantifiers[i].GetFlowedObjectType()
		if err != nil {
			return PlanExprBase{}, fmt.Errorf("%s input quantifier %d: %w", owner, i, err)
		}
		if !firstType.Equals(flowedType) {
			return PlanExprBase{}, fmt.Errorf(
				"%s result Value: input quantifier 0 type %s disagrees with input quantifier %d type %s",
				owner, firstType, i, flowedType)
		}
	}
	if len(quantifiers) > 1 && base.ordinalPhysicalProperties != nil {
		// RequiredInputLayouts is positionally parallel to input edges. The
		// first-quantifier helper knows which layout the operator currently
		// publishes, but it has not established one compatible exact layout for
		// every remaining leg. Retaining the first child's single requirement
		// here would therefore publish a partial vector. N-ary owners gain their
		// requirements when they select and validate all concrete child layouts.
		layout := base.ordinalPhysicalProperties.ProvidedOutputLayout()
		base, err = newPlanExprBaseWithProvidedLayout(owner, base.resultValue, layout)
		if err != nil {
			return PlanExprBase{}, err
		}
	}
	return base, nil
}

func newPlanExprBaseForValue(owner string, resultValue values.Value) (PlanExprBase, error) {
	if resultValue == nil {
		return PlanExprBase{}, fmt.Errorf("%s result Value: value is nil", owner)
	}
	exactType, err := values.ExactTypeForValue(resultValue)
	if err != nil {
		return PlanExprBase{}, fmt.Errorf("%s result Value: %w", owner, err)
	}
	layout, err := newIdentityOutputLayout(exactType.Type())
	if err != nil {
		if isExactErasedRecord(exactType.Type()) {
			return PlanExprBase{resultValue: resultValue, hashMemo: newHashMemoCell()}, nil
		}
		return PlanExprBase{}, fmt.Errorf("%s provided output layout: %w", owner, err)
	}
	return newPlanExprBaseWithProvidedLayout(owner, resultValue, layout)
}

// newPlanExprBaseForProvidedLayout admits an output-producing plan whose
// physical carrier is more specific than the identity layout implied by its
// logical result type. The layout is validated by the values-owned factory
// before reaching this helper; this boundary checks the remaining owner
// invariant and keeps the original result program, whose source roots describe
// the windows the layout publishes.
func newPlanExprBaseForProvidedLayout(
	owner string,
	resultValue values.Value,
	layout values.OrdinalLayout,
) (PlanExprBase, error) {
	if resultValue == nil {
		return PlanExprBase{}, fmt.Errorf("%s result Value: value is nil", owner)
	}
	if err := values.ValidateOrdinalLayoutAdmission(layout); err != nil {
		return PlanExprBase{}, fmt.Errorf("%s provided output layout: %w", owner, err)
	}
	resultType, err := values.ExactTypeForValue(resultValue)
	if err != nil {
		return PlanExprBase{}, fmt.Errorf("%s result Value: %w", owner, err)
	}
	if !resultType.Type().Equals(values.PhysicalCarrierType(layout)) {
		return PlanExprBase{}, fmt.Errorf(
			"%s provided output layout: carrier type %s disagrees with result type %s",
			owner, values.PhysicalCarrierType(layout), resultType.Type())
	}
	return newPlanExprBaseWithProvidedLayout(owner, resultValue, layout)
}

func newPlanExprBaseForRetainedResult(
	owner string,
	resultValue values.Value,
	nullSupplying []values.QuantifiedObjectValue,
) (PlanExprBase, error) {
	if resultValue == nil {
		return PlanExprBase{}, fmt.Errorf("%s result Value: value is nil", owner)
	}
	if !values.ContainsBakedOrdinal(resultValue) && !values.IsPositionalMergeRC(resultValue) {
		return newPlanExprBaseForValue(owner, resultValue)
	}
	if _, ok := resultValue.(*values.RecordConstructorValue); !ok {
		// The executor's ordinal-build bare arm emits the selected object or
		// scalar itself; it has no new flat carrier or retained-source windows.
		return newPlanExprBaseForValue(owner, resultValue)
	}
	layout, err := values.NewFlatOrdinalLayoutForRetainedResult(resultValue, nullSupplying)
	if err != nil {
		return PlanExprBase{}, fmt.Errorf("%s provided output layout: %w", owner, err)
	}
	return newPlanExprBaseForProvidedLayout(owner, resultValue, layout)
}

// exactQOVForResultSource finds the one exact source root retained by a result
// program for alias. A missing source is valid: a completely projected-away
// null-supplying leg has no output window and therefore needs no presence bit.
func exactQOVForResultSource(
	alias values.CorrelationIdentifier,
	resultValue values.Value,
) (values.QuantifiedObjectValue, error) {
	var found values.QuantifiedObjectValue
	var conflict error
	values.WalkValue(resultValue, func(value values.Value) bool {
		qov, ok := values.AsQuantifiedObjectValue(value)
		if !ok || qov.Correlation() != alias {
			return true
		}
		if found != nil && !values.FlowedTypesEqual(found, qov) {
			conflict = fmt.Errorf(
				"correlation %s has conflicting exact types %s and %s",
				alias.Name(), found.FlowedType(), qov.FlowedType())
			return false
		}
		found = qov
		return true
	})
	if conflict != nil {
		return nil, conflict
	}
	return found, nil
}

func isExactErasedRecord(typ values.Type) bool {
	if typ == nil || typ.Code() != values.TypeCodeRecord {
		return false
	}
	_, concrete := typ.(*values.RecordType)
	return !concrete
}

// newIdentityOutputLayout builds the one-to-one physical representation used
// by result-producing plans until they state a more specialized layout. A
// record's ordinary fields are one exact flat tile; the zero-field record has
// no tiles. Non-record values use the scalar carrier. The values factories do
// the final exact/private validation, including rejecting erased records,
// placeholders, NULL, and relation types rather than publishing an unknown
// physical property.
func newIdentityOutputLayout(typ values.Type) (values.OrdinalLayout, error) {
	if typ != nil && typ.Code() == values.TypeCodeRecord {
		recordType, ok := typ.(*values.RecordType)
		if !ok || recordType == nil {
			// Route erased/foreign record shapes through the values-owned
			// validator so callers receive the stable layout error.
			return values.NewOrdinalLayoutForCarrierType(typ, nil, nil)
		}
		var tiles []values.OrdinalTileSpec
		if width := len(recordType.Fields); width > 0 {
			tiles = []values.OrdinalTileSpec{{
				Start: 0,
				Width: width,
				Kind:  values.OrdinalTileFlat,
			}}
		}
		return values.NewOrdinalLayoutForCarrierType(typ, tiles, nil)
	}
	return values.NewScalarOrdinalLayoutForCarrierType(typ)
}

// validateQuantifierArity rejects a reconstruction before the receiver can be
// copied or indexed. WithQuantifiers is a planner boundary: returning the old
// expression for a malformed child list hides a broken rewrite, while indexing
// a short list panics after the caller has already begun planning work.
func validateQuantifierArity(planName string, got, want int) error {
	if got == want {
		return nil
	}
	return fmt.Errorf("%w: %s requires %d, got %d", expressions.ErrQuantifierArity, planName, want, got)
}

// CanCorrelate reports whether this operator anchors a correlation between
// its children. False for the physical operators that simply consume their
// input; the join-shaped plans override.
func (PlanExprBase) CanCorrelate() bool { return false }

// ChildrenAsSet reports whether the children are commutative. False by
// default; the set operations override.
func (PlanExprBase) ChildrenAsSet() bool { return false }

// GetCorrelatedToWithoutChildren returns the correlations this node's own
// information depends on. Empty by default — a plan that carries predicates
// or a result value referencing an outer quantifier must override, or
// correlation-driven rules will misclassify it.
func (PlanExprBase) GetCorrelatedToWithoutChildren() map[values.CorrelationIdentifier]struct{} {
	return map[values.CorrelationIdentifier]struct{}{}
}

// GetQuantifiers returns no quantifiers.
//
// This is honest rather than lazy at this step: a plan's children really are
// raw RecordQueryPlan pointers right now, so there are no quantifiers to
// report, and synthesising throwaway ones per call would invent Reference
// identities that nothing else shares. Step 2 gives each plan real quantifier
// storage and this method goes away in favour of per-type accessors.
//
// Nothing traverses plans as expressions yet, so reporting none changes no
// behaviour today.
func (PlanExprBase) GetQuantifiers() []expressions.Quantifier { return nil }

// GetResultValue returns the exact, stable Value admitted by the owner
// constructor. It never resolves on demand and never mints a correlation.
func (b PlanExprBase) GetResultValue() values.Value {
	return b.resultValue
}

// OrdinalPhysicalProperties returns the immutable physical-property view
// admitted atomically with this plan's result Value. Dynamic exact carriers do
// not invent an unknown layout/property; zero or bypass-constructed bases are
// malformed in the same typed way as ProvidedOutputLayout.
func (b PlanExprBase) OrdinalPhysicalProperties() (OrdinalPhysicalProperties, error) {
	if properties, ok := AsOrdinalPhysicalProperties(b.ordinalPhysicalProperties); ok {
		return properties, nil
	}
	if b.resultValue != nil && isExactErasedRecord(b.resultValue.Type()) {
		return nil, &OrdinalLayoutUnavailableError{Code: OrdinalLayoutDynamicCarrier}
	}
	return nil, &OrdinalLayoutUnavailableError{Code: OrdinalLayoutMalformedPlan}
}

// admittedProvidedOutputLayout is the non-fallible read used only by physical
// identity builders. Malformed zero-value test adversaries retain their prior
// nil-layout identity instead of panicking; public consumers use the fallible
// methods above and below.
func (b PlanExprBase) admittedProvidedOutputLayout() values.OrdinalLayout {
	properties, ok := AsOrdinalPhysicalProperties(b.ordinalPhysicalProperties)
	if !ok {
		return nil
	}
	return properties.ProvidedOutputLayout()
}

// ProvidedOutputLayout returns the immutable layout admitted atomically with
// the result Value. Plan reconstruction either retains this layout for an
// output-producing node or rebuilds the base from its replacement input.
func (b PlanExprBase) ProvidedOutputLayout() (values.OrdinalLayout, error) {
	properties, err := b.OrdinalPhysicalProperties()
	if err != nil {
		return nil, err
	}
	return properties.ProvidedOutputLayout(), nil
}
