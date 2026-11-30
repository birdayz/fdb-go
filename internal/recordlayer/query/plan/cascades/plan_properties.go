// Portions derived from FoundationDB Record Layer (
// DistinctRecordsProperty.java, PrimaryKeyProperty.java,
// StoredRecordProperty.java, RecordQueryUnionOnValuesPlan.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
)

// PlanPropertiesMap stores computed property values for each physical-plan
// wrapper expression in a Reference's final members.
type PlanPropertiesMap struct {
	props        map[expressions.RelationalExpression]properties.PropertyMap
	order        []expressions.RelationalExpression // insertion order
	dependencies map[expressions.RelationalExpression][]planPropertyDependency
	revision     uint64
}

// NewPlanPropertiesMap creates a new empty properties map.
func NewPlanPropertiesMap() *PlanPropertiesMap {
	return &PlanPropertiesMap{
		props:        make(map[expressions.RelationalExpression]properties.PropertyMap),
		dependencies: make(map[expressions.RelationalExpression][]planPropertyDependency),
	}
}

// Add computes and stores properties for the given physical wrapper.
func (m *PlanPropertiesMap) Add(w physicalPlanExpression) {
	if dependencies, computed := m.dependencies[w]; computed && planPropertyDependenciesUnchanged(dependencies) {
		return
	}
	if _, exists := m.props[w]; !exists {
		m.order = append(m.order, w)
	}
	m.props[w] = computeWrapperProperties(w)
	m.dependencies[w] = capturePlanPropertyDependencies(w)
	m.revision++
}

// Set stores an ALREADY-COMPUTED property map for an expression, preserving
// insertion order. Add is the computing twin; this one exists for carrying a
// source reference's entries into a reference restricted to a subset of its
// members (MemoizeMemberPlansFromOther), where recomputing would be both
// wasteful and a second, independently-derived answer to a question the source
// already answered.
func (m *PlanPropertiesMap) Set(expr expressions.RelationalExpression, props properties.PropertyMap) {
	if _, exists := m.props[expr]; !exists {
		m.order = append(m.order, expr)
	}
	m.props[expr] = props
	delete(m.dependencies, expr)
	m.revision++
}

// RetainMembers preserves the cached properties of surviving finals in member order.
func (m *PlanPropertiesMap) RetainMembers(members []expressions.RelationalExpression) {
	n, unchanged := 0, true
	for _, member := range members {
		if _, present := m.props[member]; present {
			if n >= len(m.order) || m.order[n] != member {
				unchanged = false
			}
			n++
		}
	}
	if unchanged && n == len(m.order) {
		return
	}
	retained := make(map[expressions.RelationalExpression]properties.PropertyMap, len(members))
	order := make([]expressions.RelationalExpression, 0, len(members))
	for _, member := range members {
		if props, ok := m.props[member]; ok {
			retained[member] = props
			order = append(order, member)
		}
	}
	for member := range m.dependencies {
		if _, present := retained[member]; !present {
			delete(m.dependencies, member)
		}
	}
	m.props = retained
	m.order = order
	m.revision++
}

// GetProperties returns the read-only computed properties for a wrapper expression.
func (m *PlanPropertiesMap) GetProperties(expr expressions.RelationalExpression) properties.PropertyMap {
	return m.props[expr]
}

// Expressions returns all wrapper expressions in insertion order.
func (m *PlanPropertiesMap) Expressions() []expressions.RelationalExpression {
	return m.order
}

// All returns the read-only underlying map. Callers that need deterministic
// iteration should use Expressions() and GetProperties() instead.
func (m *PlanPropertiesMap) All() map[expressions.RelationalExpression]properties.PropertyMap {
	return m.props
}

func computeWrapperProperties(w physicalPlanExpression) properties.PropertyMap {
	plan := w.GetRecordQueryPlan()
	return properties.PropertyMap{
		properties.PropDistinctRecords: computeDistinctRecords(w, plan),
		properties.PropStoredRecord:    computeStoredRecord(plan),
		properties.PropPrimaryKey:      computePrimaryKey(plan),
		properties.PropOrdering:        computeWrapperOrdering(w),
		properties.PropRichOrdering:    computeWrapperRichOrdering(w),
		properties.PropCardinalities:   computeCardinalities(w, plan),
		properties.PropDerivations:     ComputeDerivations(w),
	}
}

