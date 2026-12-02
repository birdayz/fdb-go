// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// SemanticAnalyzer.java, LogicalOperator.java, and others),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"sync/atomic"

	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/query/semantic"
	recordlayer "fdb.dev/pkg/recordlayer"
)

// A block's stars are expanded to the columns of its FROM scope before the block is
// built, so that the build reads the explicit select list and runs once (Java expands
// them against the select-where operator, QueryVisitor.java:275-286). A star that
// cannot be expanded does not stop the build: the block is built over the star as it
// was, and the fault is reported where the expansion has always reported it, after
// the block's WHERE and ON faults and the unknown-function check, so no diagnostic
// moves. The one block still built twice is a sole qualified star beside an aggregate
// (rebuildsOverStars).

// blockHasStar reports whether the block's select list may hold a star for the
// expansion to replace: a sole qualified star, a bare star (or an aggregate-only list,
// which holds no items either), or a star beside other items. It does not look at the
// block's aggregates: whether a bare star over them is left as it is, and a sole
// qualified star beside them is not, is the expansion's own to say.
func blockHasStar(cls *selectClassification) bool {
	return cls.projQualifier != "" || cls.projItems == nil || hasStarItem(cls.projItems)
}

// writesStar reports whether the select list as it was written holds a star. The
// classification keeps that apart from the list's items, in the sole qualifier and in
// the element each output slot came from, whatever the block's aggregates; the
// oracle's population is the blocks that write one, whichever of them the gate admits.
func writesStar(cls *selectClassification) bool {
	if cls.projQualifier != "" || hasStarItem(cls.projItems) {
		return true
	}
	for _, slot := range cls.selectSlots {
		switch slot.source.(type) {
		case *antlrgen.SelectStarElementContext, *antlrgen.SelectQualifierStarElementContext:
			return true
		}
	}
	return false
}

// expandBlockStars replaces the stars of the block's select list with the columns
// they name, in place. changed is false when the list is already explicit, or is a bare
// star over sources whose visible attributes are the physical row.
func expandBlockStars(sq *selectQuery, md *recordlayer.RecordMetaData, templateName string, cteScopes map[string]semantic.ScopeSource) (changed bool, err error) {
	// `SELECT a.*` alone leaves projItems nil, which a build reads as SELECT *, so
	// it is expanded as a star beside other items is.
	if sq.projQualifier != "" && sq.projItems == nil {
		normalizeSoleQualifiedStar(sq)
		changed = true
	}
	// A bare `SELECT *` over version-storing base tables expands into an explicit
	// non-ephemeral projection (the __ROW_VERSION pseudo-field must not surface
	// through the star — Java's nonEphemeralVisible star over the ephemeral
	// table-access attribute).
	expanded, err := expandBareStarFromScope(sq, md, templateName, cteScopes)
	if err != nil {
		return changed, err
	}
	changed = changed || expanded
	if hasProjectionStar(sq) {
		if err := expandProjectionStars(sq, md, templateName, cteScopes); err != nil {
			return changed, err
		}
		changed = true
	}
	return changed, nil
}

// starList is the part of a block's classification the expansion rewrites.
type starList struct {
	items     []projItem
	slots     []selectOutputSlot
	qualifier string
}

func (l *starList) applyTo(cls *selectClassification) {
	cls.projItems, cls.selectSlots, cls.projQualifier = l.items, l.slots, l.qualifier
}

// starPass is how one block's expansion ended. before is the block as the expansion
// was given it, kept only while a test observes the expansion, and only for a block
// that writes a star. deferred is the expanded list of a block that is still built over
// the list as it was written and then built again over the expanded one (see
// rebuildsOverStars); the block's classification is not changed until then.
type starPass struct {
	changed  bool
	err      error
	before   *selectQuery
	deferred *starList
}

// rebuildsOverStars reports whether a block's expansion is still followed by a build
// over the expanded list of a second, text-only builder: a sole qualified star beside
// an aggregate (of HAVING or ORDER BY, or of the list), which the visitor's own build
// of the expanded list reads another way. Every such block ends in a diagnostic of the
// aggregates' own (XX000 "projection name provenance", 0AF00 "ORDER BY aggregate
// expression has no aggregate output owner", a type mismatch of an INSERT) or in a plan
// that returns the aggregate row without the star's columns. That behaviour is kept
// as it was, to be corrected where it is a fault of its own, not here; the rebuild goes
// with it.
func rebuildsOverStars(cls *selectClassification) bool {
	return cls.projItems == nil && cls.projQualifier != "" && (cls.countStar || len(cls.aggCols) > 0)
}

