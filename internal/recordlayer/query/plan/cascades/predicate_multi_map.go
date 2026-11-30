// Portions derived from FoundationDB Record Layer (PredicateMultiMap.java,
// PredicateMap.java, LinkedIdentityMap.java, ValuePredicate.java,
// and others),
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2021 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"fmt"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// ---------------------------------------------------------------------------
// MappingKind
// ---------------------------------------------------------------------------

// MappingKind discriminates the kind of predicate mapping.
// Ports Java's PredicateMultiMap.PredicateMapping.MappingKind.
type MappingKind int

const (
	// MappingRegularImpliesCandidate means the query predicate
	// directly implies the candidate predicate.
	MappingRegularImpliesCandidate MappingKind = iota

	// MappingOrTermImpliesCandidate means the query predicate is
	// one term of an OR that implies the candidate predicate.
	MappingOrTermImpliesCandidate
)

// String returns a human-readable name for the MappingKind.
func (k MappingKind) String() string {
	switch k {
	case MappingRegularImpliesCandidate:
		return "REGULAR_IMPLIES_CANDIDATE"
	case MappingOrTermImpliesCandidate:
		return "OR_TERM_IMPLIES_CANDIDATE"
	default:
		return fmt.Sprintf("MappingKind(%d)", int(k))
	}
}

// ---------------------------------------------------------------------------
// MappingKey
// ---------------------------------------------------------------------------

// MappingKey captures the relationship between query predicate and
// candidate predicate. Ports Java's
// PredicateMultiMap.PredicateMapping.MappingKey.
type MappingKey struct {
	originalQueryPredicate predicates.QueryPredicate
	candidatePredicate     predicates.QueryPredicate
	mappingKind            MappingKind
}

// NewMappingKey constructs a MappingKey.
func NewMappingKey(
	originalQueryPredicate predicates.QueryPredicate,
	candidatePredicate predicates.QueryPredicate,
	mappingKind MappingKind,
) MappingKey {
	return MappingKey{
		originalQueryPredicate: originalQueryPredicate,
		candidatePredicate:     candidatePredicate,
		mappingKind:            mappingKind,
	}
}

// GetOriginalQueryPredicate returns the original query predicate.
func (k MappingKey) GetOriginalQueryPredicate() predicates.QueryPredicate {
	return k.originalQueryPredicate
}

// GetCandidatePredicate returns the candidate predicate.
func (k MappingKey) GetCandidatePredicate() predicates.QueryPredicate {
	return k.candidatePredicate
}

// GetMappingKind returns the mapping kind.
func (k MappingKey) GetMappingKind() MappingKind {
	return k.mappingKind
}

// ---------------------------------------------------------------------------
// PredicateCompensation (functional interface)
// ---------------------------------------------------------------------------

// PredicateCompensation is the functional interface for computing a
// PredicateCompensationFunction from a partial match context.
// Ports Java's PredicateMultiMap.PredicateCompensation.
type PredicateCompensation func(
	partialMatch PartialMatch,
	boundParameterPrefixMap map[values.CorrelationIdentifier]*predicates.ComparisonRange,
	pullUp *PullUp,
) PredicateCompensationFunc

// DefaultPredicateCompensation returns a PredicateCompensation that
// always yields no compensation needed. This is the default used by
// Java's PredicateMapping.Builder.
func DefaultPredicateCompensation() PredicateCompensation {
	return func(_ PartialMatch, _ map[values.CorrelationIdentifier]*predicates.ComparisonRange, _ *PullUp) PredicateCompensationFunc {
		return NoPredicateCompensationNeeded()
	}
}

// PredicateCompensationFunc represents the result of computing
// predicate compensation — whether compensation is needed, impossible,
// or what predicates to apply.
// Ports Java's PredicateMultiMap.PredicateCompensationFunction.
type PredicateCompensationFunc interface {
	IsNeeded() bool
	IsImpossible() bool

	// Amend recreates the compensation function with updated aggregate
	// value mappings. Used during intersection of compensations when
	// aggregates are finalized. Returns a new function (or self if
	// no change needed).
	//
	// unmatchedAggregateMap: BiMap of unmatched aggregate aliases → values
	// amendedMatchedAggregateMap: mapping of old values → new values
	//
	// Ports Java's PredicateCompensationFunction.amend.
	Amend(
		unmatchedAggregateMap *BiMap[values.CorrelationIdentifier, values.Value],
		amendedMatchedAggregateMap map[values.Value]values.Value,
	) PredicateCompensationFunc

	// ApplyCompensationForPredicate applies this compensation by
	// translating correlation references via the translation map and
	// returning the set of predicates that must be injected above the
	// matched candidate scan.
	//
	// Ports Java's PredicateCompensationFunction.applyCompensationForPredicate.
	//
	// The bool reports whether the compensation could be expressed at all. A
	// false is NOT an empty compensation: dropping a residual predicate that
	// could not be translated returns rows the query excludes, so the caller
	// must abandon the match rather than proceed with what it did get.
	ApplyCompensationForPredicate(translationMap TranslationMap) ([]predicates.QueryPredicate, bool)
}