func computeDistinctRecords(w physicalPlanExpression, plan plans.RecordQueryPlan) bool {
	switch plan.(type) {
	case *plans.RecordQueryVectorIndexPlan:
		return plan.(*plans.RecordQueryVectorIndexPlan).ProducesDistinctRecords()
	case *plans.RecordQueryScanPlan:
		return true
	case *plans.RecordQueryIndexPlan:
		// Java DistinctRecordsProperty.visitIndexPlan: distinct iff the match
		// candidate did NOT create duplicates (empty candidate → false). NOT the
		// UNIQUE flag — a non-unique SCALAR index does not create duplicates and
		// so produces distinct records; only a fan-out index does not. The
		// candidate's createsDuplicates signal is stamped onto the plan at
		// build time (WithDistinctRecordsSignal).
		if ip, ok := plan.(*plans.RecordQueryIndexPlan); ok {
			return ip.ProducesDistinctRecords()
		}
		return false
	case *plans.RecordQueryCoveringIndexPlan:
		// Java DistinctRecordsProperty.visitCoveringIndexPlan delegates straight
		// to visitIndexPlan on the held index plan. The inner is a FIELD, not a
		// child quantifier (RFC-220 criterion C1), so child traversal never
		// reaches it and this arm must fold it explicitly — without it every
		// value-index access path reports NOT distinct and distinctness-dependent
		// rules silently stop firing.
		if cp, ok := plan.(*plans.RecordQueryCoveringIndexPlan); ok {
			return cp.ProducesDistinctRecords()
		}
		return false
	case *plans.RecordQueryCoveringIndexValuePlan:
		// DistinctRecordsProperty.visitCoveringIndexValuePlan: the index plan's.
		return plan.(*plans.RecordQueryCoveringIndexValuePlan).ProducesDistinctRecords()
	case *plans.RecordQueryMapPlan:
		return computeDistinctRecordsForMap(w)
	case *plans.RecordQueryFilterPlan,
		*plans.RecordQueryPredicatesFilterPlan,
		*plans.RecordQueryTypeFilterPlan,
		*plans.RecordQueryLimitPlan,
		// Sorting changes row order only. Its child reference is often a private
		// singleton without a precomputed property map, so use the guarded
		// ref-or-concrete fallback rather than treating it as non-distinct.
		*plans.RecordQueryInMemorySortPlan:
		return distinctRecordsFromChildRefOrInner(w)
	case *plans.RecordQueryInsertPlan,
		*plans.RecordQueryDeletePlan,
		*plans.RecordQueryUpdatePlan,
		*plans.RecordQueryTempTableInsertPlan,
		// A fetch is 1:1 (one record per index entry) — Java treats it as
		// transparent in DistinctRecordsProperty. Without this arm the M4
		// distinct fact is hidden above the common Fetch(IndexScan).
		*plans.RecordQueryFetchFromPartialRecordPlan:
		return distinctRecordsFromChildRef(w)
	case *plans.RecordQueryFirstOrDefaultPlan:
		return true
	case *plans.RecordQueryExplodePlan:
		// DistinctRecordsProperty.visitExplodePlan: every row of an ordinality
		// explode carries its own ordinal, one-based (SQL `AT`) or zero-based.
		return plan.(*plans.RecordQueryExplodePlan).IsWithOrdinality()
	case *plans.RecordQueryDefaultOnEmptyPlan,
		*plans.RecordQueryInJoinPlan:
		return distinctRecordsFromChildRef(w)
	case *plans.RecordQueryMergeSortUnionPlan:
		// Java's RecordQueryUnionOnValuesPlan/UnionOnKeyExpressionPlan (this
		// plan's counterpart) has no non-dedup mode at all — UnionCursor
		// always dedups, so DistinctRecordsProperty.visitUnionOnValuesPlan /
		// visitUnionOnKeyExpressionPlan return true unconditionally. Go
		// additionally supports removeDuplicates=false as an ordered UNION
		// ALL (see merge_sort_union.go's doc comment); that mode does NOT
		// remove duplicates, so the property must track the flag instead of
		// assuming Java's always-true answer.
		mp, ok := plan.(*plans.RecordQueryMergeSortUnionPlan)
		return ok && mp.RemovesDuplicates()
	case *plans.RecordQueryDistinctPlan,
		*plans.RecordQueryUnorderedPrimaryKeyDistinctPlan,
		*plans.RecordQueryIntersectionPlan,
		*plans.RecordQueryMultiIntersectionOnValuesPlan,
		*plans.RecordQueryInUnionPlan,
		// DistinctRecordsProperty.visitAggregateIndexPlan: an entry is a group.
		*plans.RecordQueryAggregateIndexPlan:
		return true
	case *plans.RecordQueryUnorderedUnionPlan,
		// RecordQueryUnionPlan is Go's NO-DEDUP UNION ALL variant (union.go:
		// "UNION ALL with no dedup"; executeUnion concatenates branches). It
		// does NOT remove duplicates, so it must NOT report distinct records —
		// otherwise ImplementDistinctFinalRule treats its partition as already
		// distinct and elides an enclosing SELECT DISTINCT, returning dups.
		*plans.RecordQueryUnionPlan:
		return false
	default:
		return false
	}
}

