// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// SemanticAnalyzer.java, DdlVisitor.java, LogicalOperator.java, and others),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"errors"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/relapi"
)

// (2) Resolve projection columns through the scope.
func resolveProjectionColumns(env blockEnv, op logical.LogicalOperator, sq *selectQuery, resolver *expr.Resolver) error {
	if resolver := aggregateClauseResolver(resolver, sq, env.md); resolver != nil && sq.projItems != nil && len(sq.aggCols) == 0 && !sq.countStar {
		proj := findProjection(op)
		for i, item := range sq.projItems {
			if err := resolveProjectionColumn(resolver, sq, proj, i, item.col, env.quirks.castAfterOn); err != nil {
				return err
			}
		}
	}
	return nil
}

// resolveProjectionColumn resolves one projection column through the scope and
// records its bound value on the logical projection.
func resolveProjectionColumn(resolver *expr.Resolver, sq *selectQuery, proj *logical.LogicalProject, i int, col projCol, castAfterOn bool) error {
	if col.bound != nil {
		if proj == nil || i >= len(proj.Projections) {
			return api.NewError(api.ErrCodeInternalError, "star attribute has no logical projection slot")
		}
		if proj.ProjectedValues == nil {
			proj.ProjectedValues = make([]values.Value, len(proj.Projections))
		}
		proj.ProjectedValues[i] = col.bound
		return nil
	}

	if i < len(sq.projItems) && sq.projItems[i].expr != nil {
		return bindProjectionExpression(resolver, sq, proj, i, castAfterOn)
	}
	if col.bare != "" {
		if err := resolveColumnRefStructural(resolver, col.bare, col.qualifier, col.qualified, col.segs); err != nil {
			return err
		}
	} else if err := resolveColumnName(resolver, col.name); err != nil {
		return err
	}
	// A BARE column that binds to a lateral-unnest SHADOWING source
	// (`FROM t, t.arr AS v, …`) must be projected QUALIFIED to the unnest
	// correlation (`v.v`), not as a bare `v`. The unnest element flows the
	// merged row under both bare `v` and qualified `v.v`, but a LATER FROM
	// item with its own `v` overwrites the bare key last-leg-wins in
	// mergeRows; the qualified `v.v` survives (dotted keys are preserved
	// verbatim). Without this the bare projection reads the wrong column
	// (P2, silent-wrong). RFC-142.
	if !col.qualified && col.bare != "" && proj != nil {
		if err := bindSimpleTableBareColumn(resolver, proj, i, col); err != nil {
			return err
		}
	}
	if col.qualified && proj != nil {
		return bindSimpleTableQualifiedColumn(resolver, sq, proj, i, col)
	}
	return nil
}

// bindProjectionExpression binds the walked value of a computed projection
// slot, surfacing the semantic faults that must not fall back to the name
// channel.
func bindProjectionExpression(resolver *expr.Resolver, sq *selectQuery, proj *logical.LogicalProject, i int, castAfterOn bool) error {
	if proj != nil {
		item, err := sq.projectionItem(resolver, i)
		if err != nil {
			return err
		}
		wv, walkErr := item.AsExpression()
		if walkErr != nil {
			if ie := internalWalkError(walkErr); ie != nil {
				return ie
			}
			var corrErr *CorrelatedExistsError
			if errors.As(walkErr, &corrErr) {
				return corrErr
			}
			// A failed identifier is a semantic error, not an
			// unsupported-shape decline. Keep the first projection's
			// full reference instead of reporting a later column.
			var missing *semantic.ColumnNotFoundError
			if errors.As(walkErr, &missing) {
				return mapColumnResolveError(walkErr, missing.Reference())
			}
			// The plan-time cast-pair gate's own rejection
			// (ResolveCast → 22F3H "No cast defined") must
			// surface verbatim: the name-channel fallback
			// below cannot plan the cast either and would
			// die later as an opaque 0AF00. Other walk
			// failures keep the fallback — they are
			// unwalkable-shape declines the legacy channel
			// may still plan.
			var apiErr *api.Error
			if errors.As(walkErr, &apiErr) && apiErr.Code == api.ErrCodeInvalidCast && !castAfterOn {
				return apiErr
			}
		}
		if walkErr == nil && wv != nil {
			if proj.ProjectedValues == nil {
				proj.ProjectedValues = make([]values.Value, len(proj.Projections))
			}
			if i < len(proj.ProjectedValues) {
				proj.ProjectedValues[i] = wv
			}
		}
	}
	return nil
}