// rebuild expands a deferred pass over sq and builds the block again, as the
// expansion did before it was made ahead of the build; the operator is nil when the
// build made none.
func (p starPass) rebuild(sq *selectQuery, md *recordlayer.RecordMetaData, templateName string, cteScopes map[string]semantic.ScopeSource) logical.LogicalOperator {
	p.deferred.applyTo(&sq.selectClassification)
	sq.resolvesToTable = newUnnestTableResolver(md, templateName)
	op := buildLogicalPlanForSelect(sq)
	p.tell(op, &sq.selectClassification, md, templateName, cteScopes, sq.limit, sq.offset)
	return op
}

// expandStars is expandBlockStars that leaves sq as it was when the expansion fails.
func expandStars(sq *selectQuery, md *recordlayer.RecordMetaData, templateName string, cteScopes map[string]semantic.ScopeSource) (pass starPass) {
	if md == nil {
		return pass
	}
	if starObserver.Load() != nil && writesStar(&sq.selectClassification) {
		before := *sq
		pass.before = &before
	}
	if !blockHasStar(&sq.selectClassification) {
		return pass
	}
	work := *sq
	if pass.changed, pass.err = expandBlockStars(&work, md, templateName, cteScopes); pass.err != nil || !pass.changed {
		pass.changed = false
		return pass
	}
	list := &starList{work.projItems, work.selectSlots, work.projQualifier}
	if rebuildsOverStars(&sq.selectClassification) {
		pass.deferred = list
		return pass
	}
	list.applyTo(&sq.selectClassification)
	return pass
}

// expandClassifiedStars expands the stars of a classification over the scope of
// the block's FROM, which the FROM build has finished with.
func (v *PlanVisitor) expandClassifiedStars(cls *selectClassification, fs *fromSource) starPass {
	if v.md == nil || !(blockHasStar(cls) || writesStar(cls)) {
		return starPass{}
	}
	sq := selectQueryFromClassification(cls, fs)
	sq.enclosingScope = v.enclosingScope
	rememberTemplateAliasTableQualifiers(sq, newUnnestTableResolver(v.md, v.templateName))
	pass := expandStars(sq, v.md, v.templateName, singleSourceQueryBlockCTEScopes(sq, v.cteScopes, v.cteOnScopes))
	if pass.changed && pass.deferred == nil {
		cls.projItems, cls.selectSlots, cls.projQualifier = sq.projItems, sq.selectSlots, sq.projQualifier
	}
	return pass
}

// starExpansion is what a test that observes the expansion is told of a block: the
// block with its stars, how the expansion ended, and the operator the build made over
// the result, before any upgrade of it.
type starExpansion struct {
	before       *selectQuery
	after        *selectClassification
	changed      bool
	err          error
	op           logical.LogicalOperator
	md           *recordlayer.RecordMetaData
	templateName string
	cteScopes    map[string]semantic.ScopeSource
}

// starObserver, when set, is told of every block that writes a star, whether its stars
// were expanded, refused or left as they were. Tests set it to hold the expansion to an
// oracle; it is nil in production.
var starObserver atomic.Pointer[func(starExpansion)]

// observe tells the observer of the pass; after is the block's classification as the
// build read it, and limit and offset are the block's, which the block's clauses carry
// when the visitor built it. A deferred pass is told of when the block is built again.
func (p starPass) observe(op logical.LogicalOperator, after *selectClassification, md *recordlayer.RecordMetaData, templateName string, cteScopes map[string]semantic.ScopeSource, limit, offset int64) {
	if p.deferred == nil {
		p.tell(op, after, md, templateName, cteScopes, limit, offset)
	}
}

func (p starPass) tell(op logical.LogicalOperator, after *selectClassification, md *recordlayer.RecordMetaData, templateName string, cteScopes map[string]semantic.ScopeSource, limit, offset int64) {
	if p.before == nil {
		return
	}
	if obs := starObserver.Load(); obs != nil {
		p.before.limit, p.before.offset = limit, offset
		(*obs)(starExpansion{before: p.before, after: after, changed: p.changed, err: p.err, op: op, md: md, templateName: templateName, cteScopes: cteScopes})
	}
}