func distinctRecordsFromChildRef(w physicalPlanExpression) bool {
	qs := w.GetQuantifiers()
	if len(qs) != 1 {
		return false
	}
	ref := qs[0].GetRangesOver()
	return distinctRecordsForRef(ref)
}

func distinctRecordsForRef(ref *expressions.Reference) bool {
	pm := GetRefPlanPropertiesMap(ref)
	if pm == nil {
		return false
	}
	for _, props := range pm.All() {
		if !props.GetBool(properties.PropDistinctRecords) {
			return false
		}
	}
	return len(pm.All()) > 0
}

func distinctRecordsFromChildRefOrInner(w physicalPlanExpression) bool {
	qs := w.GetQuantifiers()
	if len(qs) != 1 || qs[0].GetRangesOver() == nil {
		return false
	}
	childRef := qs[0].GetRangesOver()
	if pm := GetRefPlanPropertiesMap(childRef); pm != nil && len(pm.All()) > 0 {
		return distinctRecordsForRef(childRef)
	}
	childPlan, ok := childPlanIfUnambiguous(childRef)
	if !ok {
		return false
	}
	childPhysical, ok := childPlan.(physicalPlanExpression)
	return ok && computeDistinctRecords(childPhysical, childPlan)
}

// computeDistinctRecordsForMap checks whether a RecordQueryMapPlan is an
// identity mapping (result value is a QuantifiedObjectValue whose
// correlation matches the inner quantifier alias). Identity maps
// transparently propagate child distinctness; non-identity maps reshape
// the output and distinctness is not preserved — matching Java's
// DistinctRecordsProperty.evaluateAtExpression for RecordQueryMapPlan.
func computeDistinctRecordsForMap(w physicalPlanExpression) bool {
	mw, ok := w.(*plans.RecordQueryMapPlan)
	if !ok {
		return false
	}
	rv := mw.GetResultValue()
	qov, ok := values.AsQuantifiedObjectValue(rv)
	if !ok {
		return false
	}
	if qov.Correlation() == mw.GetInnerQuantifier().GetAlias() {
		return distinctRecordsFromChildRef(w)
	}
	return false
}

