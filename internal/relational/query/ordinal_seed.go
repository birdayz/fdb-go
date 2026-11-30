// Portions derived from FoundationDB Record Layer (FieldValue.java,
// QueryVisitor.java, SelectExpression.java, QuantifiedObjectValue.java),
// Copyright 2015-2020 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package query

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/unicode15"
)

// The ordinal join SEED. When the cluster-arity gate admits a join into the
// wedge (wedgeGateDecision.Gated), translateJoin builds its result value as
// the ORDINAL concatenation of the legs (Java's
// `FieldValue.ofOrdinalNumber(QOV(leg), i)` per column — eager baking)
// instead of the name-model anchored RC, and bakes the join predicates'
// direct leg references to (leg QOV, field ordinal). Every gated join plan
// carries baked values; the executor builds positional merged rows from
// them.

// ordinalLegType derives a GATED join leg's flowed RecordType: one field per
// leg output column, in output order, RAW construction (duplicate names
// survive — a gated OUTER-BOX leg's ordinal output is the bare concatenation
// of ITS legs, which may collide; positional access is by ordinal, so
// duplicates are unambiguous). Returns nil when the leg's columns are not
// derivable (the catalog-free nil-md path — same untranslatable rule as the
// anchored seed).
func (t *cascadesTranslator) ordinalLegType(tc translateCtx, op logical.LogicalOperator) *values.RecordType {
	if body := t.derivedGatedJoinBody(tc, op); body != nil {
		// A derived table whose body is a projection-less join (inner or
		// outer) flows that join's own row, its legs' columns under their own
		// names — what the physical leg emits. The name model's qualified keys (`W.ID`,
		// legColumns' join arm) are a row no plan produces, so a leg typed by
		// them reached the leg adapter's retired by-name gather instead of
		// passing through. The body's buried-leg table is NOT carried: the
		// derived table is ONE leg of the join above, named by its own alias,
		// and a buried table would re-window it by the body's leaves (the box
		// convention, a box named by its rightmost leaf), unbinding the alias.
		bodyType := t.ordinalLegType(tc, body)
		if bodyType == nil {
			return nil
		}
		flat := *bodyType
		flat.Legs = nil
		flat.RecordName = t.legScanTableName(op)
		return &flat
	}
	cols := t.ordinalLegColumns(tc, op)
	if cols == nil {
		return nil
	}
	fields := make([]values.Field, len(cols))
	for i, c := range cols {
		// Verbatim. This type is compared as an EXACT type against the row the
		// executor binds, which names its slots from the descriptor; a fold
		// here made the two disagree by case for any table whose columns are
		// not already upper, and the disagreement surfaces as a runtime
		// "quantified lookup: read as … declared …" rather than as a plan-time
		// decline.
		fields[i] = values.Field{Name: c.Name, FieldType: c.FieldType, Ordinal: i}
	}
	// RecordName = the underlying SCAN TABLE (when the leg is a table scan
	// through transparent wrappers): the ordinal counterpart of the name
	// model's qualifyTypeFallback namespace — a reference qualified by the
	// TABLE name while the leg is aliased differently ("PA.ID" over `FROM PA
	// AS s`) resolves through the span's type name exactly as it resolved
	// through the TYPE.COL Datum keys.
	rt := &values.RecordType{RecordName: t.legScanTableName(op), Fields: fields}
	// A CLUSTERED box leg's concat records its buried-leg boundaries so the
	// layout authority (OrdinalSeedLegWindows) can emit per-buried-leg
	// sub-windows — the serve-side twin of the predicate bake's buried
	// windows (see addBuriedBakeWindows below).
	if bj := gatedLegBox(op); bj != nil {
		rt.Legs = t.buriedLegBounds(tc, bj, 0)
	}
	return rt
}

// derivedGatedJoinBody returns the join a derived-table leg's body is — a
// non-recursive carrier with no column-alias list whose body, through
// filters, is a projection-less join the ordinal gate gates — or nil. Every
// join kind the gate admits qualifies: an INNER cluster, and a LEFT, RIGHT or
// FULL box, whose own row is its legs' columns under their own names in FROM
// order, the null-supplying side's nullable (ordinalLegColumns' join arm) —
// the row the dissolved box's FlatMap or the FULL box's join emits. Typed by
// the name model's qualified keys instead, half the measured reads of the leg
// failed at execution against that row (five of the ten arms of
// TestFDB_DerivedOuterJoinBesideAnotherSource at 00a3e35e0; the others were
// planned so that no reader bound the mis-typed row). A star-admitted unnest
// body is excluded: its normalization projects its boundary labels, which
// derivedBodyStarOrdinalLeg types.
func (t *cascadesTranslator) derivedGatedJoinBody(tc translateCtx, op logical.LogicalOperator) *logical.LogicalJoin {
	carrier, ok := op.(*logical.LogicalCTE)
	if !ok || carrier.Recursive() || len(carrier.ColumnAliases()) > 0 {
		return nil
	}
	if _, star := t.derivedBodyStarOrdinalLeg(tc, carrier.Body()); star {
		return nil
	}
	body := gatedLegBox(carrier.Body())
	if body == nil {
		return nil
	}
	d := t.ordinalWedgeGateDecide(tc.withInnerCluster(false), body)
	if !d.Gated {
		return nil
	}
	return body
}

