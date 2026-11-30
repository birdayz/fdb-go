// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// SemanticAnalyzer.java, DdlVisitor.java, LogicalOperator.java, and others),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"errors"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/unicode15"
)

// bareLeafDuplicated reports whether the BARE leaf of projection column i
// collides (case-insensitive) with another projection column's EFFECTIVE
// output label (its alias when aliased, else its bare leaf) — the shape whose
// OUTPUT must stay QUALIFIED (`SELECT a.k, b.k` → columns A.K/B.K;
// `SELECT t1.id AS id, t2.id` → the second stays T2.ID, colliding with the
// alias), the name model's disambiguation rule that keeps two same-named leg
// columns from collapsing in the datum map. A UNIQUE leaf keys bare.
func bareLeafDuplicated(projCols []projCol, projAliases []string, i int) bool {
	if i >= len(projCols) {
		return false
	}
	// Structured bare segments — a delimited identifier containing a literal
	// dot is one leaf, never a last-dot split of the rendering.
	leaf := colBareOrName(projCols[i])
	for j, c := range projCols {
		if j == i {
			continue
		}
		other := colBareOrName(c)
		if j < len(projAliases) && projAliases[j] != "" {
			other = projAliases[j]
		}
		if unicode15.EqualFold(other, leaf) {
			return true
		}
	}
	return false
}

// mintQualifiedDatumKey pins projection slot i's QUALIFIED spelling as its
// output alias so a duplicated bare leaf does not collapse two legs' columns
// into one entry of the executor's name-keyed row map, and RECORDS that the
// machinery — not the user's `AS` — wrote that name.
//
// The two halves are one act and must stay one act: an alias whose provenance
// went unrecorded is indistinguishable from `AS "A.K"`, and the result-set
// label site then has nothing to decide on but the spelling. Both callers (the
// PlanVisitor's qualified-projection bind and its logical-predicate twin) go
// through here for exactly that reason.
//
// An existing alias is left alone: the user named the slot, so there is no
// collision to break and nothing to mark.
func mintQualifiedDatumKey(proj *logical.LogicalProject, i int, col projCol) {
	if proj.Aliases == nil {
		proj.Aliases = make([]string, len(proj.Projections))
	}
	if proj.AliasMinted == nil {
		proj.AliasMinted = make([]bool, len(proj.Projections))
	}
	if proj.AliasSources == nil {
		proj.AliasSources = make([]values.ProjectionAliasSource, len(proj.Projections))
	}
	if i < len(proj.Aliases) && proj.Aliases[i] == "" {
		proj.Aliases[i] = unicode15.ToUpperString(col.name)
		if i < len(proj.AliasMinted) {
			proj.AliasMinted[i] = true
		}
		// The parse-tree segment vector is the authority. In particular,
		// `A.N.SK` was authored against source A; splitting the rendered alias
		// at its last dot would manufacture source A.N, while reading the later
		// physical Value can produce `_current`. If segments were not captured,
		// leave the source absent rather than guess from the alias bytes.
		if i < len(proj.AliasSources) && col.qualified && len(col.segs) > 1 {
			proj.AliasSources[i] = values.NewProjectionAliasSource(
				values.NamedCorrelationIdentifier(col.segs[0]))
		}
	}
}

// resolveBaked is the ONE shape test for "did the resolver hand back a
// plan-time-baked reference this site may keep". Both the bare and the qualified
// resolution sites call it, because a bare spelling and a qualified spelling of
// the same column must resolve by the same rule — Java's
// SemanticAnalyzer.resolveCorrelatedIdentifier asserts qualification and then
// delegates to the very same resolveIdentifier, so qualification is a
// PRECONDITION and never a different algorithm (RFC-223 §3). Two inline copies of
// this predicate are how the two sites drifted into accepting disjoint shapes,
// which is the defect RFC-223 removes; keeping it one function is what stops
// them drifting apart again.
//
// It owns the SHAPE test ONLY. The explicit-qualifier precondition stays at the
// qualified call site, where it is a precondition rather than a property of the
// value, and the two must not fuse: importing the shape test without its
// precondition is exactly how a widened predicate can admit a population it was
// never measured against.
//
// The two admissible shapes:
//
//   - CHILD-BEARING + leg-relative unpinned — the merged-row shape. The executor
//     binds the leg's window off the merged row's own leg boundaries
//     (rowLegsBinder), so the ordinal reads positionally over the composed row.
//     Always admissible.
//   - CHILDLESS + source-relative — an ordinal relative to the reference's OWN
//     source row, correct where there is no leg choice to lose. Over a merged
//     row it would address another leg's slot. `upgradeAggregateOperands`
//     (`logical_predicate.go`, the aggregate GROUP-key filler) states that same
//     rule inline as `len(sq.joins) == 0`, with "on a join, childless would lose
//     the defining leg and remains forbidden".
//
// childlessOK IS AN UNMEASURED PRECAUTION, AND SAYING SO IS THE POINT. Setting
// it true at BOTH call sites — the context-free union — was tried and produces a
// byte-identical plan-shape golden and a fully green suite, so no measurement
// says the parameter is load-bearing. It is kept as defence-in-depth for the one
// failure it prevents, which is the expensive kind: a childless ordinal read
// over a merged row is a SILENT wrong-slot read, not a loud decline. A guard
// against a silent failure is worth keeping without a reproducer; it is not
// worth claiming a reproducer it does not have.
//
// It is also a GO-ONLY artifact and does not follow from Java.
// `SemanticAnalyzer.resolveIdentifier` is a lookup plus two asserts — no fork,
// no context parameter — so the "Java has one function, Go gets one function"
// argument (RFC-223 §3) is only half-honoured by a single function that applies
// different rules to its two callers. The honest statement is that Go has one
// SITE for the rule, which is what stops the two spellings drifting apart, and
// that the context parameter is a Go-side addition.
//
// A non-FieldValue, a lazy result, or a shape the caller did not admit returns
// nil, leaving the caller's existing emission — loud at runtime, never a silent
// wrong-slot read.
func resolveBaked(rv values.Value, _ bool) values.FieldValue {
	fv, isFV := values.AsFieldValue(rv)
	if !isFV {
		return nil
	}
	if _, isQOV := values.AsQuantifiedObjectValue(fv.ChildValue()); isQOV && !fv.Path().IsFrontierPinned() {
		return fv
	}
	return nil
}