func computeStoredRecord(plan plans.RecordQueryPlan) bool {
	switch plan.(type) {
	case *plans.RecordQueryTextIndexPlan,
		*plans.RecordQueryScanPlan,
		*plans.RecordQueryIndexPlan,
		// Java StoredRecordProperty.visitCoveringIndexPlan returns true, the
		// same constant as visitIndexPlan. RFC-220 criterion C1 makes the inner
		// a field, so the covering type needs its own arm rather than inheriting
		// one through child traversal.
		*plans.RecordQueryCoveringIndexPlan,
		*plans.RecordQueryCoveringIndexValuePlan,
		// A fetch turns a partial index entry into the stored record. Java's
		// StoredRecordProperty therefore returns true directly for this node;
		// delegating to its covering child would describe the input carrier, not
		// the row the fetch emits. The restricted-reference ordering constraint
		// is now preserved by MemoizeFinalExpressionsFromOther, so the ordered
		// InUnion alternatives that formerly blocked this truthful arm remain
		// retained.
		*plans.RecordQueryFetchFromPartialRecordPlan,
		*plans.RecordQueryVectorIndexPlan,
		*plans.RecordQueryDistinctPlan,
		*plans.RecordQueryInsertPlan,
		*plans.RecordQueryDeletePlan,
		*plans.RecordQueryUpdatePlan:
		return true
	case *plans.RecordQueryFilterPlan,
		*plans.RecordQueryPredicatesFilterPlan,
		*plans.RecordQueryTypeFilterPlan,
		*plans.RecordQueryLimitPlan,
		*plans.RecordQueryInMemorySortPlan,
		*plans.RecordQueryMapPlan,
		*plans.RecordQueryUnorderedPrimaryKeyDistinctPlan:
		return storedRecordFromChildren(plan.GetChildren())
	case *plans.RecordQueryFlatMapPlan:
		if p, ok := plan.(*plans.RecordQueryFlatMapPlan); ok &&
			p.InheritOuterRecordProperties() {
			return computeStoredRecord(p.GetOuter())
		}
		return false
	case *plans.RecordQueryFirstOrDefaultPlan,
		*plans.RecordQueryDefaultOnEmptyPlan:
		return false
	case *plans.RecordQueryInJoinPlan:
		return storedRecordFromChildren(plan.GetChildren())
	case *plans.RecordQueryInUnionPlan:
		return storedRecordFromChildren(plan.GetChildren())
	case *plans.RecordQueryUnionPlan,
		*plans.RecordQueryMergeSortUnionPlan,
		*plans.RecordQueryIntersectionPlan,
		*plans.RecordQueryMultiIntersectionOnValuesPlan,
		*plans.RecordQueryUnorderedUnionPlan,
		*plans.RecordQueryRecursiveDfsJoinPlan,
		*plans.RecordQueryRecursiveLevelUnionPlan:
		return storedRecordAllChildren(plan.GetChildren())
	default:
		return false
	}
}

func storedRecordFromChildren(children []plans.RecordQueryPlan) bool {
	if len(children) != 1 {
		return false
	}
	return computeStoredRecord(children[0])
}

func storedRecordAllChildren(children []plans.RecordQueryPlan) bool {
	for _, c := range children {
		if !computeStoredRecord(c) {
			return false
		}
	}
	return len(children) > 0
}

// scanPrimaryKeyValues is a scan's primary-key property: the structural key an
// index over the same type reports when the plan context supplied it, so scan
// and index plans share one property as Java's (both translate the type's key
// expression); otherwise the scan's own key coordinates, the only statement of
// its key a context without record metadata has.
func scanPrimaryKeyValues(p *plans.RecordQueryScanPlan) []values.Value {
	if pk := p.GetCommonPrimaryKeyValues(); pk != nil {
		return pk
	}
	return p.GetPrimaryKeyValues()
}