type noPredicateCompensationFunc struct{}

func (noPredicateCompensationFunc) IsNeeded() bool     { return false }
func (noPredicateCompensationFunc) IsImpossible() bool { return false }

func (f noPredicateCompensationFunc) Amend(*BiMap[values.CorrelationIdentifier, values.Value], map[values.Value]values.Value) PredicateCompensationFunc {
	return f
}

func (noPredicateCompensationFunc) ApplyCompensationForPredicate(TranslationMap) ([]predicates.QueryPredicate, bool) {
	return nil, true
}

type impossiblePredicateCompensationFunc struct{}

func (impossiblePredicateCompensationFunc) IsNeeded() bool     { return true }
func (impossiblePredicateCompensationFunc) IsImpossible() bool { return true }

func (f impossiblePredicateCompensationFunc) Amend(*BiMap[values.CorrelationIdentifier, values.Value], map[values.Value]values.Value) PredicateCompensationFunc {
	return f
}

func (impossiblePredicateCompensationFunc) ApplyCompensationForPredicate(TranslationMap) ([]predicates.QueryPredicate, bool) {
	return nil, true
}

// predicateCompensationOfPredicate wraps a query predicate for
// compensation. Ports Java's PredicateCompensationFunction.ofPredicate.
type predicateCompensationOfPredicate struct {
	predicate            predicates.QueryPredicate
	shouldSimplifyValues bool
	impossible           bool
}

func (f *predicateCompensationOfPredicate) IsNeeded() bool     { return true }
func (f *predicateCompensationOfPredicate) IsImpossible() bool { return f.impossible }

func (f *predicateCompensationOfPredicate) Amend(
	unmatchedAggregateMap *BiMap[values.CorrelationIdentifier, values.Value],
	amendedMatchedAggregateMap map[values.Value]values.Value,
) PredicateCompensationFunc {
	amended := replacePredicateValues(f.predicate, func(v values.Value) values.Value {
		return replaceUnmatchedAggregateValues(unmatchedAggregateMap, amendedMatchedAggregateMap, v)
	})
	return OfPredicateCompensation(amended, true)
}

func (f *predicateCompensationOfPredicate) ApplyCompensationForPredicate(tm TranslationMap) ([]predicates.QueryPredicate, bool) {
	if tm == nil || tm.DefinesOnlyIdentities() {
		return []predicates.QueryPredicate{f.predicate}, true
	}
	translated, ok := translatePredicateCorrelations(f.predicate, tm)
	if !ok {
		return nil, false
	}
	return []predicates.QueryPredicate{translated}, true
}

// OfPredicateCompensation creates a PredicateCompensationFunc that
// wraps a query predicate. When applied, it translates the predicate
// through the translation map and returns it for injection as a
// residual filter. Ports Java's
// PredicateCompensationFunction.ofPredicate.
func OfPredicateCompensation(pred predicates.QueryPredicate, shouldSimplifyValues bool) PredicateCompensationFunc {
	return &predicateCompensationOfPredicate{
		predicate:            pred,
		shouldSimplifyValues: shouldSimplifyValues,
		impossible:           predicateContainsUncompensatableValues(pred),
	}
}

// predicateCompensationOfExistentialValuePredicate reapplies an owning EXISTS
// predicate in its original query scope. Java deliberately ignores the
// apply-time TranslationMap here: the existential alias names a query
// quantifier that compensation retains/pulls up, not a candidate result alias
// to rebase.
type predicateCompensationOfExistentialValuePredicate struct {
	predicate *predicates.ExistentialValuePredicate
}

func (*predicateCompensationOfExistentialValuePredicate) IsNeeded() bool {
	return true
}

func (*predicateCompensationOfExistentialValuePredicate) IsImpossible() bool {
	return false
}

func (f *predicateCompensationOfExistentialValuePredicate) Amend(
	*BiMap[values.CorrelationIdentifier, values.Value],
	map[values.Value]values.Value,
) PredicateCompensationFunc {
	return f
}

func (f *predicateCompensationOfExistentialValuePredicate) ApplyCompensationForPredicate(
	TranslationMap,
) ([]predicates.QueryPredicate, bool) {
	if f == nil || f.predicate == nil {
		return nil, false
	}
	return []predicates.QueryPredicate{f.predicate}, true
}

