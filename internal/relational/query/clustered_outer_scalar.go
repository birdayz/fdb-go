// Portions derived from FoundationDB Record Layer (Value.java, FieldValue.java),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package query

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/unicode15"
)

// Shape 1 — the CLUSTERED-OUTER correlated-scalar ordinal seed.
//
// A correlated scalar subquery in the projection over a MULTI-TABLE outer FROM
// (`SELECT c.name, (SELECT o.amount FROM orders o WHERE o.id = c.id) FROM
// customers c, extras e ...`) was BROKEN on the name model: the level-2 outer
// quantifier carries only the RIGHTMOST leaf's alias, so a correlation to any
// other leg either failed to plan (comma clusters — the inner's correlation
// never matched the outer quantifier, no NLJ implemented) or returned a SILENT
// NULL (JOIN..ON / LEFT-join outers — the leg alias was unbound at eval).
//
// The ordinal path fixes the GATED-cluster class end-to-end:
//   - the outer cluster translates FRESH (enclosure lift) so it gates and
//     flows a positional row;
//   - the level-2 seed's outer leg is ONE full ordinal run over a
//     fresh-unique concat QOV, fields named DOTTED `LEG.COL` so the level-2
//     output row stays name-addressable for the projections above;
//   - the inner plan's correlated leg refs are PULLED UP onto the concat QOV
//     (Java `Value.pullUp` / `Quantifier.pullUpResultColumns`:
//     `FieldValue.ofOrdinalNumber` over the immediate quantifier), baked as
//     `ofOrdinal(QOV(outer, concat), legStart+idx)` — ALL legs, including the
//     rightmost: a lazy name read against a positional binding is a
//     mixed-model read.
// Ungated outers (LEFT-box, unnest, existential-carrying, dup-alias) keep the
// name-model fallback for rightmost-only correlation (works today) and DECLINE
// (clean plan error) for KNOWN non-rightmost correlation — CORRECT or LOUD for
// every ref the walk can prove. (A non-rightmost ref hiding in an
// un-enumerated carrier — union arm, subquery rider — is invisible to the
// classifier and keeps the pre-existing fallback behavior; the guarantee is scoped
// to provable refs.) The fresh-unique outer
// correlation id (the unique-correlation-id principle) structurally rules out the
// DIVERGENT-baked-types collision between the level-2 concat type and the
// cluster's own rightmost leg type.

// clusterPullUp is the resolved spine of the gated clustered-outer ordinal
// path: the fresh level-2 outer correlation, the cluster's flat concat type,
// and the FROM-order per-leg column spans that map `LEG.COL` to a global
// ordinal of the concat.
type clusterPullUp struct {
	outerCorr    values.CorrelationIdentifier
	concatType   *values.RecordType
	legs         []clusterLegSpan
	legByBinding map[string]clusterLegSpan
	// missed flips when the bake meets a leg reference it cannot map (a column
	// absent from the leg's type) — the caller must then decline the ordinal
	// path (design ruling (iv): never a silent partial bake).
	missed bool
}

// clusterLegSpan is one plain (non-box) leg's span within the flat concat.
// Spans key by the leg's BINDING correlation (== the alias for every
// non-duplicate leg; the parser-minted Q$DUPN for a later duplicate), the
// same name the resolver's QOV emissions carry — display aliases never key
// a span (two duplicate legs would collide last-wins).
type clusterLegSpan struct {
	binding string             // UPPER leg binding
	start   int                // global ordinal of the leg's first column
	typ     *values.RecordType // the leg's own flowed type
}

// peelToClusterJoin walks row-shape-preserving unaries (WHERE filters without
// subquery riders, LIMIT, ORDER BY, DISTINCT) from the csq project's input
// down to the outer cluster join. nil when the outer is single-source or the
// chain contains anything else — the caller then keeps the existing paths.
func peelToClusterJoin(op logical.LogicalOperator) *logical.LogicalJoin {
	for {
		switch o := op.(type) {
		case *logical.LogicalJoin:
			return o
		case *logical.LogicalFilter:
			if len(o.ExistsSubqueries) > 0 || len(o.ScalarSubqueries) > 0 ||
				len(o.CorrelatedScalarSubqueries) > 0 {
				return nil
			}
			op = o.Input
		case *logical.LogicalLimit:
			op = o.Input
		case *logical.LogicalSort:
			op = o.Input
		case *logical.LogicalDistinct:
			op = o.Input
		default:
			return nil
		}
	}
}

