// Portions derived from FoundationDB Record Layer (Compensation.java,
// LinkedIdentitySet.java, LinkedIdentityMap.java, TranslationMap.java,
// and others),
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2020 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2024 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"sync"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// ---------------------------------------------------------------------------
// ForMatchCompensation — the main compensation implementation
// ---------------------------------------------------------------------------

// ForMatchCompensation is the primary compensation implementation for
// matches based on query predicates. It tracks matched/unmatched
// quantifiers, predicate compensation, result compensation, and
// group-by mappings.
//
// Ports Java's Compensation.ForMatch (which implements
// Compensation.WithSelectCompensation).
type ForMatchCompensation struct {
	impossible                 bool
	childCompensation          Compensation
	predicateCompensationMap   *PredicateCompensationMap
	matchedQuantifiers         []expressions.Quantifier
	unmatchedQuantifiers       []expressions.Quantifier
	compensatedAliases         map[values.CorrelationIdentifier]struct{}
	resultCompensationFn       *ResultCompensationFunction
	groupByMappings            *GroupByMappings
	requiresPrimaryKeyDistinct bool

	// Lazily computed set of unmatched ForEach quantifiers (thread-safe).
	unmatchedForEachQuantifiers []expressions.Quantifier
	forEachOnce                 sync.Once
}

// NewForMatchCompensation constructs a ForMatchCompensation.
//
// Mirrors Java's Compensation.ForMatch constructor. All collection
// fields are defensively copied.
func NewForMatchCompensation(
	impossible bool,
	childCompensation Compensation,
	predicateCompensationMap *PredicateCompensationMap,
	matchedQuantifiers []expressions.Quantifier,
	unmatchedQuantifiers []expressions.Quantifier,
	compensatedAliases map[values.CorrelationIdentifier]struct{},
	resultCompensationFn *ResultCompensationFunction,
	groupByMappings *GroupByMappings,
) *ForMatchCompensation {
	return NewForMatchCompensationWithPrimaryKeyDistinct(
		impossible,
		childCompensation,
		predicateCompensationMap,
		matchedQuantifiers,
		unmatchedQuantifiers,
		compensatedAliases,
		resultCompensationFn,
		groupByMappings,
		false,
	)
}

// NewForMatchCompensationWithPrimaryKeyDistinct constructs a compensation
// that can additionally require primary-key cardinality correction. The
// ordinary constructor remains source-compatible and defaults this obligation
// to false.
func NewForMatchCompensationWithPrimaryKeyDistinct(
	impossible bool,
	childCompensation Compensation,
	predicateCompensationMap *PredicateCompensationMap,
	matchedQuantifiers []expressions.Quantifier,
	unmatchedQuantifiers []expressions.Quantifier,
	compensatedAliases map[values.CorrelationIdentifier]struct{},
	resultCompensationFn *ResultCompensationFunction,
	groupByMappings *GroupByMappings,
	requiresPrimaryKeyDistinct bool,
) *ForMatchCompensation {
	// Defensive copies.
	mq := make([]expressions.Quantifier, len(matchedQuantifiers))
	copy(mq, matchedQuantifiers)

	uq := make([]expressions.Quantifier, len(unmatchedQuantifiers))
	copy(uq, unmatchedQuantifiers)

	ca := make(map[values.CorrelationIdentifier]struct{}, len(compensatedAliases))
	for k, v := range compensatedAliases {
		ca[k] = v
	}

	c := &ForMatchCompensation{
		impossible:                 impossible,
		childCompensation:          childCompensation,
		predicateCompensationMap:   predicateCompensationMap,
		matchedQuantifiers:         mq,
		unmatchedQuantifiers:       uq,
		compensatedAliases:         ca,
		resultCompensationFn:       resultCompensationFn,
		groupByMappings:            groupByMappings,
		requiresPrimaryKeyDistinct: requiresPrimaryKeyDistinct,
	}

	// A compensation that has to be applied must know the single base ForEach
	// alias it rebuilds itself on. Enforcing that centrally means every
	// composition path (derived, intersect, union) marks the match impossible
	// before a data-access caller considers it. Apply checks the invariant
	// again and reports failure; neither layer ever guesses an alias.
	//
	// The predicate is exactly the two paths that go on to ask for that alias.
	// The broader IsNeeded also covers a compensation needed only for a
	// CHILD's final shape, where this level never builds a base quantifier;
	// failing those closed would discard usable matches for nothing.
	if c.IsNeededForFiltering() || c.IsFinalNeeded() || c.requiresPrimaryKeyDistinct {
		if _, ok := c.MatchedForEachAliasMaybe(); !ok {
			c.impossible = true
		}
	}
	return c
}

