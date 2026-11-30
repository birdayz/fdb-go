// Portions derived from FoundationDB Record Layer (Identifier.java,
// FieldValue.java),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/functions"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/unicode15"
)

// colRef carries structured column identity: a (table, column) pair.
// Mirrors Java's Identifier{name, qualifier} / FieldValue(QOV(correlation), field).
// The table part is empty for unqualified references.
type colRef struct {
	table string // table alias or "" for unqualified
	col   string // bare column name
}

// parseColRef splits a flat "TABLE.COL" string into a structured colRef.
// Unqualified names produce colRef{"", "COL"}. The split is functions.SplitColRef.
func parseColRef(s string) colRef {
	table, col := functions.SplitColRef(s)
	return colRef{table: table, col: col}
}

// recordProjQualVsScan files one projected-column qualifier decision into the
// qualifier recovery census, cut by whether the projection's parse-tree triple
// for the SAME SLOT agrees with what the split manufactured.
//
// It records the split's OWN verdict (parseColRef's), never the shared
// classifier's, because the two disagree on a trailing dot and an instrument
// must report the decision the site actually made.
//
// The gate is read FIRST, before any classification. querycensus.RecordQualifierRecovery
// re-checks it, so a gate here is not needed for CORRECTNESS — it is needed so
// the census-off cost is the atomic load and nothing else. Classifying first
// and filing second would make production pay the ToUpper on every projected
// column to build an argument that is then discarded.
func recordProjQualVsScan(proj *logical.LogicalProject, slot int, upper string, ref colRef) {
	h := values.Census()
	if h == nil {
		return
	}
	ident, present := "", false
	// A ColumnRef that is not Present means "unknown", never "unqualified" —
	// the triple's own contract — so an absent one is NO counterparty rather
	// than an empty one that would read as a disagreement.
	if slot < len(proj.ProjectionRefs) {
		if r := proj.ProjectionRefs[slot]; r.Present {
			ident, present = unicode15.ToUpperString(r.Qualifier), true
		}
	}
	class := values.QualRecBare
	witness := ""
	switch {
	case !ref.isQualified():
	case !present:
		class = values.QualRecManufactured
	case unicode15.EqualFold(ref.table, ident):
		class, witness = values.QualRecAgreed, ident
	default:
		class = values.QualRecDiverged
		witness = ident
		if ident == "" {
			witness = "<unqualified>"
		}
	}
	h.QualifierRecovery(values.QualRecSiteProjQualVsScan, class, upper, witness)
}

// bare returns the unqualified column name.
func (r colRef) bare() string {
	return r.col
}

// isQualified returns true when the reference has a table qualifier.
func (r colRef) isQualified() bool {
	return r.table != ""
}