// buildClusterPullUp assembles the pull-up spine for a GATED cluster join.
// nil (decline) when a gathered leg is itself a join box (dotting its buried
// columns with the box alias would mis-name them), unaliased, or untypeable.
// Must only be called when the wedge gate admitted j — ordinalLegType on a
// name-model join leg panics by design (gate mis-scope).
func (t *cascadesTranslator) buildClusterPullUp(tc translateCtx, j *logical.LogicalJoin) *clusterPullUp {
	concat := t.ordinalLegType(tc, j)
	if concat == nil || len(concat.Fields) == 0 {
		return nil
	}
	pu := &clusterPullUp{concatType: concat, legByBinding: map[string]clusterLegSpan{}}
	offset := 0
	// A GATED box leg contributes its BURIED
	// legs' spans — the buried aliases are the real reference names (dotting
	// with the box alias would mis-name them; the former blanket join-leg
	// decline kept the whole class on the anchored fallback). Nested gated
	// boxes recurse; a null-supplying subtree's span types wrap nullable
	// (Java pullUpResultColumnsWithNullability(true) — the csq metadata
	// typing reads them).
	var addLegs func(legs []clusterLeg, nullSupplying bool) bool
	addLegs = func(legs []clusterLeg, nullSupplying bool) bool {
		for _, leg := range legs {
			if bj := gatedLegBox(leg.op); bj != nil {
				if !addLegs(t.legsOfGatedJoin(bj), nullSupplying || leg.nullSupplying) {
					return false
				}
				continue
			}
			if leg.alias == "" {
				return false
			}
			typ := t.ordinalLegType(tc, leg.op)
			if typ == nil || len(typ.Fields) == 0 {
				return false
			}
			if nullSupplying || leg.nullSupplying {
				// WithNullability (duplicate bare names survive
				// positionally — the same rule as the seed's nullable wrap).
				typ = values.WithNullability(typ, true).(*values.RecordType)
			}
			span := clusterLegSpan{binding: unicode15.ToUpperString(leg.binding), start: offset, typ: typ}
			if _, dup := pu.legByBinding[span.binding]; dup {
				// Two legs binding the SAME correlation are unclassifiable —
				// an unminted duplicate can only reach here through a path the
				// mint authority does not cover (the gate's pairwise check
				// direction). Distinct minted bindings pass.
				return false
			}
			pu.legs = append(pu.legs, span)
			pu.legByBinding[span.binding] = span
			offset += len(typ.Fields)
		}
		return true
	}
	if !addLegs(t.legsOfGatedJoin(j), false) {
		return nil
	}
	if offset != len(concat.Fields) {
		return nil // leg-span/concat drift — decline, never a mis-ordinal bake
	}
	pu.outerCorr = values.UniqueCorrelationIdentifier()
	return pu
}

// bake is the pull-up rewrite: a reference to a cluster leg —
// `FieldValue(QOV(leg), COL)` — becomes
// `ofOrdinal(QOV(outerCorr, concat), legStart+idx)`. References to anything
// else (the inner's own alias, enclosing scopes, already-baked nodes) pass
// through untouched. A leg reference whose column is absent from the leg's
// type flips missed (the caller declines).
//
// A reference is attributed to a leg by its CORRELATION, never by its name.
// The value's QuantifiedObjectValue child is the only thing that names a
// quantifier; a childless FieldValue carries a display string and nothing
// else, so it is not attributable and passes through. This used to slice a
// qualifier out of a dotted name and bake on the strength of it — which cannot
// tell `A.B` the qualified reference from `"A.B"` the quoted column name, and
// would re-bind a column the inner's own source declares onto leg A's row.
// The same rule already governed childless BARE names, which were never
// attributed either; the dotted arm was the inconsistency.
func (pu *clusterPullUp) bake(v values.Value) values.Value {
	fv, isFV := values.AsFieldValue(v)
	// A source-relative baked ref (resolver construction bind) still addresses
	// its leg's own row — re-bake it onto the concat like its lazy twin.
	// SourceRelativeBaked() requires len(Accessors) == 1, so a multi-accessor unpinned ref is SKIPPED rather than re-baked onto the concat; classification owed (TODO.md).
	if !isFV || fv.Path().IsFrontierPinned() {
		return v
	}
	qov, isQOV := values.AsQuantifiedObjectValue(fv.ChildValue())
	if !isQOV {
		return v
	}
	alias := unicode15.ToUpperString(qov.Correlation().Name())
	leg, isLeg := pu.legByBinding[alias]
	if !isLeg {
		return v
	}
	idx, suffix, found := legRefRootInWindow(fv, leg.typ)
	if !found {
		pu.missed = true
		return v
	}
	outerQOV, err := values.NewQuantifiedObjectValue(pu.outerCorr, pu.concatType)
	if err != nil {
		pu.missed = true
		return v
	}
	path := append([]int{leg.start + idx}, suffix...)
	baked, err := values.ResolveFieldOrdinals(outerQOV, path)
	if err != nil || baked.Type() == nil || !baked.Type().Equals(fv.ResultType()) {
		pu.missed = true
		return v
	}
	return baked
}