// IsNeeded reports whether applying this compensation would do anything, and it
// is DEFINED as ApplyAllNeeded's own two gates disjoined: isPreFinalNeeded,
// which is what ApplyAllNeeded runs through Apply, and IsFinalNeeded, which is
// what it runs through ApplyFinal.
//
// That identity is the argument for this definition, and it is structural rather
// than empirical: if IsNeeded is false then BOTH gates are false, so
// ApplyAllNeeded is provably the identity function on its input. Every consumer
// branches the same way on it — abstract_data_access_rule.go:580 and
// intersector_primary_key.go:1153 both read "false → emit the expression as is,
// true → ApplyAllNeeded" — so a compensation this reports false for is one those
// call sites would have passed through unchanged anyway. The definition is
// output-identical at every consumer; it just stops the predicate lying.
//
// What it stops lying about is Java's WithSelectCompensation.isNeeded()
// (Compensation.java:528-533), which this narrows in ONE term, deliberately.
// Java recurses with getChildCompensation().isNeeded(), counting the CHILD's
// result compensation — and a child's result compensation can never be applied.
// ForMatch.applyFinal, in both engines (Compensation.java:1051-1074, ApplyFinal
// below), reads only its OWN resultCompensationFunction and never recurses; the
// only recursion into a child is Apply's, which is the pre-final half. Java's
// own applyAllNeededCompensations (Compensation.java:220-229) gates on
// isNeededForFiltering/isFinalNeeded and never on isNeeded, so Java too can act
// only on what these two gates say. A compensation whose sole need is a child's
// result function therefore reports "needed" in Java while applying nothing.
//
// That is not a cosmetic wart. It made the intersection and union folds
// ORDER-DEPENDENT over exactly that shape: such a leg collapses to
// NoCompensation in one grouping and survives as a needed compensation in
// another, so IsNeeded — which intersector_primary_key.go and
// abstract_data_access_rule.go both branch on — answered differently for the
// same set of legs. Adding that shape to the compensation corpus reddens the
// order-independence laws against the Java-literal spelling; run them to see by
// how much, and read the count against the corpus size the test logs rather than
// against a number recorded here.
//
// Recursing with the child's PRE-FINAL need instead drops the unreachable term
// and nothing else: the child's primary-key-distinct obligation and its
// filtering residual both still count, which
// TestForMatchCompensation_NestedPrimaryKeyDistinct pins by applying a nested
// cardinality-only child and requiring the Unique to appear.
// TestForMatchCompensation_AChildsResultCompensationIsUnreachable pins the
// reachability fact the narrowing rests on — teach ApplyFinal to recurse and it
// reddens, which is the signal that this must widen again.
func (c *ForMatchCompensation) IsNeeded() bool {
	return c.isPreFinalNeeded() || c.IsFinalNeeded()
}

// IsImpossible reports whether this compensation is infeasible.
func (c *ForMatchCompensation) IsImpossible() bool {
	return c.impossible
}

// IsNeededForFiltering reports whether this compensation needs to be
// applied for correct filtering. Mirrors Java's
// WithSelectCompensation.isNeededForFiltering() default method.
func (c *ForMatchCompensation) IsNeededForFiltering() bool {
	return c.childCompensation.IsNeededForFiltering() ||
		len(c.GetUnmatchedForEachQuantifiers()) > 0 ||
		!c.predicateCompensationMap.IsEmpty()
}

// IsFinalNeeded reports whether final result-shape compensation is
// needed. Mirrors Java's WithSelectCompensation.isFinalNeeded()
// default method.
func (c *ForMatchCompensation) IsFinalNeeded() bool {
	return c.resultCompensationFn.IsNeeded()
}

// CanBeDeferred reports whether this compensation can be combined with
// subsequent compensations further up the graph. Mirrors Java's
// Compensation.canBeDeferred() default (always returns true).
func (c *ForMatchCompensation) CanBeDeferred() bool {
	return true
}