// gatedLegBox is the join a gated leg IS, seen through the filters the
// builder places directly above an inner cluster (an ON-clause EXISTS folded
// in place under an OUTER join — embedded/on_exists_fold.go — is such a
// filter). A filter adds no column and no source: the leg's row is the
// cluster's concat and its buried legs are the cluster's, so every layout
// site — the buried-leg bounds, the box binding, the bake windows — must
// classify the leg by the join beneath, exactly as ordinalEligible already
// admits it through the filter. nil when the leg is not a box (a scan, a
// derived table, an unnest).
func gatedLegBox(op logical.LogicalOperator) *logical.LogicalJoin {
	for {
		switch o := op.(type) {
		case *logical.LogicalJoin:
			return o
		case *logical.LogicalFilter:
			op = o.Input
		default:
			return nil
		}
	}
}

// buriedLegBounds walks a gated box leg's subtree recording each buried
// LEAF's binding + starting slot within the flat concat (nested gated boxes
// recurse with the cumulative offset). nil on an underivable sub-leg — the
// caller's type stays boundary-free and buried reads keep their loud decline.
func (t *cascadesTranslator) buriedLegBounds(tc translateCtx, j *logical.LogicalJoin, base int) []values.RecordTypeLeg {
	var out []values.RecordTypeLeg
	off := base
	for _, sub := range t.legsOfGatedJoin(j) {
		subTyp := t.ordinalLegType(tc, sub.op)
		if subTyp == nil {
			return nil
		}
		if sj := gatedLegBox(sub.op); sj != nil {
			out = append(out, t.buriedLegBounds(tc, sj, off)...)
		} else if sub.binding != "" {
			// A TEXT-BOUNDARY mint. The logical operator records its source's
			// binding as a string and carries no quantifier, so there is no
			// identifier in scope to thread — the identity is manufactured here,
			// once, from the only spelling that exists. Name is that same string, so
			// the two channels cannot diverge at this producer. The seed rebake
			// (CQ-53) is what gives this layer a typed quantifier to carry instead.
			out = append(out, values.NewRecordTypeLeg(
				values.LegKindFlatRun,
				values.NamedCorrelationIdentifier(sub.binding),
				sub.binding, off, len(subTyp.Fields)))
		}
		off += len(subTyp.Fields)
	}
	return out
}

// legScanTableName walks transparent wrappers to the leg's BASE-TABLE scan
// and returns its UPPER table name; "" for non-scan legs and CTE/derived
// references (the name model's type fallback keys on the stored record's
// TYPE name, which only real tables have — a CTE-scoped scan's Datum rows
// carry no record, so the name model never wrote a fallback key for them).
func (t *cascadesTranslator) legScanTableName(op logical.LogicalOperator) string {
	for {
		switch o := op.(type) {
		case *logical.LogicalScan:
			key := logical.ResolveScan(o, t.cteScope)
			if _, ok := t.cteExprScope[key]; ok {
				return ""
			}
			if key != nil {
				return ""
			}
			return unicode15.ToUpperString(o.Table)
		case *logical.LogicalInlineValues:
			return ""
		case *logical.LogicalFilter:
			op = o.Input
		case *logical.LogicalLimit:
			op = o.Input
		// LogicalProject is DELIBERATELY not transparent here, unlike in
		// ordinalEligible/clusterArity (the asymmetry is intentional, not an
		// oversight, and is documented here rather than changed): a projected leg's columns are the
		// PROJECTION's outputs, and in the name model a projected row carries
		// no stored record — recordTypeName(qr) is empty, so
		// qualifyTypeFallback never wrote TYPE.COL keys for it. Adding the
		// base table's name would INVENT a namespace the name model never
		// had (a divergence), not restore one.
		default:
			return ""
		}
	}
}