// innerBindingScope is a lexical frame, not a recursive union of every alias
// in the subtree. CTE definitions and Main can bind the same spelling separately.
type innerBindingScope struct {
	parent *innerBindingScope
	local  map[string]struct{}
}

func (s *innerBindingScope) contains(name string) bool {
	for cur := s; cur != nil; cur = cur.parent {
		if _, bound := cur.local[name]; bound {
			return true
		}
	}
	return false
}

func (s *innerBindingScope) withoutCurrent(names map[string]struct{}) *innerBindingScope {
	if s == nil {
		return nil
	}
	local := make(map[string]struct{}, len(s.local))
	for name := range s.local {
		if _, replaced := names[name]; !replaced {
			local[name] = struct{}{}
		}
	}
	return &innerBindingScope{parent: s.parent, local: local}
}

// innerLexicalBindings lists actual current-scope binding identities. Unlike the
// conservative alias census, a minted binding never also binds its display alias.
func innerLexicalBindings(op logical.LogicalOperator) map[string]struct{} {
	out := map[string]struct{}{}
	var walk func(logical.LogicalOperator)
	walk = func(op logical.LogicalOperator) {
		if op == nil {
			return
		}
		switch node := op.(type) {
		case *logical.LogicalCTE:
			if node.Binding == "" && node.PreserveMainSource {
				walk(node.Main)
			} else {
				out[unicode15.ToUpperString(sourceBinding(node))] = struct{}{}
			}
			return
		case *logical.LogicalScan, *logical.LogicalInlineValues, *logical.LogicalUnnest:
			out[unicode15.ToUpperString(sourceBinding(op))] = struct{}{}
			return
		}
		for _, child := range op.Children() {
			walk(child)
		}
	}
	walk(op)
	return out
}

// rebuildInnerWithValues rebuilds the csq's single-source inner chain with fn
// applied to every carried value — COPIES, never in-place mutation (the
// logical tree must survive a decline-and-fallback re-translation unpoisoned).
// The carrier enumeration is EXHAUSTIVE by construction: an inner chain with a
// node kind or subquery rider outside it returns ok=false, and the caller
// treats the chain as unanalyzable (ordinal path declines; the ref collector
// reports non-exhaustive). The white-box carrier pin enumerates these arms so
// a NEW logical node kind fails the pin instead of silently skipping values.
//
// Carriers: Filter.Predicate; Project.ProjectedValues; Aggregate
// .GroupKeyValues/.AggregateOperands/.HavingPredicate; Sort.Keys[].Value;
// Limit.LimitValue; Join.OnPredicate (both children recursed — shape 2
// admits JOIN-inners; a join with existential riders declines). Scan and
// Distinct carry no values.
func rebuildInnerWithValues(op logical.LogicalOperator, fn func(values.Value) values.Value) (logical.LogicalOperator, bool) {
	return rebuildInnerInScope(op, fn, nil)
}

func rebuildInnerInScope(op logical.LogicalOperator, rewrite func(values.Value) values.Value, scope *innerBindingScope, producerCopies ...map[*logical.CTEProducer]*logical.CTEProducer) (logical.LogicalOperator, bool) {
	copies := make(map[*logical.CTEProducer]*logical.CTEProducer)
	if len(producerCopies) > 0 {
		copies = producerCopies[0]
	}
	r := &innerRebuilder{rewrite: rewrite, scope: scope, copies: copies}
	r.fn = func(v values.Value) values.Value {
		for correlation := range values.GetCorrelatedToOfValue(v) {
			if scope.contains(unicode15.ToUpperString(correlation.Name())) {
				return v
			}
		}
		return rewrite(v)
	}
	switch o := op.(type) {
	case *logical.LogicalScan:
		return r.scan(o)
	case *logical.LogicalCTE:
		return r.cte(o)
	case *logical.LogicalJoin:
		return r.join(o)
	case *logical.LogicalFilter:
		return r.filter(o)
	case *logical.LogicalProject:
		return r.project(o)
	case *logical.LogicalAggregate:
		return r.aggregate(o)
	case *logical.LogicalSort:
		return r.sort(o)
	case *logical.LogicalLimit:
		return r.limit(o)
	case *logical.LogicalDistinct:
		return r.distinct(o)
	default:
		return nil, false
	}
}