// bindSimpleTableBareColumn binds a bare column that resolves to a lateral
// unnest shadowing source or through the scope.
func bindSimpleTableBareColumn(resolver *expr.Resolver, proj *logical.LogicalProject, i int, col projCol) error {
	id := semantic.FromNormalized(col.bare)
	qv, ok, qerr := resolver.ResolveColumnShadowingQualified(semantic.Identifier{}, id)
	if qerr == nil && ok {
		if proj.ProjectedValues == nil {
			proj.ProjectedValues = make([]values.Value, len(proj.Projections))
		}
		if i < len(proj.ProjectedValues) {
			proj.ProjectedValues[i] = qv
		}
	}
	var unresShadow *expr.UnresolvableOrdinalError
	if errors.As(qerr, &unresShadow) {
		// Born-baked (slice 2): the scope bound the name but the
		// source cannot answer a plan-time ordinal — never fall
		// through to the name channel.
		return unresShadow
	}
	// A BARE non-shadowed column resolves through the scope so the
	// projection carries the construction-bound ordinal, by the SAME
	// shape rule the qualified site uses (resolveBaked). An
	// unresolvable name or a lazy result keeps the translator's name
	// emission unchanged.
	//
	// This used to accept ONLY the childless single-source bind, and
	// that is what made a bare reference lose an ordinal a qualified
	// one kept: over a multi-source FROM the resolver takes its
	// CORRELATED arm and hands back a QOV-child value, which the old
	// test rejected — leaving the slot nil with a good ordinal in
	// hand, for translateProjectOverExistsFilter to mint a lazy
	// carrier it has no bake pass to recover (RFC-223 §2).
	//
	// childlessOK=true preserves the single-source bind exactly. It
	// cannot admit a childless bake over a join: `needsQualification`
	// routes every multi-source bare resolution through the
	// correlated arm, so no childless value is produced there in the
	// first place.
	if proj.ProjectedValues == nil || (i < len(proj.ProjectedValues) && proj.ProjectedValues[i] == nil) {
		rv, rerr := resolveBareProjectionValue(resolver, col.bare)
		if rerr == nil {
			if resolved := resolveProjectionValue(rv); resolved != nil {
				if proj.ProjectedValues == nil {
					proj.ProjectedValues = make([]values.Value, len(proj.Projections))
				}
				if i < len(proj.ProjectedValues) {
					proj.ProjectedValues[i] = resolved
				}
			}
		}
		var unresIdent *expr.UnresolvableOrdinalError
		if errors.As(rerr, &unresIdent) {
			return unresIdent
		}
	}
	return nil
}

// bindSimpleTableQualifiedColumn binds a qualified projection column, per
// attribute over joins and through the identifier path otherwise.
func bindSimpleTableQualifiedColumn(resolver *expr.Resolver, sq *selectQuery, proj *logical.LogicalProject, i int, col projCol) error {
	if proj.ProjectedValues == nil {
		proj.ProjectedValues = make([]values.Value, len(proj.Projections))
	}
	if len(sq.joins) > 0 {
		// Qualified projections over joins run the per-attribute
		// check (Java's 42702), and a reference binding to a
		// LATER duplicate-alias leg is emitted QOV-correlated to
		// that leg's binding so the ordinal bake addresses the
		// right quantifier. Every other reference keeps the
		// alias-keyed merged-row read.
		qv, qerr := resolver.ResolveQualifiedProjectionPath(
			colRefIdentifiers(col.bare, col.qualifier, col.qualified, col.segs))
		if qerr != nil {
			var ambigErr *semantic.AmbiguousColumnError
			if errors.As(qerr, &ambigErr) {
				return api.NewErrorf(api.ErrCodeAmbiguousColumn,
					"Ambiguous reference %s", ambigErr.Reference())
			}
			return qerr
		}
		if i < len(proj.ProjectedValues) {
			if qv != nil {
				proj.ProjectedValues[i] = qv
			} else if bv := resolveQualifiedProjectionValuePath(resolver,
				colRefIdentifiers(col.bare, col.qualifier, col.qualified, col.segs)); bv != nil {
				// A qualified projection over a join emits the
				// resolver's QUANTIFIER-ADDRESSED source-relative
				// baked reference — the executor binds the leg
				// window off the merged row's own leg boundaries
				// (rowLegsBinder), so the read is positional. A
				// DUPLICATED bare leaf keeps its QUALIFIED datum
				// key (alias-pinned) so the two same-named columns
				// do not collapse; a unique leaf keys bare.
				proj.ProjectedValues[i] = bv
				if bareLeafDuplicated(sq.projItems, i) {
					mintQualifiedDatumKey(proj, i, col)
				}
			} else {
				// Born-baked (slice 3; the dup-alias flat-name
				// carve-out is RETIRED — a duplicated qualifier
				// bakes QOV(binding) per-attribute above, first
				// leg included, since only later duplicates were
				// renamed and QOV(alias) addresses exactly one
				// leg; ambiguous dup reads die 42702 upstream):
				// a validated qualified projection that cannot
				// bake a leg-window ordinal must fail the plan,
				// never mint a lazy name read.
				return &expr.UnresolvableOrdinalError{Field: col.bare, Source: col.qualifier}
			}
		}
	} else {
		if rv, err := resolver.ResolveIdentifierPath(
			colRefIdentifiers(colBareOrName(col), col.qualifier, col.qualified, col.segs)); err == nil {
			if i < len(proj.ProjectedValues) {
				proj.ProjectedValues[i] = rv
			}
		}
	}
	return nil
}