// ordinalLegColumns is the ORDINAL-model counterpart of legColumns for a
// gated join's legs: scans/boxes resolve exactly as legColumns does, but a
// nested JOIN leg — necessarily a GATED box (an inner join as a leg would
// make the cluster ≥3-way and the gate would not have admitted the parent;
// outer boxes gate unconditionally) — contributes the BARE ordinal
// concatenation of its own legs (its ordinal output type), NOT the anchored
// bare+qualified key set the name model exposes. Duplicates survive. The
// name-model legColumns stays untouched: a name-model PARENT over a gated box
// still reads the box's row by its dotted keys — the same Datum also carries
// the positional fields this function derives.
func (t *cascadesTranslator) ordinalLegColumns(tc translateCtx, op logical.LogicalOperator) []values.Field {
	switch o := op.(type) {
	case *logical.LogicalJoin:
		if un, isUnnest := o.Right.(*logical.LogicalUnnest); isUnnest {
			// A lateral-unnest join consumed as an ORDINAL OUTER LEG — the
			// CHAINED unnest's FIRST link (`(t ⋈ t.arr AS x)` as the outer of
			// `x.sub AS y`). The gate (ordinalWedgeGateDecide) POISONS every
			// unnest-right join, so the
			// panic arm below would fire; but a chained first link that
			// ITSELF ordinalized (translateUnnestJoin's :1565 binary seed) flows
			// a genuine POSITIONAL row whose type is exactly the outer's ordinal
			// columns concatenated with the unnest's element/ordinal columns.
			// Mirror that layout: ordinalLegColumns(o.Left) ++ exactUnnestLegColumns.
			// — the SAME order unnestOrdinalSeed(o.Left) emits (outer run then
			// unnestSeedInnerFields), so the second link's ofOrdinal reads land on
			// the slots the first link builds. The AS element type is recovered from
			// the same array authority used by translation; an Unknown placeholder is
			// not an executable row layout and cannot be admitted into the exact QOV
			// that the next chained link uses.
			//
			// Reachable ONLY through the chained ordinal seed: ordinalEligible and
			// clusterArity both poison an unnest-right join, so no gated CLUSTER
			// admits one as a leg — the panic tripwire for a genuine NAME-MODEL
			// (non-unnest) join leg below is fully preserved. A nil from the outer
			// (underivable) declines cleanly (the caller fails open to name-model).
			//
			// ARBITRARY DEPTH AND TOPOLOGY: the chained ordinal seed gate
			// (translateChainedUnnestOrdinal → chainedSpineWalk) admits any
			// unnest-right spine whose BOTTOM composes an ordinal row (the
			// admission laws at chainedSpineWalk: a single source, a bound
			// standalone unnest, a gated INNER box, a gated LEFT/RIGHT box)
			// and whose links each have exactly one owner — a deeper element,
			// a bottom source (a sibling), or an enclosing row. This arm's
			// recursion on o.Left therefore descends one level per admitted
			// link until it reaches the bottom, which the arms above type (the
			// join arm composes a box's per-leg windows); the merged type it
			// accumulates is the same for a fork or a sibling as for a linear
			// chain (columns append in spine order — ownership only changes
			// WHERE the collection roots, via chainedOwnerElementSlot and
			// chainedBottomSourceCollection, never the row layout).
			//
			// LOAD-BEARING INVARIANT: exactUnnestLegColumns here must stay
			// layout-identical
			// (count / order / names) to unnestSeedInnerFields(un) — the actual inner
			// fields unnestOrdinalSeed(o.Left) builds — because the second link's
			// ofOrdinal reads index into THIS leg type. If either drifts (a refactor of
			// legColumns or unnestSeedInnerFields), the reads silently land on the wrong
			// slot. Pinned by the chained-unnest ordinal FDB test's actual-value +
			// AT-both-links assertions.
			outerCols := t.ordinalLegColumns(tc, o.Left)
			if bottom := standaloneUnnestLeg(o.Left); bottom != nil {
				// A first FROM item's standalone unnest under the link leads
				// the merged row with its own element (and ordinal), exactly
				// typed — the run unnestOrdinalSeed's standalone arm builds.
				// Only here: as a leg anywhere else its Explode flows the bare
				// element, which no positional row describes, so
				// ordinalLegColumns of the unnest itself keeps declining.
				outerCols = boundUnnestLegColumns(bottom)
			}
			if outerCols == nil {
				return nil
			}
			innerCols := boundUnnestLegColumns(un)
			if innerCols == nil {
				return nil
			}
			merged := make([]values.Field, 0, len(outerCols)+2)
			merged = append(merged, outerCols...)
			merged = append(merged, innerCols...)
			return merged
		}
		// A GATED join leg (a FULL box's gated inner cluster, or a gated box
		// under a FULL boundary) contributes the flat ordinal concatenation
		// of ITS legs, in rv (FROM) order — the box's own output type;
		// duplicates survive (positional access). A NAME-MODEL join leg
		// reaching here is still a gate mis-scope: loud, never a silently
		// mis-typed leg.
		d := t.ordinalWedgeGateDecide(tc.withInnerCluster(false), o)
		if !d.Gated {
			panic("ordinal seed: a NAME-MODEL join leg reached the ordinal seed (cluster-arity gate mis-scope, planner bug)")
		}
		var fields []values.Field
		for _, leg := range t.legsOfGatedJoin(o) {
			cols := t.ordinalLegColumns(tc, leg.op)
			if cols == nil {
				return nil
			}
			if leg.nullSupplying {
				// Amendment B (ruling I3's second half): the NULL-SUPPLYING
				// window's COLUMN types go nullable through the box's own
				// output type — Java's pullUpResultColumnsWithNullability
				// (true). The padded rows serve NULL in these slots, so the
				// flowed metadata (driver column nullability) must say so.
				// Copy-on-wrap: legColumns may hand back shared slices.
				wrapped := make([]values.Field, len(cols))
				for i, c := range cols {
					c.FieldType = values.WithNullability(c.FieldType, true)
					wrapped[i] = c
				}
				cols = wrapped
			}
			fields = append(fields, cols...)
		}
		return fields
	case *logical.LogicalFilter:
		// A filter directly above a gated box (gatedLegBox) adds no column:
		// the leg's row is the box's concat, typed by the join arm above.
		if box := gatedLegBox(o); box != nil {
			return t.ordinalLegColumns(tc, box)
		}
		return t.legColumns(tc, op)
	default:
		return t.legColumns(tc, op)
	}
}