// innerRebuilder carries the shared state of one rebuildInnerInScope level:
// rewrite is the caller's value rewrite, fn the scope-guarded form of it, and
// copies the CTE producer snapshots shared across the whole rebuild.
type innerRebuilder struct {
	rewrite func(values.Value) values.Value
	fn      func(values.Value) values.Value
	scope   *innerBindingScope
	copies  map[*logical.CTEProducer]*logical.CTEProducer
}

// rebuild recurses into a child at the same scope.
func (r *innerRebuilder) rebuild(op logical.LogicalOperator) (logical.LogicalOperator, bool) {
	return rebuildInnerInScope(op, r.rewrite, r.scope, r.copies)
}

// scan copies a CTE consumer scan onto its rebuilt producer body.
func (r *innerRebuilder) scan(o *logical.LogicalScan) (logical.LogicalOperator, bool) {
	producer := o.Source.Producer()
	if producer == nil {
		return o, true
	}
	if producer.Recursive() {
		return nil, false
	}
	copy, found := r.copies[producer]
	if !found {
		// The definition predates this entire consumer FROM frame, not
		// just the first scan's alias. Sibling consumers cannot mask its
		// free references before the shared snapshot is cached.
		var enclosing *innerBindingScope
		if r.scope != nil {
			enclosing = r.scope.parent
		}
		bodyScope := &innerBindingScope{parent: enclosing, local: innerLexicalBindings(producer.Body())}
		body, ok := rebuildInnerInScope(producer.Body(), r.rewrite, bodyScope, r.copies)
		if !ok {
			return nil, false
		}
		copy = producer.WithBody(body)
		r.copies[producer] = copy
	}
	cp := *o
	cp.Source = logical.CTEScanSource(copy)
	return &cp, true
}

// cte rebuilds a CTE definition and its main under their own binding scopes.
func (r *innerRebuilder) cte(o *logical.LogicalCTE) (logical.LogicalOperator, bool) {
	if o.Recursive() {
		return nil, false
	}
	mainBindings := innerLexicalBindings(o.Main)
	exported := o.Binding
	if exported == "" {
		exported = o.Name()
	}
	mainBindings[unicode15.ToUpperString(exported)] = struct{}{}
	// The definition cannot see its own newly exported binding or Main's
	// FROM locals. Other enclosing bindings remain visible, including an
	// older same-named export in an enclosing lexical frame.
	enclosing := r.scope.withoutCurrent(mainBindings)
	bodyScope := &innerBindingScope{parent: enclosing, local: innerLexicalBindings(o.Body())}
	body, ok := rebuildInnerInScope(o.Body(), r.rewrite, bodyScope, r.copies)
	if !ok {
		return nil, false
	}
	r.copies[o.CTEProducer] = o.CTEProducer.WithBody(body)
	mainScope := &innerBindingScope{parent: enclosing, local: mainBindings}
	main, ok := rebuildInnerInScope(o.Main, r.rewrite, mainScope, r.copies)
	if !ok {
		return nil, false
	}
	cp := *o
	cp.CTEProducer, cp.Main = r.copies[o.CTEProducer], main
	return &cp, true
}

// join rebuilds both children and the ON predicate.
func (r *innerRebuilder) join(o *logical.LogicalJoin) (logical.LogicalOperator, bool) {
	l, ok := r.rebuild(o.Left)
	if !ok {
		return nil, false
	}
	rt, ok := r.rebuild(o.Right)
	if !ok {
		return nil, false
	}
	cp := *o
	cp.Left, cp.Right = l, rt
	if qp, isQP := o.OnPredicate.(predicates.QueryPredicate); isQP && qp != nil {
		cp.OnPredicate = predicates.ReplaceValues(qp, r.fn)
	}
	return &cp, true
}