// GetChildCompensation returns the child (inner) compensation.
func (c *ForMatchCompensation) GetChildCompensation() Compensation {
	return c.childCompensation
}

// GetMatchedQuantifiers returns the set of quantifiers that were
// matched during matching.
func (c *ForMatchCompensation) GetMatchedQuantifiers() []expressions.Quantifier {
	return c.matchedQuantifiers
}

// GetUnmatchedQuantifiers returns the set of quantifiers that were
// NOT matched during matching.
func (c *ForMatchCompensation) GetUnmatchedQuantifiers() []expressions.Quantifier {
	return c.unmatchedQuantifiers
}

// GetUnmatchedForEachQuantifiers returns the subset of unmatched
// quantifiers that are ForEach quantifiers. The result is lazily
// computed and cached.
//
// Mirrors Java's ForMatch.computeUnmatchedForEachQuantifiers() with
// Suppliers.memoize.
func (c *ForMatchCompensation) GetUnmatchedForEachQuantifiers() []expressions.Quantifier {
	c.forEachOnce.Do(func() {
		var result []expressions.Quantifier
		for _, q := range c.unmatchedQuantifiers {
			if q.Kind() == expressions.QuantifierForEach {
				result = append(result, q)
			}
		}
		c.unmatchedForEachQuantifiers = result
	})
	return c.unmatchedForEachQuantifiers
}

// GetCompensatedAliases returns the set of aliases this compensation
// is responsible for. When applied, the caller can be assured that the
// match replacement plus this compensation can replace the quantifiers
// identified by these aliases.
func (c *ForMatchCompensation) GetCompensatedAliases() map[values.CorrelationIdentifier]struct{} {
	return c.compensatedAliases
}

// GetResultCompensationFunction returns the result compensation
// function.
func (c *ForMatchCompensation) GetResultCompensationFunction() *ResultCompensationFunction {
	return c.resultCompensationFn
}

// GetPredicateCompensationMap returns the predicate compensation map.
func (c *ForMatchCompensation) GetPredicateCompensationMap() *PredicateCompensationMap {
	return c.predicateCompensationMap
}

// GetGroupByMappings returns the group-by mappings.
func (c *ForMatchCompensation) GetGroupByMappings() *GroupByMappings {
	return c.groupByMappings
}

// RequiresPrimaryKeyDistinct reports whether this match level must correct
// duplicate cardinality by primary key before applying its final result
// projection. It deliberately does not contribute to
// IsNeededForFiltering: duplicate elimination changes multiplicity, not the
// truth of an existential predicate.
func (c *ForMatchCompensation) RequiresPrimaryKeyDistinct() bool {
	return c.requiresPrimaryKeyDistinct
}

// MatchedForEachAliasMaybe returns the single base ForEach alias this
// compensation rebuilds itself on top of, and whether that alias is
// well-defined.
//
// Applying a compensation means re-introducing a base quantifier over the
// compensated expression and re-pointing the residual predicates and result
// value at it. That has an answer only when exactly one matched quantifier is
// a ForEach supplying the rows: with none there is no alias to rebuild on,
// with several there is no way to choose and the losers' correlations dangle.
// Java asserts this with Iterables.getOnlyElement and crashes; Go reports it
// so callers can drop the match instead of building on a guessed alias.
//
// The compensated aliases must also be exactly the matched ones. That pair of
// sets is what the compensation claims responsibility for; when they disagree
// the compensation is describing a different set of quantifiers than the one
// it is about to rebuild, and composing it (intersect, union) propagates the
// disagreement. Java verifies the equality before selecting the sole ForEach
// for the same reason.
func (c *ForMatchCompensation) MatchedForEachAliasMaybe() (values.CorrelationIdentifier, bool) {
	matchedAliases := make(map[values.CorrelationIdentifier]struct{}, len(c.matchedQuantifiers))
	for _, q := range c.matchedQuantifiers {
		matchedAliases[q.GetAlias()] = struct{}{}
	}
	// Java builds an alias-to-quantifier map here and rejects duplicate keys.
	// A collision is equally invalid in Go: two quantifiers with one alias
	// cannot both be reconstructed or addressed unambiguously.
	if len(matchedAliases) != len(c.matchedQuantifiers) {
		return values.CorrelationIdentifier{}, false
	}
	if len(matchedAliases) != len(c.compensatedAliases) {
		return values.CorrelationIdentifier{}, false
	}
	for alias := range c.compensatedAliases {
		if _, ok := matchedAliases[alias]; !ok {
			return values.CorrelationIdentifier{}, false
		}
	}

	var found values.CorrelationIdentifier
	count := 0
	for _, q := range c.matchedQuantifiers {
		if q.Kind() == expressions.QuantifierForEach {
			found = q.GetAlias()
			count++
		}
	}
	if count != 1 || found.IsZero() {
		return values.CorrelationIdentifier{}, false
	}
	return found, true
}