func computePrimaryKey(plan plans.RecordQueryPlan) any {
	switch p := plan.(type) {
	case *plans.RecordQueryVectorIndexPlan:
		if pk := p.GetCommonPrimaryKeyValues(); pk != nil {
			return pk
		}
		return nil
	case *plans.RecordQueryScanPlan:
		if pk := scanPrimaryKeyValues(p); pk != nil {
			return pk
		}
		return nil
	case *plans.RecordQueryIndexPlan:
		// RFC-189 B3 (re-port of the reverted M5): the plan carries the index's
		// common primary key translated to STRUCTURE-encoding Values (record-type
		// -key prefixes, nesting), stamped from the match candidate. Java's
		// PrimaryKeyProperty.visitIndexPlan does the same via
		// ScalarTranslationVisitor. Structural identity means Field("ID") never
		// equates Concat(RecordTypeKey(), Field("ID")) — the by-name conflation
		// that made M5 unsafe (ImplementDistinctUnionRule dropping rows). nil when
		// the candidate/def supplied no structural PK → the property abstains
		// (no dedup), the safe under-report.
		if pk := p.GetCommonPrimaryKeyValues(); pk != nil {
			return pk
		}
		return nil
	case *plans.RecordQueryCoveringIndexValuePlan:
		// PrimaryKeyProperty.visitCoveringIndexValuePlan: the index plan's.
		if pk := p.GetCommonPrimaryKeyValues(); pk != nil {
			return pk
		}
		return nil
	case *plans.RecordQueryCoveringIndexPlan:
		// Java PrimaryKeyProperty.visitCoveringIndexPlan delegates to
		// visitIndexPlan on the held index plan. RFC-220 criterion C1 makes the
		// inner a field, so without this arm the common primary key vanishes
		// above every value-index access path and ordered set operators lose the
		// key they dedup and merge on.
		if pk := p.GetCommonPrimaryKeyValues(); pk != nil {
			return pk
		}
		return nil
	case *plans.RecordQueryFilterPlan,
		*plans.RecordQueryPredicatesFilterPlan,
		*plans.RecordQueryTypeFilterPlan,
		*plans.RecordQueryLimitPlan,
		*plans.RecordQueryMapPlan,
		*plans.RecordQueryDistinctPlan,
		*plans.RecordQueryUnorderedPrimaryKeyDistinctPlan,
		*plans.RecordQueryInJoinPlan,
		*plans.RecordQueryInUnionPlan,
		*plans.RecordQueryFirstOrDefaultPlan,
		*plans.RecordQueryDeletePlan,
		// A fetch is 1:1 — Java's PrimaryKeyProperty passes it through to its
		// single child, so the M5 index common-PK survives above the fetch.
		*plans.RecordQueryFetchFromPartialRecordPlan:
		return pkFromChildren(plan.GetChildren())
	case *plans.RecordQueryFlatMapPlan:
		if p.InheritOuterRecordProperties() {
			return computePrimaryKey(p.GetOuter())
		}
		return nil
	case *plans.RecordQueryUnionPlan,
		*plans.RecordQueryMergeSortUnionPlan,
		*plans.RecordQueryIntersectionPlan,
		*plans.RecordQueryMultiIntersectionOnValuesPlan,
		*plans.RecordQueryUnorderedUnionPlan:
		return commonPKFromChildren(plan.GetChildren())
	default:
		return nil
	}
}

func pkFromChildren(children []plans.RecordQueryPlan) any {
	if len(children) != 1 {
		return nil
	}
	return computePrimaryKey(children[0])
}

func commonPKFromChildren(children []plans.RecordQueryPlan) any {
	if len(children) == 0 {
		return nil
	}
	first := computePrimaryKey(children[0])
	if first == nil {
		return nil
	}
	firstPK := first.([]values.Value)
	for _, c := range children[1:] {
		childPK := computePrimaryKey(c)
		if childPK == nil {
			return nil
		}
		pk := childPK.([]values.Value)
		if len(pk) != len(firstPK) {
			return nil
		}
		for i := range pk {
			if !values.ValuesStructurallyEqual(pk[i], firstPK[i]) {
				return nil
			}
		}
	}
	return firstPK
}

// computeRefPlanProperties computes and stores plan properties for all
// final-member physical plans in the given Reference. Called during the
// PLANNING phase after ImplementationRules have fired on ref.
func computeRefPlanProperties(ref *expressions.Reference) {
	members := ref.FinalMembers()
	if len(members) == 0 {
		members = ref.AllMembers()
	}
	pm := GetRefPlanPropertiesMap(ref)
	if pm == nil {
		pm = NewPlanPropertiesMap()
	}
	for _, m := range members {
		if ph, ok := m.(physicalPlanExpression); ok {
			pm.Add(ph)
		}
	}
	pm.RetainMembers(members)
	ref.SetPlanProperties(pm)
}

// GetRefPlanPropertiesMap retrieves the PlanPropertiesMap from a Reference,
// or nil if not yet computed.
func GetRefPlanPropertiesMap(ref *expressions.Reference) *PlanPropertiesMap {
	if ref == nil {
		return nil
	}
	pm, _ := ref.GetPlanProperties().(*PlanPropertiesMap)
	return pm
}