// OfExistentialValuePredicateCompensation creates Java's specialized EVP
// compensation function. A malformed nil predicate fails closed.
func OfExistentialValuePredicateCompensation(
	predicate *predicates.ExistentialValuePredicate,
) PredicateCompensationFunc {
	if predicate == nil {
		return ImpossiblePredicateCompensation()
	}
	return &predicateCompensationOfExistentialValuePredicate{
		predicate: predicate,
	}
}

// NoPredicateCompensationNeeded returns a PredicateCompensationFunc
// indicating no compensation is required.
func NoPredicateCompensationNeeded() PredicateCompensationFunc {
	return noPredicateCompensationFunc{}
}

// ImpossiblePredicateCompensation returns a PredicateCompensationFunc
// indicating compensation is needed but impossible.
func ImpossiblePredicateCompensation() PredicateCompensationFunc {
	return impossiblePredicateCompensationFunc{}
}

// ---------------------------------------------------------------------------
// PredicateMapping
// ---------------------------------------------------------------------------

// PredicateMapping maps a query predicate to a candidate predicate
// along with associated compensation, parameter binding, comparison
// range, constraint, and translated predicate.
//
// Ports Java's PredicateMultiMap.PredicateMapping.
type PredicateMapping struct {
	mappingKey            MappingKey
	predicateCompensation PredicateCompensation
	// Empty means the closure is opaque to semantic dedup. Non-empty values
	// name package-owned factories whose captured semantics are represented
	// by this mapping's predicate fields.
	predicateCompensationIdentity string
	parameterAlias                *values.CorrelationIdentifier
	comparisonRange               *predicates.ComparisonRange
	constraint                    *QueryPlanConstraint
	translatedQueryPredicate      predicates.QueryPredicate
}

// GetOriginalQueryPredicate returns the original query predicate.
func (m *PredicateMapping) GetOriginalQueryPredicate() predicates.QueryPredicate {
	return m.mappingKey.GetOriginalQueryPredicate()
}

// GetCandidatePredicate returns the candidate predicate.
func (m *PredicateMapping) GetCandidatePredicate() predicates.QueryPredicate {
	return m.mappingKey.GetCandidatePredicate()
}

// GetMappingKind returns the mapping kind.
func (m *PredicateMapping) GetMappingKind() MappingKind {
	return m.mappingKey.GetMappingKind()
}

// GetMappingKey returns the full mapping key.
func (m *PredicateMapping) GetMappingKey() MappingKey {
	return m.mappingKey
}

// GetPredicateCompensation returns the predicate compensation function.
func (m *PredicateMapping) GetPredicateCompensation() PredicateCompensation {
	return m.predicateCompensation
}

// GetParameterAlias returns the parameter alias, or nil if none.
func (m *PredicateMapping) GetParameterAlias() *values.CorrelationIdentifier {
	return m.parameterAlias
}

// GetComparisonRange returns the comparison range, or nil if none.
func (m *PredicateMapping) GetComparisonRange() *predicates.ComparisonRange {
	return m.comparisonRange
}

// GetConstraint returns the query plan constraint.
func (m *PredicateMapping) GetConstraint() *QueryPlanConstraint {
	return m.constraint
}

// GetTranslatedQueryPredicate returns the translated query predicate.
func (m *PredicateMapping) GetTranslatedQueryPredicate() predicates.QueryPredicate {
	return m.translatedQueryPredicate
}

// WithTranslatedQueryPredicate returns a copy of this mapping with
// the translated query predicate replaced. Mirrors Java's
// PredicateMapping.withTranslatedQueryPredicate().
func (m *PredicateMapping) WithTranslatedQueryPredicate(translated predicates.QueryPredicate) *PredicateMapping {
	return m.ToBuilder().SetTranslatedQueryPredicate(translated).Build()
}

// ToBuilder returns a PredicateMappingBuilder pre-seeded with this
// mapping's values. Mirrors Java's PredicateMapping.toBuilder().
func (m *PredicateMapping) ToBuilder() *PredicateMappingBuilder {
	b := &PredicateMappingBuilder{
		originalQueryPredicate:        m.GetOriginalQueryPredicate(),
		translatedQueryPredicate:      m.translatedQueryPredicate,
		candidatePredicate:            m.GetCandidatePredicate(),
		mappingKind:                   m.GetMappingKind(),
		predicateCompensation:         m.predicateCompensation,
		predicateCompensationIdentity: m.predicateCompensationIdentity,
		parameterAlias:                m.parameterAlias,
		comparisonRange:               m.comparisonRange,
		constraint:                    m.constraint,
	}
	return b
}

// ---------------------------------------------------------------------------
// PredicateMappingBuilder
// ---------------------------------------------------------------------------