// String returns a human-readable representation of this compensation.
// Mirrors Java's ForMatch.toString().
func (c *ForMatchCompensation) String() string {
	if c.IsNeeded() {
		if c.IsImpossible() {
			return "needed; impossible"
		}
		return "needed; possible"
	}
	return "not needed; possible"
}

// isPreFinalNeeded reports whether this compensation chain has work that must
// happen before the top-level result projection. It is intentionally separate
// from IsNeededForFiltering: primary-key distinct changes multiplicity, so an
// existential owner must not mistake it for a truth-affecting filter, while an
// ordinary data-access consumer must still apply it.
func (c *ForMatchCompensation) isPreFinalNeeded() bool {
	return compensationIsPreFinalNeeded(c.childCompensation) ||
		c.isLocalFilteringNeeded() ||
		c.requiresPrimaryKeyDistinct
}

func (c *ForMatchCompensation) isLocalFilteringNeeded() bool {
	return len(c.GetUnmatchedForEachQuantifiers()) > 0 ||
		!c.predicateCompensationMap.IsEmpty()
}

func compensationIsPreFinalNeeded(compensation Compensation) bool {
	if compensation == nil {
		return false
	}
	if forMatch, ok := compensation.(*ForMatchCompensation); ok {
		return forMatch.isPreFinalNeeded()
	}
	return compensation.IsNeededForFiltering()
}

// ---------------------------------------------------------------------------
// Derived factory
// ---------------------------------------------------------------------------

// Derived creates a new ForMatchCompensation with this compensation as
// its child. This mirrors Java's Compensation.derived() default
// method.
func (c *ForMatchCompensation) Derived(
	impossible bool,
	predicateCompensationMap *PredicateCompensationMap,
	matchedQuantifiers []expressions.Quantifier,
	unmatchedQuantifiers []expressions.Quantifier,
	compensatedAliases map[values.CorrelationIdentifier]struct{},
	resultCompensationFn *ResultCompensationFunction,
	groupByMappings *GroupByMappings,
) *ForMatchCompensation {
	return c.DerivedWithPrimaryKeyDistinct(
		impossible,
		predicateCompensationMap,
		matchedQuantifiers,
		unmatchedQuantifiers,
		compensatedAliases,
		resultCompensationFn,
		groupByMappings,
		false,
	)
}

// DerivedWithPrimaryKeyDistinct creates a derived compensation and explicitly
// records whether this new match level requires primary-key distinct.
func (c *ForMatchCompensation) DerivedWithPrimaryKeyDistinct(
	impossible bool,
	predicateCompensationMap *PredicateCompensationMap,
	matchedQuantifiers []expressions.Quantifier,
	unmatchedQuantifiers []expressions.Quantifier,
	compensatedAliases map[values.CorrelationIdentifier]struct{},
	resultCompensationFn *ResultCompensationFunction,
	groupByMappings *GroupByMappings,
	requiresPrimaryKeyDistinct bool,
) *ForMatchCompensation {
	return NewForMatchCompensationWithPrimaryKeyDistinct(
		impossible,
		c, // this compensation becomes the child
		predicateCompensationMap,
		matchedQuantifiers,
		unmatchedQuantifiers,
		compensatedAliases,
		resultCompensationFn,
		groupByMappings,
		requiresPrimaryKeyDistinct,
	)
}

