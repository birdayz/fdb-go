// Portions derived from FoundationDB Record Layer (RecordQueryFlatMapPlan.java,
// FlatMapPipelinedCursor.java, Quantifier.java, QuantifiedObjectValue.java),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2020 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package plans

import (
	"fmt"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// RecordQueryFlatMapPlan represents a correlated nested-loop join where
// for each outer row, the inner plan is re-executed with the outer row
// bound as a correlation. Mirrors Java's RecordQueryFlatMapPlan which
// uses FlatMapPipelinedCursor for execution.
//
// The key difference from RecordQueryNestedLoopJoinPlan: the inner plan
// is parameterized by the outer row via correlation bindings. This
// enables targeted index probes on the inner side (O(N×logM) vs O(N×M)).
// LEFT-OUTER note: the plan carries NO leftOuter flag. LEFT-OUTER semantics are
// emergent from the inner being wrapped in DefaultOnEmpty (whose OrElse
// continuation makes the null-extension resume-safe), exactly like Java's
// RecordQueryFlatMapPlan — see rule_implement_nested_loop_join.go's lowering. An
// earlier in-memory leftOuter/innerHadMatch flag pair re-decided the extension per
// page and was the F2 spurious-null resume bug; it was removed as dead code.
//
// The two legs are stored ONCE, as Quantifiers over References — Java's shape
// (`RecordQueryFlatMapPlan`'s `Quantifier.Physical outerQuantifier` /
// `innerQuantifier`). The raw `outer`/`inner` pointers they replace were a
// second storage location for the same edges. They are kept as one array so
// GetQuantifiers returns a view without allocating; everything else addresses
// them by ROLE through GetOuter/GetInner. RFC-183 P5 step 2.
type RecordQueryFlatMapPlan struct {
	PlanExprBase
	// quantifiers holds the outer then the inner leg.
	quantifiers                  [2]expressions.Quantifier
	outerAlias                   values.CorrelationIdentifier
	innerAlias                   values.CorrelationIdentifier
	resultValue                  values.Value
	inheritOuterRecordProperties bool
	nullSupplyingOuter           bool
	nullSupplyingInner           bool
}

func NewRecordQueryFlatMapPlan(
	outer, inner RecordQueryPlan,
	outerAlias, innerAlias values.CorrelationIdentifier,
	resultValue values.Value,
	inheritOuterRecordProperties bool,
) (*RecordQueryFlatMapPlan, error) {
	return newRecordQueryFlatMapPlanFromQuantifiers(
		QuantifierOverPlan(outer), QuantifierOverPlan(inner),
		outerAlias, innerAlias, resultValue, inheritOuterRecordProperties, false, false,
	)
}

// NewRecordQueryFlatMapPlanFromQuantifiers builds a correlated FlatMap whose two
// legs are supplied memo quantifiers instead of snapshots over concrete plans.
// This makes the plan its own cascades expression carrying its child edges
// directly — the memo holds it without a physicalFlatMapWrapper (RFC-184 W2).
//
// The FlatMap is the correlation-BINDING operator (CanCorrelate=true): the outer
// leg binds the value the correlated inner leg re-reads per outer row. The
// emitter has already decided each leg's edge — a plain/self-contained outer
// carries the LIVE shared-group edge, while the SARG-pushed/correlated inner is
// frozen in a detached single-member final reference upstream (the FirstOrDefault
// / predicates-filter disentangle) — so this constructor is a pure unwrap that
// carries those edges verbatim. The outer/inner aliases and the result value are
// preserved so GetResultValue and the correlation propagation stay identical.
func NewRecordQueryFlatMapPlanFromQuantifiers(
	outerQ, innerQ expressions.Quantifier,
	outerAlias, innerAlias values.CorrelationIdentifier,
	resultValue values.Value,
	inheritOuterRecordProperties bool,
) (*RecordQueryFlatMapPlan, error) {
	return newRecordQueryFlatMapPlanFromQuantifiers(
		outerQ, innerQ, outerAlias, innerAlias, resultValue,
		inheritOuterRecordProperties, false, false,
	)
}

// NewRecordQueryFlatMapPlanFromQuantifiersWithNullSupplying builds a FlatMap
// whose outer and/or inner edge may be absent and therefore supplies SQL
// NULLs: the leg the lowering wrapped in DefaultOnEmpty, which is either one —
// Java's planPartitionToPhysical wraps any null-on-empty quantifier, the outer
// of a partitioned lower as much as a LEFT OUTER's inner. The fact is explicit
// at lowering; plans never rediscover it by traversing an executor-specific
// wrapper spine.
func NewRecordQueryFlatMapPlanFromQuantifiersWithNullSupplying(
	outerQ, innerQ expressions.Quantifier,
	outerAlias, innerAlias values.CorrelationIdentifier,
	resultValue values.Value,
	inheritOuterRecordProperties bool,
	nullSupplyingOuter, nullSupplyingInner bool,
) (*RecordQueryFlatMapPlan, error) {
	return newRecordQueryFlatMapPlanFromQuantifiers(
		outerQ, innerQ, outerAlias, innerAlias, resultValue,
		inheritOuterRecordProperties, nullSupplyingOuter, nullSupplyingInner,
	)
}

func newRecordQueryFlatMapPlanFromQuantifiers(
	outerQ, innerQ expressions.Quantifier,
	outerAlias, innerAlias values.CorrelationIdentifier,
	resultValue values.Value,
	inheritOuterRecordProperties bool,
	nullSupplyingOuter, nullSupplyingInner bool,
) (*RecordQueryFlatMapPlan, error) {
	if !outerAlias.IsZero() {
		outerQ = outerQ.WithAlias(outerAlias)
	}
	if !innerAlias.IsZero() {
		innerQ = innerQ.WithAlias(innerAlias)
	}
	var nullSupplying []values.QuantifiedObjectValue
	for _, leg := range []struct {
		alias         values.CorrelationIdentifier
		nullSupplying bool
		role          string
	}{{outerAlias, nullSupplyingOuter, "outer"}, {innerAlias, nullSupplyingInner, "inner"}} {
		if !leg.nullSupplying {
			continue
		}
		source, err := exactQOVForResultSource(leg.alias, resultValue)
		if err != nil {
			return nil, fmt.Errorf("RecordQueryFlatMapPlan null-supplying %s: %w", leg.role, err)
		}
		if source != nil {
			// Java's Quantifier.pullUpResultColumnsWithNullability(true):
			// QuantifiedObjectValue.of(alias, type.withNullability(true)). A leg
			// this FlatMap null-extends flows a row that can BE null, and the
			// layout refuses to publish a null-supplying window over a row typed
			// NOT NULL — correctly, since that pair states two different facts
			// about the same leg. The result program is rewritten in the same
			// step so the program and the window never disagree about which
			// exact row the alias names.
			resultValue, source, err = pullUpNullSupplyingSource(resultValue, source)
			if err != nil {
				return nil, fmt.Errorf("RecordQueryFlatMapPlan null-supplying %s: %w", leg.role, err)
			}
			nullSupplying = append(nullSupplying, source)
		}
	}
	base, err := newPlanExprBaseForRetainedResult(
		"RecordQueryFlatMapPlan", resultValue, nullSupplying,
	)
	if err != nil {
		return nil, err
	}
	base, err = flatMapBaseWithRetainedSources(
		base, outerQ, innerQ, outerAlias, innerAlias,
		resultValue, nullSupplying, nullSupplyingOuter, nullSupplyingInner,
	)
	if err != nil {
		return nil, err
	}
	return &RecordQueryFlatMapPlan{
		PlanExprBase:                 base,
		quantifiers:                  [2]expressions.Quantifier{outerQ, innerQ},
		outerAlias:                   outerAlias,
		innerAlias:                   innerAlias,
		resultValue:                  resultValue,
		inheritOuterRecordProperties: inheritOuterRecordProperties,
		nullSupplyingOuter:           nullSupplyingOuter,
		nullSupplyingInner:           nullSupplyingInner,
	}, nil
}

// pullUpNullSupplyingSource retypes one leg source as nullable and rewrites
// resultValue onto it, returning both so the caller cannot install one without
// the other.
//
// An already-nullable source is returned untouched, by pointer, so this is a
// no-op on every leg whose producer already stated the fact.
func pullUpNullSupplyingSource(
	resultValue values.Value,
	source values.QuantifiedObjectValue,
) (values.Value, values.QuantifiedObjectValue, error) {
	if row := values.FlowedExactType(source); row == nil || row.IsNullable() {
		return resultValue, source, nil
	}
	nullable, err := values.NewQuantifiedObjectValue(
		source.Correlation(), values.WithNullability(source.FlowedType(), true),
	)
	if err != nil {
		return nil, nil, err
	}
	rewritten, err := values.TranslateLogicalSourceRoot(resultValue, source, nullable)
	if err != nil {
		return nil, nil, err
	}
	return rewritten, nullable, nil
}

func (p *RecordQueryFlatMapPlan) GetResultType() values.Type { return p.resultValue.Type() }

// GetChildren returns the outer leg then the inner leg, dereferenced through
// the quantifiers. The pair is always two entries wide — a nil leg stays a nil
// entry rather than shrinking the arity, which is what the executor's
// positional child handling expects.
func (p *RecordQueryFlatMapPlan) GetChildren() []RecordQueryPlan {
	return []RecordQueryPlan{p.GetOuter(), p.GetInner()}
}

// GetQuantifiers reports the real leg quantifiers in GetChildren order
// (outer, inner), overriding PlanExprBase's none. That order is what
// WithQuantifiers indexes into.
func (p *RecordQueryFlatMapPlan) GetQuantifiers() []expressions.Quantifier {
	if p.quantifiers[0].GetRangesOver() == nil || p.quantifiers[1].GetRangesOver() == nil {
		return nil
	}
	return p.quantifiers[:]
}

// WithQuantifiers atomically rebuilds the FlatMap over the replacement legs.
// outerAlias and innerAlias are the runtime binding identities; they therefore
// stay fixed even though extraction gives each child edge a fresh quantifier
// alias. The retained result program is re-resolved at those logical aliases
// against the selected children's exact carrier types. An alias-only shallow
// copy would retain a logical/previous-phase root type that the executor cannot
// bind to the selected physical row.
func (p *RecordQueryFlatMapPlan) WithQuantifiers(qs []expressions.Quantifier) (expressions.RelationalExpression, error) {
	if err := validateQuantifierArity("RecordQueryFlatMapPlan", len(qs), 2); err != nil {
		return nil, err
	}
	oldOuter, err := p.quantifiers[0].RequireFlowedObjectValue()
	if err != nil {
		return nil, fmt.Errorf("RecordQueryFlatMapPlan.WithQuantifiers old outer input: %w", err)
	}
	oldInner, err := p.quantifiers[1].RequireFlowedObjectValue()
	if err != nil {
		return nil, fmt.Errorf("RecordQueryFlatMapPlan.WithQuantifiers old inner input: %w", err)
	}
	newOuter, err := qs[0].RequireFlowedObjectValue()
	if err != nil {
		return nil, fmt.Errorf("RecordQueryFlatMapPlan.WithQuantifiers new outer input: %w", err)
	}
	newInner, err := qs[1].RequireFlowedObjectValue()
	if err != nil {
		return nil, fmt.Errorf("RecordQueryFlatMapPlan.WithQuantifiers new inner input: %w", err)
	}
	if !values.FlowedTypesEqual(oldOuter, newOuter) {
		return nil, fmt.Errorf(
			"RecordQueryFlatMapPlan.WithQuantifiers outer input type changed from %s to %s",
			oldOuter.FlowedType(), newOuter.FlowedType(),
		)
	}
	if !values.FlowedTypesEqual(oldInner, newInner) {
		return nil, fmt.Errorf(
			"RecordQueryFlatMapPlan.WithQuantifiers inner input type changed from %s to %s",
			oldInner.FlowedType(), newInner.FlowedType(),
		)
	}

	// The PHYSICAL type of each new input, not the public one. The relink builds
	// a fresh QOV, and NewQuantifiedObjectValue snapshots its layout from the
	// type it is handed — so relinking through FlowedType (which withholds leg
	// boundaries by design) rebinds the result value to a row that has forgotten
	// where its legs start. The type-equality checks above are unaffected: legs
	// are not part of exact-type identity.
	relinked := p.resultValue
	relinked, err = relinkFlatMapResultSource(relinked, p.outerAlias, physicalSourceType(newOuter))
	if err != nil {
		return nil, fmt.Errorf("RecordQueryFlatMapPlan.WithQuantifiers outer result source: %w", err)
	}
	relinked, err = relinkFlatMapResultSource(relinked, p.innerAlias, physicalSourceType(newInner))
	if err != nil {
		return nil, fmt.Errorf("RecordQueryFlatMapPlan.WithQuantifiers inner result source: %w", err)
	}
	return newRecordQueryFlatMapPlanFromQuantifiers(
		qs[0], qs[1], p.outerAlias, p.innerAlias, relinked,
		p.inheritOuterRecordProperties, p.nullSupplyingOuter, p.nullSupplyingInner,
	)
}

// NullSupplyingOuter reports whether the outer edge is a DefaultOnEmpty the
// lowering installed for a null-on-empty outer quantifier: its one row per
// empty input is SQL NULL, and the output layout carries that leg's presence.
func (p *RecordQueryFlatMapPlan) NullSupplyingOuter() bool { return p.nullSupplyingOuter }

func relinkFlatMapResultSource(
	resultValue values.Value,
	bindingAlias values.CorrelationIdentifier,
	selectedType values.Type,
) (values.Value, error) {
	declaration, err := exactQOVForResultSource(bindingAlias, resultValue)
	if err != nil {
		return nil, err
	}
	if declaration == nil {
		return resultValue, nil
	}
	// The selected child carrier states the physical row shape, while the
	// FlatMap result declaration can additionally state whole-object absence.
	// StrictFirstOrDefault is the important case: its positional carrier is a
	// non-null shell, but a result program that retains the inner whole row must
	// keep that source nullable because an empty inner is SQL NULL. Extraction
	// replaces the child quantifier without changing this semantic contract.
	//
	// Preserve only the declaration's top-level nullability. Every field path,
	// leaf type, nested nullability, and physical record name still comes from
	// the selected child; field-bearing uses are revalidated by
	// TranslateLogicalSourceRoot, while the replacement quantifier equality
	// checks above reject child structural drift. This nullability adjustment
	// does not authorize any other change.
	targetType := values.WithNullability(selectedType, declaration.FlowedType().IsNullable())
	target, err := values.NewQuantifiedObjectValue(bindingAlias, targetType)
	if err != nil {
		return nil, err
	}
	return values.TranslateLogicalSourceRoot(resultValue, declaration, target)
}

func (p *RecordQueryFlatMapPlan) GetOuter() RecordQueryPlan {
	return planFromQuantifier(p.quantifiers[0])
}

func (p *RecordQueryFlatMapPlan) GetInner() RecordQueryPlan {
	return planFromQuantifier(p.quantifiers[1])
}

func (p *RecordQueryFlatMapPlan) GetOuterAlias() values.CorrelationIdentifier { return p.outerAlias }

func (p *RecordQueryFlatMapPlan) GetInnerAlias() values.CorrelationIdentifier { return p.innerAlias }

func (p *RecordQueryFlatMapPlan) GetResultValue() values.Value { return p.resultValue }

func (p *RecordQueryFlatMapPlan) InheritOuterRecordProperties() bool {
	return p.inheritOuterRecordProperties
}

// structuralKey lists the fields that distinguish this FlatMap in the memo: the
// outer/inner correlation aliases, the inheritOuterRecordProperties flag, the
// resultValue, and the provided physical output layout. Children (the two
// legs) are excluded. Java folds
// inheritOuterRecordProperties into computeHashCodeWithoutChildren but omits it
// from equals — Go compares it in BOTH so the equal⟹same-hash memo invariant
// holds (two plans differing only in that flag null-extend differently; they
// are not interchangeable). The resultValue uses semantic Value identity — Java
// RecordQueryFlatMapPlan.equalsWithoutChildren is semanticEqualsForResults. The
// Raw plan equality keeps exact aliases; expression equality maps aliases in
// the result and layout after the children are paired. Hashing omits alias
// spellings and uses OrdinalLayout.AliasFreeHash so both modes share a bucket.
func (p *RecordQueryFlatMapPlan) structuralKey() *structuralKey {
	return newStructuralKey().
		MappedAlias(p.outerAlias).
		MappedAlias(p.innerAlias).
		Bool(p.inheritOuterRecordProperties).
		Value(p.resultValue).
		Layout(p.admittedProvidedOutputLayout())
}

func (p *RecordQueryFlatMapPlan) EqualsPlanWithoutChildren(other RecordQueryPlan) bool {
	o, ok := other.(*RecordQueryFlatMapPlan)
	return ok && p.keyFor(p).Equal(o.keyFor(o))
}

func (p *RecordQueryFlatMapPlan) HashCodeWithoutChildren() uint64 {
	if hash, ok := p.cachedStructuralHash(p); ok {
		return hash
	}
	hash := p.keyFor(p).Hash("flatmap|")
	p.storeStructuralHash(p, hash)
	return hash
}

// Explain renders both legs UNGUARDED, exactly as the raw-pointer form did: a
// nil leg panics here rather than rendering "<nil>". That is deliberate — a
// FlatMap with a missing leg is not a renderable plan, and quietly printing a
// placeholder would hide it. Whether to soften this is a separate decision.
func (p *RecordQueryFlatMapPlan) Explain() string {
	return fmt.Sprintf("FlatMap(outer=%s, inner=%s)", p.GetOuter().Explain(), p.GetInner().Explain())
}

var (
	_ RecordQueryPlan                  = (*RecordQueryFlatMapPlan)(nil)
	_ expressions.RelationalExpression = (*RecordQueryFlatMapPlan)(nil)
)

// EqualsWithoutChildren compares child-local aliases, the result program and
// its physical output layout through the memo's alpha-renaming.
func (p *RecordQueryFlatMapPlan) EqualsWithoutChildren(other expressions.RelationalExpression, aliases *expressions.AliasMap) bool {
	o, ok := other.(*RecordQueryFlatMapPlan)
	return ok && p.keyFor(p).EqualUnderAliases(o.keyFor(o), aliases.ToValuesAliasMap())
}

// CanCorrelate reports that this operator anchors a correlation between its
// children (the outer leg binds the value the inner leg reads), mirroring physicalFlatMapWrapper.
func (p *RecordQueryFlatMapPlan) CanCorrelate() bool { return true }

// GetCorrelatedToWithoutChildren walks this plan's own result value, mirroring
// the way the NestedLoopJoin walks its predicates. A FlatMap is the
// correlation-binding operator (CanCorrelate=true): its merged/projected result
// value is the node's own information and may reference a genuinely-EXTERNAL
// correlation (an enclosing FlatMap's outer row) that is reachable through
// nothing but this value. The framework subtracts this node's own leg aliases
// (expressionCorrelatedTo), so only real external correlations survive — but
// they MUST be reported, or a correlation-driven rule would hoist this FlatMap
// as if it were self-contained and drop the correlation. The retired
// physicalFlatMapWrapper returned the empty set here and deferred exactly this
// propagation (RFC-184 W2); the bare plan owns its result value, so it does the
// walk the wrapper could not.
func (p *RecordQueryFlatMapPlan) GetCorrelatedToWithoutChildren() map[values.CorrelationIdentifier]struct{} {
	out := map[values.CorrelationIdentifier]struct{}{}
	for k := range values.GetCorrelatedToOfValue(p.resultValue) {
		out[k] = struct{}{}
	}
	delete(out, values.CurrentCorrelation())
	return out
}

// WithChildren is the extraction/relink hook (plan_extraction.go's WithChildren
// interface). The FlatMap carries its two legs as memo quantifiers, so the
// relink keeps the outer/inner runtime aliases but re-resolves their retained
// result roots against the replacement children's exact types, then rebuilds
// the provided output layout (including the null-supplying-inner marker). This
// replaces physicalFlatMapWrapper.WithChildren
// (RFC-184 W2), whose separate snapshot plan field held the yield-time children
// verbatim; the swap re-resolves to the memo winner instead. The correlated
// inner is preserved because the emitter already froze it into a private
// single-member reference upstream — extraction recurses through that frozen
// edge and never consults the shared exploratory group.
func (p *RecordQueryFlatMapPlan) WithChildren(qs []expressions.Quantifier) (expressions.RelationalExpression, error) {
	if len(qs) != 2 {
		return nil, fmt.Errorf("RecordQueryFlatMapPlan.WithChildren: expected 2 children, got %d", len(qs))
	}
	return p.WithQuantifiers(qs)
}

// GetRecordQueryPlan returns the plan itself.
func (p *RecordQueryFlatMapPlan) GetRecordQueryPlan() RecordQueryPlan { return p }

// physicalSourceType is a quantifier's flowed row WITH its leg boundaries — the
// type to hand any construction that re-mints a QOV from it.
//
// FlowedType withholds boundaries so physical layout cannot reach the semantic
// surface. That is right for comparison and wrong for carriage: a re-mint
// snapshots its layout from the type it is given, so the public spelling
// launders the boundaries out and the rebound value flows a row that no longer
// says which source owns which slots.
func physicalSourceType(qov values.QuantifiedObjectValue) values.Type {
	if qov == nil {
		return nil
	}
	if record := values.PhysicalFlowedRecordTypeOf(qov); record != nil {
		return record
	}
	return qov.FlowedType()
}
