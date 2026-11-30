package plans

import (
	"math"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// --- joins and IN operators -------------------------------------------------

// HintCost: a correlated dependent join re-runs the inner once per outer row.
func (p *RecordQueryFlatMapPlan) HintCost(child []properties.Cost, _ properties.StatisticsProvider) properties.Cost {
	if len(child) < 2 {
		return properties.Cost{}
	}
	return properties.FlatMapCost(child[0], child[1])
}

// HintCost: a MATERIALIZED nested-loop join — the inner is executed once.
// When p's own join predicates PROVABLY bind the inner leg's full UNIQUE key
// via equality (nestedLoopJoinUniqueKeyConjuncts), NestedLoopJoinCost applies
// the derived 1/innerCard selectivity for those conjuncts instead of the
// flat FilterSelectivity guess — see that function's and
// NestedLoopJoinCost's doc comments for why the flat guess is wrong there
// (a ~500x overestimate for a 1000-row inner) and disagrees with the SAME
// logical join's FlatMap-shape cost, which the total-preorder join-ordering
// comparison (RFC-192) requires to agree.
func (p *RecordQueryNestedLoopJoinPlan) HintCost(child []properties.Cost, _ properties.StatisticsProvider) properties.Cost {
	if len(child) < 2 {
		return properties.Cost{}
	}
	uniqueKeyConjuncts, _ := NestedLoopJoinUniqueKeyConjuncts(p)
	return properties.NestedLoopJoinCost(
		child[0], child[1], predicates.CountConjuncts(p.GetPredicates()), uniqueKeyConjuncts,
		p.GetJoinType() == JoinLeftOuter,
	)
}

// --- unique-key equality-join detection for the materialized NLJ -----------

// NestedLoopJoinUniqueKeyConjuncts reports how many of p's own join-predicate
// conjuncts are consumed by a full equality bind on the inner leg's own
// UNIQUE key — the primary key of a bare scan, or the key columns of a
// declared-UNIQUE index scan. Exported so cascades/planning_cost_model.go's
// combineConcreteCost can reuse the identical detection for its own
// RecordQueryNestedLoopJoinPlan arm (both call sites must feed
// properties.NestedLoopJoinCost the SAME proof, or the concrete
// join-ordering comparison and the memo's HintCost would rank the identical
// plan two different ways).
//
// This is the join-predicate analogue of isProvablePointProbe, applied
// exactly where isProvablePointProbe itself cannot fire: a materialized
// RecordQueryNestedLoopJoinPlan's inner leg is executed RAW and
// un-parameterized (NestedLoopJoinCost's own doc comment — the inner's own
// ScanComparisons carry no trace of the join predicate at all), so the
// equality only becomes visible in p's OWN predicate list, evaluated
// pairwise by the join itself. A FlatMap's correlated inner instead pushes
// the SAME equality down as a bound scan comparison, which is exactly what
// isProvablePointProbe already recognizes — this function recognizes the
// materialized join's OWN residual-predicate form of the identical shape.
//
// Fails closed (0, false) on anything not specifically recognized — a
// non-unique index, a composite/nested (non-flat) PK component, a conjunct
// under OR/NOT, or a predicate binding only SOME of the key's columns.
// Under-detecting only forgoes the correction (today's flat
// FilterSelectivity fallback remains exactly as before); over-detecting
// would let a non-selective join masquerade as a point probe.
//
// Also fails closed on JoinFullOuter: uniqueness caps only the MATCHED
// (outer, inner) pairs at one row each — it says nothing about the inner rows
// FULL OUTER additionally preserves when they matched no outer row at all, so
// a 10-row outer against a 1000-row inner cannot be capped to 10 the way an
// INNER join's equivalent bind can. JoinInner and JoinLeftOuter both still
// take the correction: LEFT OUTER already preserves every outer row exactly
// once (matched-or-NULL-padded) when the inner key is unique — 0 or 1 inner
// matches per outer row — so its true cardinality is already outerCard, same
// as INNER. JoinCross carries no join-predicate conjuncts to bind a key with
// in the first place, so it is excluded by omission rather than needing its
// own reasoning. Go has no separate JoinRightOuter: RIGHT JOIN is normalized
// to LEFT OUTER with outer/inner swapped at plan-construction time
// (cascades_translator.go), so that LEFT OUTER reasoning already covers it.
func NestedLoopJoinUniqueKeyConjuncts(p *RecordQueryNestedLoopJoinPlan) (int, bool) {
	if p == nil {
		return 0, false
	}
	switch p.GetJoinType() {
	case JoinInner, JoinLeftOuter:
	default:
		return 0, false
	}
	// The FRONTIER is the inner leg's OWN output layout: every conjunct
	// operand this proof accepts is a bare `QOV(innerAlias).<col>` read of
	// exactly that row, so it is the one layout whose ordinals are comparable
	// here. Stating it as a parameter turns the per-site proof into a
	// predicate values.OrdinalIn checks rather than a comment (RFC-197 step 0).
	inner := p.GetInner()
	frontier := values.OrdinalDomainOfType(innerLegLayout(inner))
	keyCols, ok := innerLeafUniqueKeyOrdinals(inner, innerLegLayout(inner))
	if !ok || len(keyCols) == 0 {
		return 0, false
	}
	// The plan carries the inner leg's identifier TYPED, so this reads it rather
	// than re-minting one from text. A re-mint here decided the spelling itself,
	// which is how an exact comparison downstream can still match the wrong leg.
	innerAlias := p.GetInnerAlias()

	// The key columns are the INNER LEG's, so their identity is read off the
	// inner quantifier — the correlation element the metadata resolution has
	// no way to supply on its own. Stamping it here is what makes `want` a
	// full identity: ordinal 0 of the inner and ordinal 0 of the outer are
	// different columns, and that is exactly the element the old
	// `(string, CorrelationIdentifier)` return had split apart.
	want := make(map[values.ColumnIdentity]values.Type, len(keyCols))
	for key, physicalType := range keyCols {
		want[key.WithCorrelation(innerAlias)] = physicalType
	}

	bound := make(map[values.ColumnIdentity]bool, len(want))
	consumed := 0
	for _, pred := range p.GetPredicates() {
		for _, conjunct := range flattenAndConjuncts(pred) {
			key, matched := matchedInnerKeyEquality(conjunct, innerAlias, frontier, want, bound)
			if !matched {
				continue
			}
			bound[key] = true
			consumed++
		}
	}
	if len(bound) != len(want) {
		return 0, false
	}
	return consumed, true
}

// flattenAndConjuncts recursively flattens AndPredicate nodes into their leaf
// conjuncts — the same recursion predicates.CountConjuncts's own
// countConjunctsOne applies (predicates.go), duplicated locally because that
// helper only returns a COUNT, not the conjuncts themselves, and this
// function needs to inspect each one individually.
func flattenAndConjuncts(p predicates.QueryPredicate) []predicates.QueryPredicate {
	and, ok := p.(*predicates.AndPredicate)
	if !ok {
		return []predicates.QueryPredicate{p}
	}
	var out []predicates.QueryPredicate
	for _, child := range and.SubPredicates {
		out = append(out, flattenAndConjuncts(child)...)
	}
	return out
}

// matchedInnerKeyEquality reports whether conjunct is an equality binding one
// of want's inner-key columns via innerAlias — checked on EITHER side of the
// comparison, since the join predicate's inner reference can equally appear
// as the LHS operand or the RHS comparand. Declines an already-bound column:
// a redundant repeat conjunct (`inner.pk = outer.a AND inner.pk = outer.a`)
// is not a second consumed conjunct.
//
// Also requires the OPPOSITE operand to carry NO correlation to innerAlias
// (valueCorrelatedTo — the same "is this value a function of alias X"
// membership idiom rule_implement_nested_loop_join.go's
// referenceIsCorrelatedTo and physical_wrapper.go already use elsewhere in
// this planner): `i.id = i.other` and `i.id = i.id` both read the inner's OWN
// key column on one side, but the OTHER side is ALSO a function of the same
// inner row, so the predicate is an intra-inner comparison the join
// re-evaluates for every (outer, inner) pair — it does not pin the inner to
// at most one row per outer row the way a real outer-parameterized bind does.
//
// want and bound are keyed by column IDENTITY (correlation, domain, ordinal),
// never by the display name: `i.address.id` and the inner's real top-level
// `ID` share a leaf name and would key the same slot, so a nested reference
// could satisfy a top-level key column's bind and manufacture an at-most-one
// proof the join does not have.
func matchedInnerKeyEquality(
	conjunct predicates.QueryPredicate,
	innerAlias values.CorrelationIdentifier,
	frontier values.OrdinalDomain,
	want map[values.ColumnIdentity]values.Type,
	bound map[values.ColumnIdentity]bool,
) (values.ColumnIdentity, bool) {
	cmp, ok := conjunct.(*predicates.ComparisonPredicate)
	if !ok || cmp.Comparison.Type != predicates.ComparisonEquals {
		return values.ColumnIdentity{}, false
	}
	lhs, rhs := cmp.Operand, cmp.Comparison.Operand
	if key, ok := correlatedInnerFieldKey(lhs, innerAlias, frontier); ok && !bound[key] &&
		!valueCorrelatedTo(rhs, innerAlias) {
		if physicalType, wanted := want[key]; wanted &&
			logicalEqualityAtMostOnePhysicalKey(cmp.Comparison, physicalType) {
			return key, true
		}
	}
	if rhs != nil {
		if key, ok := correlatedInnerFieldKey(rhs, innerAlias, frontier); ok && !bound[key] &&
			!valueCorrelatedTo(lhs, innerAlias) {
			if physicalType, wanted := want[key]; wanted &&
				logicalEqualityAtMostOnePhysicalKey(predicates.Comparison{
					Type: cmp.Comparison.Type, Operand: lhs,
				}, physicalType) {
				return key, true
			}
		}
	}
	return values.ColumnIdentity{}, false
}

func logicalEqualityAtMostOnePhysicalKey(
	comparison predicates.Comparison,
	physicalType values.Type,
) bool {
	merged := predicates.EmptyComparisonRange().Merge(&comparison)
	return merged.Complete() && properties.LogicalEqualityAtMostOnePhysicalKey(
		merged.Range, physicalType,
	)
}

// valueCorrelatedTo reports whether v's correlation set includes alias.
func valueCorrelatedTo(v values.Value, alias values.CorrelationIdentifier) bool {
	if v == nil {
		return false
	}
	_, ok := values.GetCorrelatedToOfValue(v)[alias]
	return ok
}

// correlatedInnerFieldKey returns the IDENTITY of the column a comparand
// reads, when the comparand is a BARE column reference off innerAlias's
// quantifier, stated in the caller's frontier layout.
//
// This is RFC-197 item 2's replacement for `correlatedInnerField`, which
// returned `(string, CorrelationIdentifier)` — the identity triple wrong by one
// element: the display name escaped as a bare string and the caller keyed its want/bound sets by it, at
// which point no type was left to consult. The key it returns now cannot carry
// a name (values.ColumnIdentity has no string field, pinned by reflection).
//
// The same bare-column allowlist as before, now enforced by construction rather
// than by hand: a chained accessor (FieldValue{ID, Child: FieldValue{ADDRESS,
// Child: QOV}}) and a fused baked multi-accessor path (Child=QOV directly,
// Resolved=[ADDRESS,ID], Field="ID") both put a DIFFERENT column's leaf name
// where a real top-level "ID" reference would be, and both are declined —
// the first because its child is not the quantifier, the second because
// OrdinalIn refuses a multi-accessor path whose root ordinal addresses the
// OUTER step. Where the old code had a Resolved.Single() guard and then trusted
// the name, this consults the ordinal and never sees the name at all.
//
// Everything values.OrdinalIn declines declines here: a lazy value (no ordinal
// exists), a `-1` name-only accessor (ordinal-equal to every other one), an
// unknown domain on either side, and an ordinal that indexes some OTHER layout.
// A declined proof costs the flat-FilterSelectivity estimate this correction
// improves on; a wrong one manufactures an at-most-one claim the join does not
// have.
//
// The CORRELATION is compared here and CANONICALIZED into the returned key.
// Comparing here is what rejects a SELF-JOIN's other leg: with outer and inner
// sharing one layout, `o.ID` and `i.ID` agree on domain and ordinal, and only
// the leg says one of them reads a different row.
//
// Canonicalizing makes this the ONLY place the leg is judged. values.SameLeg
// is exact, so the caller's map lookup would today reach the same verdict on
// its own — the canonicalization is therefore defensive, not load-bearing by
// itself. What it buys is that the leg decision cannot be re-litigated by a
// downstream comparison that disagrees with this one, and that removing the
// check above is a visible behaviour change rather than a silent no-op: the
// key handed back states the leg this function ACCEPTED, so a missing check
// hands the caller a forced match instead of a mismatch it would catch.
func correlatedInnerFieldKey(
	v values.Value,
	innerAlias values.CorrelationIdentifier,
	frontier values.OrdinalDomain,
) (values.ColumnIdentity, bool) {
	key, ok := values.CorrelatedFieldIdentityIn(v, frontier)
	if !ok || !values.SameLeg(key.Correlation, innerAlias) {
		return values.ColumnIdentity{}, false
	}
	return key.WithCorrelation(innerAlias), true
}

// innerLegLayout is the inner leg's own output row layout — the frontier
// innerLeafUniqueKeyOrdinals resolves the key columns against.
//
// The arms are exactly the plan shapes innerLeafUniqueKeyOrdinals recognizes,
// each guarded against a TYPED nil: a degenerate leg (a nil interface, or a nil
// plan pointer inside a non-nil interface) has no layout, and calling
// GetResultType on it panics rather than declining. Anything unrecognized
// returns nil, which fails the proof closed one step later — the same answer
// the walk itself would give.
func innerLegLayout(plan RecordQueryPlan) values.Type {
	switch p := plan.(type) {
	case *RecordQueryScanPlan:
		if p == nil {
			return nil
		}
	case *RecordQueryIndexPlan:
		if p == nil {
			return nil
		}
	case *RecordQueryCoveringIndexPlan:
		// Recognized for the same reason the bare index scan is, and it must
		// stay in step with innerLeafUniqueKeyOrdinals below (the doc comment
		// above states the two arm sets are the same set). GetResultType
		// delegates to the wrapped scan.
		if p == nil {
			return nil
		}
	case *RecordQueryFetchFromPartialRecordPlan:
		if p == nil {
			return nil
		}
	case *RecordQueryTypeFilterPlan:
		if p == nil {
			return nil
		}
	case *RecordQueryPredicatesFilterPlan:
		if p == nil {
			return nil
		}
	case *RecordQueryFilterPlan:
		if p == nil {
			return nil
		}
	default:
		return nil
	}
	return plan.GetResultType()
}

// innerLeafUniqueKeyOrdinals resolves plan down through the same
// identity-preserving wrappers isProvablePointProbe/the fk-chain pkThread
// already see through (a Fetch/TypeFilter/PredicatesFilter/Filter changes
// neither a record's primary key nor a named index's own key columns) and
// returns the bottommost scan/index leaf's own UNIQUE key columns as
// domain-checked ORDINALS in the stated layout: the full primary key for a bare
// table scan, or the index's own key columns when the index is declared UNIQUE.
//
// layout is the INNER LEG's own output row — the layout the join predicate's
// `QOV(innerAlias).<col>` operands read. It is passed down unchanged through
// the wrappers rather than re-derived at the leaf, because a Fetch's child (a
// covering index scan) flows a PARTIAL record whose column order is not the
// row the operands address; resolving there would key the want set in a layout
// nothing else speaks.
//
// The key columns arrive as METADATA names — a primary-key column list, an
// index definition's own column list. That is the one place RFC-197 permits a
// name, and it dies here: resolved ONCE against the stated layout, into
// ordinals nothing downstream can compare by spelling. A name the layout does
// not declare fails the whole proof closed rather than being dropped, since a
// key column that cannot be located is a key column that cannot be shown bound.
//
// ok=false for anything else (a non-unique index, an unrecognized wrapper, a
// nil leaf, a composite/nested PK component that is not a flat field reference,
// or a layout with no declared column order) — fails closed.
func innerLeafUniqueKeyOrdinals(plan RecordQueryPlan, layout values.Type) (map[values.ColumnIdentity]values.Type, bool) {
	switch p := plan.(type) {
	case *RecordQueryScanPlan:
		return scanUniqueKeyOrdinals(p, layout)
	case *RecordQueryIndexPlan:
		return indexUniqueKeyOrdinals(p, layout)
	case *RecordQueryCoveringIndexPlan:
		// Identity-preserving over the scan it holds, exactly like the wrappers
		// below — and unlike them it holds that scan as a FIELD, so it needs an
		// explicit arm. The `layout` is threaded down UNCHANGED, per this
		// function's own contract: it is the inner LEG's output row, not the
		// partial record the covering scan reconstructs.
		//
		// The Fetch arm below peels directly onto this wrapper for every
		// index-backed access since RFC-220, so without this arm no unique
		// secondary index would ever supply a want set.
		inner, ok := IndexPlanOf(p)
		if !ok {
			return nil, false
		}
		return innerLeafUniqueKeyOrdinals(inner, layout)
	case *RecordQueryFetchFromPartialRecordPlan:
		if p == nil {
			return nil, false
		}
		return innerLeafUniqueKeyOrdinals(p.GetInner(), layout)
	case *RecordQueryTypeFilterPlan:
		if p == nil {
			return nil, false
		}
		return innerLeafUniqueKeyOrdinals(p.GetInner(), layout)
	case *RecordQueryPredicatesFilterPlan:
		if p == nil {
			return nil, false
		}
		return innerLeafUniqueKeyOrdinals(p.GetInner(), layout)
	case *RecordQueryFilterPlan:
		if p == nil {
			return nil, false
		}
		return innerLeafUniqueKeyOrdinals(p.GetInner(), layout)
	default:
		return nil, false
	}
}

// scanUniqueKeyOrdinals is the bare-scan arm of innerLeafUniqueKeyOrdinals: the
// full primary key as ordinals in layout.
func scanUniqueKeyOrdinals(p *RecordQueryScanPlan, layout values.Type) (map[values.ColumnIdentity]values.Type, bool) {
	if p == nil {
		return nil, false
	}
	pkValues := p.GetPrimaryKeyValues()
	want := make(map[values.ColumnIdentity]values.Type, len(pkValues))
	physicalTypes := p.GetKeyComponentTypes()
	variableCount := 0
	hasRecordTypeCoordinate := false
	for _, v := range pkValues {
		if _, isRecordType := v.(*values.RecordTypeValue); isRecordType {
			hasRecordTypeCoordinate = true
		} else {
			variableCount++
		}
	}
	// RecordTypeValue is constant only for a scan restricted to one record
	// type. On a multi-type scan the physical key is (recordType, pk...):
	// binding only pk can match the same value once per type.
	if hasRecordTypeCoordinate && len(p.GetRecordTypes()) != 1 {
		return nil, false
	}
	fullCoordinateTypes := len(physicalTypes) == len(pkValues)
	visibleCoordinateTypes := len(physicalTypes) == variableCount
	if !fullCoordinateTypes && !visibleCoordinateTypes {
		return nil, false
	}
	visiblePosition := 0
	for i, v := range pkValues {
		if _, isRecordType := v.(*values.RecordTypeValue); isRecordType {
			// A per-thread CONSTANT (the RecordTypeKey-prefixed
			// composite PK every table in a non-intermingled multi-type
			// schema has) — never a discriminating column, so it needs
			// no corresponding equality conjunct. Same reasoning as
			// fk_chain_cardinality.go's innerFullyBindsThread doc
			// comment.
			continue
		}
		key, ok := values.CorrelatedFieldIdentityIn(
			v, values.OrdinalDomainOfType(layout))
		if !ok {
			return nil, false // composite/nested or foreign-layout component — fail closed
		}
		if _, duplicate := want[key]; duplicate {
			return nil, false
		}
		physicalPosition := visiblePosition
		if fullCoordinateTypes {
			physicalPosition = i
		}
		want[key] = physicalKeyTypeAt(physicalTypes, physicalPosition)
		visiblePosition++
	}
	if len(want) == 0 {
		return nil, false
	}
	return want, true
}

// indexUniqueKeyOrdinals is the index arm of innerLeafUniqueKeyOrdinals: a
// UNIQUE index's own key columns as ordinals in layout.
func indexUniqueKeyOrdinals(p *RecordQueryIndexPlan, layout values.Type) (map[values.ColumnIdentity]values.Type, bool) {
	if p == nil || !p.IsUnique() {
		return nil, false
	}
	// GetColumnNames() retains display/leaf names even for a function or
	// nested-key index whose names WithOrderingKeyNamesUnavailable has
	// marked unsafe for name-based matching (e.g. a unique
	// CARDINALITY(TAGS) or a nested ADDR.CITY key) — the same marker
	// HintOrdering (ordering.go) already gates on before trusting these
	// names for a different purpose. Consult it here too: a plain leaf
	// name off such an index is not proof of a bind on a flat top-level
	// key column.
	// A fan-out key's element columns are not top-level columns either.
	if !p.orderingKeyNamesKnown || !p.orderingKeyNamesSafe || p.HasNestedKeyColumn() ||
		(p.distinctRecordsKnown && p.createsDuplicates) {
		return nil, false
	}
	cols := p.GetColumnNames()
	if len(cols) == 0 {
		return nil, false
	}
	want := make(map[values.ColumnIdentity]values.Type, len(cols))
	physicalTypes := p.GetKeyComponentTypes()
	if len(physicalTypes) != len(cols) {
		return nil, false
	}
	for i, c := range cols {
		key, ok := values.OrdinalOfNameIn(layout, c)
		if !ok {
			return nil, false
		}
		if _, duplicate := want[key]; duplicate {
			return nil, false
		}
		want[key] = physicalKeyTypeAt(physicalTypes, i)
	}
	return want, true
}

func physicalKeyTypeAt(types []values.Type, position int) values.Type {
	if position < 0 || position >= len(types) || types[position] == nil {
		return values.UnknownType
	}
	return types[position]
}

// HintCost: an InJoin re-runs its inner once per IN value. ImplementInJoinRule
// (rule_implement_in_join.go) matches ANY equality-bound inner — a unique
// index, a full primary-key bind, OR a non-unique secondary index — so
// "the inner does an equality point-lookup returning ~1 row" is only sound
// when isProvablePointProbe proves it. When it does, the IN-list length IS
// the output cardinality and each value pays TWO isolated, unamortized round
// trips — the index equality point-probe itself (ONE GetRange bound to that
// value, no batching across IN values) and the base-record fetch it resolves
// — the same physical shape properties.FetchCPU's doc comment establishes for
// any isolated point-probe/fetch, not the amortized multi-row ScanCPU rate.
//
// When it is NOT a provable point probe (e.g. `category IN ('a','b','c')`
// over a non-unique index), the child's own cardinality is the per-probe row
// count and must NOT be discarded — the same principle plan_properties.go's
// computeCardinalities uses for RecordQueryInJoinPlan
// (inSize.Times(child.GetMaxCardinality())) and RecordQueryInUnionPlan.
// HintCost already applies below. FlatMapCost is the exact right shape for
// this: the IN-list is a synthetic, free-to-produce "outer" of inListLen rows
// (RecordQueryValuesPlan.HintCost prices a literal row source at CPU 0)
// driving one execution of the SAME inner per row — precisely what a
// correlated dependent join costs.
func (p *RecordQueryInJoinPlan) HintCost(child []properties.Cost, _ properties.StatisticsProvider) properties.Cost {
	if len(child) == 0 {
		return properties.Cost{}
	}
	inListLen := float64(len(p.GetInValues()))
	if inListLen < 1 {
		inListLen = 10 // parameterized IN — values not bound at plan time
	}
	if isProvablePointProbe(p.GetInner()) {
		return properties.Cost{
			Cardinality: inListLen,
			CPU:         inListLen * (properties.FetchCPU + properties.FetchCPU) * properties.PhysicalWrapperCostMultiplier,
		}
	}
	return properties.FlatMapCost(properties.Cost{Cardinality: inListLen}, child[0])
}

// HintCost: an InUnion runs its child once per Cartesian-product
// IN-binding combination. Literal sources have an exact fanout; each source
// unavailable at planning time contributes the conservative default of 10
// values. A single exact combination executes the child directly, so it must
// not receive an artificial wrapper discount.
func (p *RecordQueryInUnionPlan) HintCost(child []properties.Cost, _ properties.StatisticsProvider) properties.Cost {
	if len(child) == 0 {
		return properties.Cost{}
	}
	fanout := estimatedInUnionFanout(p)
	if fanout == 0 {
		return properties.Cost{}
	}
	if fanout == 1 {
		return child[0]
	}
	in := child[0].Cardinality
	return properties.Cost{
		Cardinality: in * fanout,
		CPU:         (child[0].CPU*fanout + in*fanout*properties.UnionCPU) * properties.PhysicalWrapperCostMultiplier,
	}
}

func estimatedInUnionFanout(p *RecordQueryInUnionPlan) float64 {
	if exact, known := p.LiteralFanout(); known {
		return float64(exact)
	}
	if p == nil {
		return 1
	}

	// Preserve every known dimension and substitute ten only for an unknown
	// one. Saturating at MaxInt64 keeps the heuristic finite even for a
	// pathological number of dimensions.
	fanout := int64(1)
	bindings := p.GetBindingNames()
	sources := p.GetInSources()
	if len(sources) != len(bindings) {
		// A present but malformed source/binding shape cannot be assigned a
		// meaningful execution count. Keep it maximally conservative; valid
		// plans always align the two slices.
		return float64(math.MaxInt64)
	}
	if len(bindings) == 0 {
		return 1
	}
	for i := range bindings {
		size := int64(10)
		if i < len(sources) && sources[i] != nil {
			size = int64(len(sources[i]))
		}
		if size == 0 {
			return 0
		}
		if fanout > math.MaxInt64/size {
			return float64(math.MaxInt64)
		}
		fanout *= size
	}
	return float64(fanout)
}
