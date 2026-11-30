// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import "fdb.dev/internal/relational/query/logical"

// postSortStripSlot is one output slot of the aggregate-output Project
// deliberately emitted after ORDER BY. A direct slot addresses the aggregate's
// native output ABI through aggregateOutputOrdinal; a computed slot is evaluated
// from postAggExprs and carries a negative ordinal.
type postSortStripSlot struct {
	projection             string
	alias                  string
	aggregateOutputOrdinal int
	computed               bool
	sqlName                string
}

// outputOrdinal is the slot's native aggregate output ordinal, ok=false when
// the slot is computed or has none.
func (s postSortStripSlot) outputOrdinal() (ordinal int, ok bool) {
	return s.aggregateOutputOrdinal, s.aggregateOutputOrdinal >= 0
}

// postSortStripSlotsOf copies the per-slot state of the aggregate-output
// projection p. Its parallel slices all have one entry per projection.
func postSortStripSlotsOf(p *logical.LogicalProject) []postSortStripSlot {
	slots := make([]postSortStripSlot, len(p.Projections))
	for i, projection := range p.Projections {
		slot := postSortStripSlot{projection: projection, aggregateOutputOrdinal: invalidAggregateOutputOrdinal}
		if i < len(p.Aliases) {
			slot.alias = p.Aliases[i]
		}
		if i < len(p.AggregateOutputOrdinals) {
			slot.aggregateOutputOrdinal = p.AggregateOutputOrdinals[i]
		}
		if i < len(p.IsComputed) {
			slot.computed = p.IsComputed[i]
		}
		if i < len(p.SQLNames) {
			slot.sqlName = p.SQLNames[i]
		}
		slots[i] = slot
	}
	return slots
}

// newPostSortStripProject rebuilds the aggregate-output Project over op. Aliases
// stay nil when no slot is aliased, as buildPostAggregateProjection emits them.
func newPostSortStripProject(op logical.LogicalOperator, slots []postSortStripSlot) *logical.LogicalProject {
	projections := make([]string, len(slots))
	var aliases []string
	ordinals := make([]int, len(slots))
	computed := make([]bool, len(slots))
	sqlNames := make([]string, len(slots))
	for i, slot := range slots {
		projections[i] = slot.projection
		if slot.alias != "" && aliases == nil {
			aliases = make([]string, len(slots))
		}
		if aliases != nil {
			aliases[i] = slot.alias
		}
		ordinals[i] = slot.aggregateOutputOrdinal
		computed[i] = slot.computed
		sqlNames[i] = slot.sqlName
	}
	proj := logical.NewProject(op, projections, aliases)
	proj.AggregateOutputOrdinals = ordinals
	proj.IsComputed = computed
	proj.SQLNames = sqlNames
	return proj
}

// postSortStripSQLNames lists the slots' SQL-name qualification in slot order.
func postSortStripSQLNames(slots []postSortStripSlot) []string {
	names := make([]string, len(slots))
	for i, slot := range slots {
		names[i] = slot.sqlName
	}
	return names
}