// PredicateMappingBuilder builds a PredicateMapping.
// Ports Java's PredicateMultiMap.PredicateMapping.Builder.
type PredicateMappingBuilder struct {
	originalQueryPredicate        predicates.QueryPredicate
	translatedQueryPredicate      predicates.QueryPredicate
	candidatePredicate            predicates.QueryPredicate
	mappingKind                   MappingKind
	predicateCompensation         PredicateCompensation
	predicateCompensationIdentity string
	parameterAlias                *values.CorrelationIdentifier
	comparisonRange               *predicates.ComparisonRange
	constraint                    *QueryPlanConstraint
}

// RegularMappingBuilder creates a PredicateMappingBuilder for a
// regular (non-OR-term) mapping. Mirrors Java's
// PredicateMapping.regularMappingBuilder().
func RegularMappingBuilder(
	originalQueryPredicate predicates.QueryPredicate,
	translatedQueryPredicate predicates.QueryPredicate,
	candidatePredicate predicates.QueryPredicate,
) *PredicateMappingBuilder {
	return &PredicateMappingBuilder{
		originalQueryPredicate:        originalQueryPredicate,
		translatedQueryPredicate:      translatedQueryPredicate,
		candidatePredicate:            candidatePredicate,
		mappingKind:                   MappingRegularImpliesCandidate,
		predicateCompensation:         DefaultPredicateCompensation(),
		predicateCompensationIdentity: "default",
		constraint:                    &QueryPlanConstraint{},
	}
}

// OrTermMappingBuilder creates a PredicateMappingBuilder for an
// OR-term mapping. Mirrors Java's
// PredicateMapping.orTermMappingBuilder().
func OrTermMappingBuilder(
	originalQueryPredicate predicates.QueryPredicate,
	translatedQueryPredicate predicates.QueryPredicate,
	candidatePredicate predicates.QueryPredicate,
) *PredicateMappingBuilder {
	return &PredicateMappingBuilder{
		originalQueryPredicate:        originalQueryPredicate,
		translatedQueryPredicate:      translatedQueryPredicate,
		candidatePredicate:            candidatePredicate,
		mappingKind:                   MappingOrTermImpliesCandidate,
		predicateCompensation:         DefaultPredicateCompensation(),
		predicateCompensationIdentity: "default",
		constraint:                    &QueryPlanConstraint{},
	}
}

// SetPredicateCompensation sets the predicate compensation function.
func (b *PredicateMappingBuilder) SetPredicateCompensation(c PredicateCompensation) *PredicateMappingBuilder {
	b.predicateCompensation = c
	b.predicateCompensationIdentity = ""
	return b
}

// setKnownPredicateCompensation records a package-owned compensation factory
// whose captured inputs are already represented by the mapping's predicates.
// Arbitrary callers stay opaque and therefore cannot be conflated by semantic
// partial-match dedup.
func (b *PredicateMappingBuilder) setKnownPredicateCompensation(
	c PredicateCompensation,
	identity string,
) *PredicateMappingBuilder {
	b.predicateCompensation = c
	b.predicateCompensationIdentity = identity
	return b
}

// SetParameterAlias sets the parameter alias.
func (b *PredicateMappingBuilder) SetParameterAlias(alias values.CorrelationIdentifier) *PredicateMappingBuilder {
	b.parameterAlias = &alias
	return b
}

// SetComparisonRange sets the comparison range.
func (b *PredicateMappingBuilder) SetComparisonRange(cr *predicates.ComparisonRange) *PredicateMappingBuilder {
	b.comparisonRange = cr
	return b
}

// SetSargable sets both the parameter alias and comparison range.
// Mirrors Java's Builder.setSargable().
func (b *PredicateMappingBuilder) SetSargable(
	alias values.CorrelationIdentifier,
	cr *predicates.ComparisonRange,
) *PredicateMappingBuilder {
	return b.SetParameterAlias(alias).SetComparisonRange(cr)
}

// SetConstraint sets the query plan constraint.
func (b *PredicateMappingBuilder) SetConstraint(c *QueryPlanConstraint) *PredicateMappingBuilder {
	b.constraint = c
	return b
}

// SetTranslatedQueryPredicate sets the translated query predicate.
func (b *PredicateMappingBuilder) SetTranslatedQueryPredicate(p predicates.QueryPredicate) *PredicateMappingBuilder {
	b.translatedQueryPredicate = p
	return b
}

// Build constructs the PredicateMapping.
func (b *PredicateMappingBuilder) Build() *PredicateMapping {
	return &PredicateMapping{
		mappingKey: NewMappingKey(
			b.originalQueryPredicate,
			b.candidatePredicate,
			b.mappingKind,
		),
		predicateCompensation:         b.predicateCompensation,
		predicateCompensationIdentity: b.predicateCompensationIdentity,
		parameterAlias:                b.parameterAlias,
		comparisonRange:               b.comparisonRange,
		constraint:                    b.constraint,
		translatedQueryPredicate:      b.translatedQueryPredicate,
	}
}