// DerivedCompensation creates a new ForMatchCompensation with `parent`
// as its child compensation. This is the package-level equivalent of
// Java's Compensation.derived() default method, usable with any
// Compensation (not just ForMatchCompensation).
func DerivedCompensation(
	parent Compensation,
	impossible bool,
	predicateCompensationMap *PredicateCompensationMap,
	matchedQuantifiers []expressions.Quantifier,
	unmatchedQuantifiers []expressions.Quantifier,
	compensatedAliases map[values.CorrelationIdentifier]struct{},
	resultCompensationFn *ResultCompensationFunction,
	groupByMappings *GroupByMappings,
) *ForMatchCompensation {
	return DerivedCompensationWithPrimaryKeyDistinct(
		parent,
		impossible,
		predicateCompensationMap,
		matchedQuantifiers,
		unmatchedQuantifiers,
		compensatedAliases,
		resultCompensationFn,
		groupByMappings,
		false,
	)
}

// DerivedCompensationWithPrimaryKeyDistinct is the explicit cardinality-aware
// form of DerivedCompensation. Existing callers retain the default false mode.
func DerivedCompensationWithPrimaryKeyDistinct(
	parent Compensation,
	impossible bool,
	predicateCompensationMap *PredicateCompensationMap,
	matchedQuantifiers []expressions.Quantifier,
	unmatchedQuantifiers []expressions.Quantifier,
	compensatedAliases map[values.CorrelationIdentifier]struct{},
	resultCompensationFn *ResultCompensationFunction,
	groupByMappings *GroupByMappings,
	requiresPrimaryKeyDistinct bool,
) *ForMatchCompensation {
	// Java uses Verify.verify here (crashes on violation). Go returns
	// an impossible compensation instead of panicking — matches the
	// "never panic in library code" principle while preserving the
	// invariant semantics (an impossible compensation is never applied).
	//
	// The quantifier term below is ALL unmatched quantifiers, while IsNeeded and
	// IsNeededForFiltering count only the unmatched FOREACH ones. That reads like
	// a Go inconsistency and is not: Java's Verify uses
	// `!unmatchedQuantifiers.isEmpty()` (Compensation.java:435-436) while its
	// isNeeded family uses `getUnmatchedForEachQuantifiers()`
	// (Compensation.java:528-539). Both are ported as written. Aligning the two
	// would be a silent parity break, so it is stated here rather than left to
	// look like an oversight.
	//
	// And the difference is safe in a specific direction, which is the part that
	// makes it harmless rather than merely faithful. The two terms serve
	// different roles — this is a CONSTRUCTION guard, IsNeeded is a question
	// about what will be applied — and the guard's term is the SUPERSET:
	// GetUnmatchedForEachQuantifiers filters unmatchedQuantifiers by kind, so
	// every quantifier that can make IsNeeded true also satisfies this guard.
	// The asymmetry can only make the guard more permissive; it can never mark
	// a genuinely-needed compensation impossible.
	if !impossible &&
		len(unmatchedQuantifiers) == 0 &&
		predicateCompensationMap.IsEmpty() &&
		!resultCompensationFn.IsNeeded() &&
		!compensationIsPreFinalNeeded(parent) &&
		!requiresPrimaryKeyDistinct {
		impossible = true
	}

	return NewForMatchCompensationWithPrimaryKeyDistinct(
		impossible,
		parent,
		predicateCompensationMap,
		matchedQuantifiers,
		unmatchedQuantifiers,
		compensatedAliases,
		resultCompensationFn,
		groupByMappings,
		requiresPrimaryKeyDistinct,
	)
}

// unionQuantifiersOrdered unions two quantifier lists preserving first-seen
// insertion order, deduplicating by alias — the Go analog of Java's
// LinkedIdentitySet union in Compensation.intersect/union. Determinism here
// is load-bearing: the result feeds compensation expression trees whose
// shape participates in plan identity.
func unionQuantifiersOrdered(a, b []expressions.Quantifier) []expressions.Quantifier {
	seen := make(map[values.CorrelationIdentifier]struct{}, len(a)+len(b))
	out := make([]expressions.Quantifier, 0, len(a)+len(b))
	for _, list := range [][]expressions.Quantifier{a, b} {
		for _, q := range list {
			if _, dup := seen[q.GetAlias()]; dup {
				continue
			}
			seen[q.GetAlias()] = struct{}{}
			out = append(out, q)
		}
	}
	return out
}