// filter rebuilds the input and the predicate.
func (r *innerRebuilder) filter(o *logical.LogicalFilter) (logical.LogicalOperator, bool) {
	if len(o.ExistsSubqueries) > 0 || len(o.ScalarSubqueries) > 0 ||
		len(o.CorrelatedScalarSubqueries) > 0 {
		return nil, false
	}
	in, ok := r.rebuild(o.Input)
	if !ok {
		return nil, false
	}
	cp := *o
	cp.Input = in
	if o.Predicate != nil {
		cp.Predicate = predicates.ReplaceValues(o.Predicate, r.fn)
	}
	return &cp, true
}

// project rebuilds the input and the projected values.
func (r *innerRebuilder) project(o *logical.LogicalProject) (logical.LogicalOperator, bool) {
	if len(o.ScalarSubqueries) > 0 || len(o.CorrelatedScalarSubqueries) > 0 {
		return nil, false
	}
	in, ok := r.rebuild(o.Input)
	if !ok {
		return nil, false
	}
	cp := *o
	cp.Input = in
	if len(o.ProjectedValues) > 0 {
		pv := make([]values.Value, len(o.ProjectedValues))
		for i, v := range o.ProjectedValues {
			if v != nil {
				pv[i] = values.Replace(v, r.fn)
			}
		}
		cp.ProjectedValues = pv
	}
	return &cp, true
}

// aggregate rebuilds the input; any rewrite of an aggregate-local carrier
// declines.
func (r *innerRebuilder) aggregate(o *logical.LogicalAggregate) (logical.LogicalOperator, bool) {
	if len(o.HavingExistsSubqueries) > 0 || len(o.HavingScalarSubqueries) > 0 {
		return nil, false
	}
	in, ok := r.rebuild(o.Input)
	if !ok {
		return nil, false
	}
	cp := *o
	cp.Input = in
	// Aggregate-LOCAL carriers (group keys, aggregate operands, HAVING)
	// evaluate against the aggregate's INNER INPUT row, which never carries
	// the level-2 outer binding — a baked outer ref here is unresolvable at
	// runtime (review finding: `SUM(o.amount + e.ref)` died with a loud
	// baked-ref-on-name-context error). The values are still WALKED so the
	// decline guard's collector sees outer refs, but any REWRITE marks the
	// chain un-rebuildable: the ordinal path declines and the shape keeps
	// its working name-model fallback (rightmost refs) or declines loud
	// (non-rightmost).
	changed := false
	guard := func(v values.Value) values.Value {
		out := r.fn(v)
		if out != v {
			changed = true
		}
		return out
	}
	if len(o.GroupKeys) > 0 {
		gk := make([]logical.GroupKey, len(o.GroupKeys))
		copy(gk, o.GroupKeys)
		for i := range gk {
			if gk[i].Value != nil {
				gk[i].Value = values.Replace(gk[i].Value, guard)
			}
		}
		cp.GroupKeys = gk
	}
	if len(o.AggregateOperands) > 0 {
		ao := make([]values.Value, len(o.AggregateOperands))
		for i, v := range o.AggregateOperands {
			if v != nil {
				ao[i] = values.Replace(v, guard)
			}
		}
		cp.AggregateOperands = ao
	}
	if o.HavingPredicate != nil {
		cp.HavingPredicate = predicates.ReplaceValues(o.HavingPredicate, guard)
	}
	if changed {
		return nil, false
	}
	return &cp, true
}

// sort rebuilds the input and the sort keys.
func (r *innerRebuilder) sort(o *logical.LogicalSort) (logical.LogicalOperator, bool) {
	in, ok := r.rebuild(o.Input)
	if !ok {
		return nil, false
	}
	cp := *o
	cp.Input = in
	keys := make([]logical.SortKey, len(o.Keys))
	copy(keys, o.Keys)
	for i := range keys {
		if keys[i].Value != nil {
			keys[i].Value = values.Replace(keys[i].Value, r.fn)
		}
	}
	cp.Keys = keys
	return &cp, true
}

// limit rebuilds the input and the limit value.
func (r *innerRebuilder) limit(o *logical.LogicalLimit) (logical.LogicalOperator, bool) {
	in, ok := r.rebuild(o.Input)
	if !ok {
		return nil, false
	}
	cp := *o
	cp.Input = in
	if o.LimitValue != nil {
		cp.LimitValue = values.Replace(o.LimitValue, r.fn)
	}
	return &cp, true
}

// distinct rebuilds the input.
func (r *innerRebuilder) distinct(o *logical.LogicalDistinct) (logical.LogicalOperator, bool) {
	in, ok := r.rebuild(o.Input)
	if !ok {
		return nil, false
	}
	cp := *o
	cp.Input = in
	return &cp, true
}