// clusterLeg is one leg of a gathered inner-join cluster: the leg operator
// and its FROM-order alias. nullSupplying marks a LEFT-outer box's null side:
// the seed types that leg's QOV RECORD-LEVEL nullable — Java's
// `pullUpResultColumnsWithNullability(true)` re-pulls through
// `QOV(alias, type.withNullability(true))`, and OuterJoinExpression VERIFIES
// nullability on the QOV's result type, never per column.
type clusterLeg struct {
	op    logical.LogicalOperator
	alias string
	// binding is the leg's BINDING correlation name (sourceBinding): equal
	// to alias for every non-duplicate leg; the parser-minted `Q$DUPN` for a
	// later duplicate-alias leg. Seed quantifiers, bake maps and windows key
	// on THIS; alias stays display. While the gate's dup-poison arm stands,
	// binding == alias on every leg that reaches a seed.
	binding       string
	nullSupplying bool
}

// clusterLegOf is the ONLY way to build a clusterLeg from a leg operator: it
// fills alias AND binding together so no construction site can forget the
// binding (an alias-only leg nils the seed via the binding=="" decline — the
// exact re-derivation hazard a carried-not-rederived field is meant to avoid).
func clusterLegOf(op logical.LogicalOperator, nullSupplying bool) clusterLeg {
	return clusterLeg{op: op, alias: sourceAlias(op), binding: legBinding(op), nullSupplying: nullSupplying}
}

// legBinding is clusterLegOf's binding derivation: sourceBinding, except a
// JOIN consumed AS A LEG (a clustered box) gets a DETERMINISTIC minted
// binding — its rightmost leaf's binding + "$BOX". The bare leaf name cannot
// serve both levels: at the box's OWN select it names the leaf quantifier
// (typed by the leaf), while at the parent it would name the box (typed by
// the whole concat), and one plan carries both — the widen invariant's
// divergent-baked-types panic (aggregates over the mixed class). Fold-stable
// and unique (leaf bindings are dup-minted unique) — the Q$DUP discipline:
// internal plumbing users can never reference; display surfaces keep
// sourceAlias. Applied ONLY in leg contexts (here and the gated quantifier
// naming) — sourceBinding's non-leg consumers keep the leaf name.
func legBinding(op logical.LogicalOperator) string {
	if gatedLegBox(op) != nil {
		return sourceBinding(op) + "$BOX"
	}
	return sourceBinding(op)
}