// resolveProjectionValue keeps either exact resolver shape a SELECT slot may
// own: a field access baked against a declared row, or the whole-object QOV of
// a scalar or struct lateral-unnest binding. WITH ORDINALITY takes the first form (AS and
// AT are distinct fields of one exact two-slot row); non-ordinal UNNEST takes
// the second (the element itself is the flowed object).
func resolveProjectionValue(rv values.Value) values.Value {
	if baked := resolveBaked(rv, true); baked != nil {
		return baked
	}
	if qov, ok := values.AsQuantifiedObjectValue(rv); ok {
		return qov
	}
	return nil
}

// resolveBareProjectionValue resolves the parser's normalized bare spelling
// first, then applies the same folded fallback used by
// resolveColumnRefStructural. Synthesized derived/virtual sources currently
// register some DDL-backed names folded while preserving explicit AS/AT names;
// resolving the Value must make exactly the same choice as the preceding
// validation or a validated SELECT slot can be left nil.
func resolveBareProjectionValue(resolver *expr.Resolver, bare string) (values.Value, error) {
	rv, err := resolver.ResolveIdentifier(semantic.Identifier{}, semantic.FromNormalized(bare))
	if err == nil {
		return rv, nil
	}
	var notFound *semantic.ColumnNotFoundError
	if !errors.As(err, &notFound) {
		return nil, err
	}
	return resolver.ResolveIdentifier(semantic.Identifier{}, semantic.NewUnquoted(bare))
}

// resolveQualifiedBaked resolves a QUALIFIED column reference through the scope
// and returns it ONLY when the resolver produced a QUANTIFIER-ADDRESSED BAKED
// reference (a QOV-child SourceRelativeBaked node — a construction-bound
// ordinal). The executor binds the leg's window off the
// merged row's own leg boundaries (rowLegsBinder), so the source-relative
// ordinal reads positionally over the composed row. A CHILDLESS bake carries an
// ordinal relative to its OWN source row (would misread another leg's slot over
// a merged row) — excluded. A DUPLICATE plain alias (`FROM p AS a, q AS a`)
// declines (stays display-keyed, loud). Any resolution error or lazy result
// returns nil, keeping the caller's legacy emission (loud at runtime, never a
// silent wrong-slot read).
func resolveQualifiedBaked(resolver *expr.Resolver, ref colRef) values.Value {
	if !ref.isQualified() {
		return nil
	}
	return resolveQualifiedBakedPath(resolver,
		[]semantic.Identifier{semantic.FromNormalized(ref.table), semantic.FromNormalized(ref.bare())})
}

// resolveQualifiedBakedPath is resolveQualifiedBaked over the full segment
// list. A reference that DESCENDS into a struct on the join path must resolve
// through every segment: collapsing `a.n.sk` to a (qualifier, name) pair asks
// the scope for a source named "A.N", which resolves to nothing and left the
// projection with no baked value at all.
func resolveQualifiedBakedPath(resolver *expr.Resolver, segs []semantic.Identifier) values.Value {
	if len(segs) < 2 {
		return nil
	}
	rv, err := resolver.ResolveIdentifierPath(segs)
	if err != nil || rv == nil {
		return nil
	}
	// childlessOK=false: a qualified reference is resolved here precisely
	// because a leg choice exists, so a source-row-relative ordinal would lose
	// the leg it names. The single-source case, where the qualifier is redundant
	// and childless IS correct, is handled by the caller that can prove it —
	// `logical_predicate.go`'s `len(sq.joins) == 0` arm.
	if fv := resolveBaked(rv, false); fv != nil {
		return fv
	}
	return nil
}

// resolveQualifiedProjectionValuePath is the qualified projection caller's
// exact-value gate. Most sources resolve to a FieldValue baked against their
// declared row, but a non-ordinal lateral unnest flows the element as
// the whole QuantifiedObjectValue. Rejecting that second exact shape made a
// correctly expanded `V.*` report that V declared no column order even though
// the source's declared contract is precisely the whole-element QOV.
func resolveQualifiedProjectionValuePath(resolver *expr.Resolver, segs []semantic.Identifier) values.Value {
	if len(segs) < 2 {
		return nil
	}
	rv, err := resolver.ResolveIdentifierPath(segs)
	if err != nil || rv == nil {
		return nil
	}
	return resolveProjectionValue(rv)
}