// unnestOuterCorrelation is the ONLY way to mint the correlation of an unnest
// seed's OUTER leg — the identifier the mixed/chained seed's outer QOV carries,
// and the identifier the seed-window builder compares a buried leaf's identity
// against. Same discipline as clusterLegOf: one derivation, so no site can
// re-derive it differently and no fixture can hand-spell it.
//
// It is DELIBERATELY not legBinding. The two mints are the two producers of a box
// leg's correlation and they disagree on purpose:
//
//   - HERE (the unnest/mixed and chained seeds): sourceAlias, which recurses to a
//     join's RIGHT operand and upper-folds at every arm. A box's correlation is
//     therefore its RIGHTMOST LEAF's alias, and values.finalizeSeedWindows'
//     rightmost-leaf comparison MATCHES for that leaf.
//   - legBinding (the pristine gated-join seed): sourceBinding + "$BOX" for a
//     join leg, whose whole purpose is that the box level and the leaf level be
//     DIFFERENT identifiers. There the same comparison DECLINES for every buried
//     leaf, including the rightmost.
//
// Both dispositions are correct and both are load-bearing; see the predicate's own
// comment in values.finalizeSeedWindows for what each one makes it do. A future
// mint that folds the two together must reconcile that predicate first.
func unnestOuterCorrelation(outer logical.LogicalOperator) values.CorrelationIdentifier {
	return values.NamedCorrelationIdentifier(sourceBinding(outer))
}

// gatherInnerClusterLegs flattens DIRECT inner-join nesting into FROM-order
// legs — Java flattens inner joins at translation (QueryVisitor.java:429-434
// accumulates into a single flat SelectExpression); nested binaries are never
// seeded on their own. Derived-table/filter boundaries stay LEGS and
// compose later via SelectMergeRule. Nested non-inner joins are unreachable
// under a gated root (clusterArity poisons LEFT; FULL contributes as an
// opaque leg) — treated defensively as legs. Uses the ORIGINAL operand order
// (j.Left, j.Right): the RIGHT-join execution swap never fires for inner
// kinds, so tree order IS FROM order.
func (t *cascadesTranslator) gatherInnerClusterLegs(j *logical.LogicalJoin) []clusterLeg {
	var legs []clusterLeg
	var walk func(op logical.LogicalOperator)
	walk = func(op logical.LogicalOperator) {
		if nj, isJoin := op.(*logical.LogicalJoin); isJoin && nj.Kind == logical.JoinInner {
			if _, isUnnest := nj.Right.(*logical.LogicalUnnest); !isUnnest {
				walk(nj.Left)
				walk(nj.Right)
				return
			}
		}
		legs = append(legs, clusterLegOf(op, false))
	}
	walk(j.Left)
	walk(j.Right)
	return legs
}

// gatherInnerClusterOnPredicates collects the ON predicates of every inner node
// in the direct-nesting cluster gatherInnerClusterLegs flattens (RFC-190 190.1).
func (t *cascadesTranslator) gatherInnerClusterOnPredicates(j *logical.LogicalJoin) []predicates.QueryPredicate {
	var preds []predicates.QueryPredicate
	var walk func(op logical.LogicalOperator)
	walk = func(op logical.LogicalOperator) {
		nj, isJoin := op.(*logical.LogicalJoin)
		if !isJoin || nj.Kind != logical.JoinInner {
			return
		}
		if _, isUnnest := nj.Right.(*logical.LogicalUnnest); isUnnest {
			return
		}
		if nj.OnPredicate != nil {
			if qp, ok := nj.OnPredicate.(predicates.QueryPredicate); ok {
				preds = append(preds, qp)
			}
		}
		walk(nj.Left)
		walk(nj.Right)
	}
	walk(j)
	return preds
}

// legsOfGatedJoin is the kind-aware leg list of a GATED join: an INNER root
// gathers its whole direct-nesting cluster (flat N-way); an outer box keeps
// its two box legs verbatim (each leg may itself be a gated inner cluster —
// ONE leg, not gathered through), in DECLARATION order with only the
// null-supplying ROLE keyed by kind (Java assembles the RV in source order
// regardless of join type; a RIGHT join's null side is its LEFT operand).
// LEFT/RIGHT mark exactly one null-supplying leg; FULL marks BOTH. The exact
// seed QOV and the physical OrdinalLayout must agree on this fact: a window
// declared NullSupplying over a non-nullable source is rejected rather than
// laundering a statically impossible NULL through the binder.
func (t *cascadesTranslator) legsOfGatedJoin(j *logical.LogicalJoin) []clusterLeg {
	if j.Kind == logical.JoinInner {
		return t.gatherInnerClusterLegs(j)
	}
	return []clusterLeg{
		clusterLegOf(j.Left, j.Kind == logical.JoinRight || j.Kind == logical.JoinFull),
		clusterLegOf(j.Right, j.Kind == logical.JoinLeft || j.Kind == logical.JoinFull),
	}
}
