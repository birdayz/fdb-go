// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, FieldValue.java, NumericAggregationValue.java,
// and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package query

import (
	"strings"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/unicode15"
)

// sortSource classifies a projected-EXISTS fold's FROM source for ORDER BY
// key handling. The FlatMap's merged outer row carries columns under different
// key shapes depending on the source:
//
//   - single-table (isJoin=false): the outer scan row flows columns under their
//     BARE names (`ID`, `COL1`). A qualified ORDER BY key (`t1.col1`) is stripped
//     to its bare column so it resolves against that row.
//   - binary INNER JOIN (isJoin=true): mergeRows writes BOTH bare last-leg-wins
//     keys AND authoritative QUALIFIED `LEG.COL` keys. The bare key picks the
//     WRONG leg, so a qualified ORDER BY key (`t2.sk`) must be PRESERVED as the
//     QUALIFIED key (`T2.SK`) and resolve against the qualified merged-row key.
//     legAliases are the join's leg FROM-aliases (left, right) — a qualified
//     sort key whose qualifier names a leg is rebased onto that leg; one whose
//     qualifier names neither leg is treated as bare (defensive: it cannot be
//     attributed to a known leg).
//
// This is the sort-key analog of the NLJ rule's rebaseOuterLegValue / the P1a
// alias-binding fix: a join's merged row is resolved by qualified key, never the
// last-leg-wins bare key.
type sortSource struct {
	isJoin     bool
	legAliases []string
	// legTypes are the per-leg flowed layouts, parallel to legAliases
	// (ordinalLegType; nil entries for underivable legs), and singleType the
	// single-table layout — the layout authorities that let
	// sortKeySourceValue emit BAKED source-column references. Baked, the
	// value-based output-membership match (sortKeyInOutput /
	// pullUpToOutputField) compares equal against the resolver's baked
	// projection values (baked vs lazy is UNEQUAL by the identity refinement),
	// and an appended hidden sort column resolves positionally at eval.
	legTypes   []*values.RecordType
	singleType *values.RecordType
}

// classifySortSource inspects the fold's FROM input. A binary INNER LogicalJoin
// is a join source (its two legs flow under qualified merged-row keys); anything
// else (a single scan, a CTE/derived table) is single-table. Only INNER joins
// reach the projected-EXISTS fold (buildExistentialJoinSelect rejects outer
// joins), so we classify only that shape as a join.
func (t *cascadesTranslator) classifySortSource(tc translateCtx, input logical.LogicalOperator) sortSource {
	if j, ok := input.(*logical.LogicalJoin); ok && j.Kind == logical.JoinInner {
		// BINDING correlations, not display aliases: the fold's quantifiers
		// and merged-row keys carry the
		// binding (buildExistentialJoinSelect), and a duplicate-alias sort
		// key resolves to a binding-qualified value — display-named
		// legAliases ([A, A]) failed to attribute it and the key silently
		// degraded to the bare last-leg-wins read. Identical to the alias
		// for every non-duplicate leg. BURIED bindings under a box
		// leg join the set (structural walk) — a sort key qualified by a
		// buried source (`ORDER BY d.id` over `(dept LEFT emp) JOIN cat`)
		// must attribute to ITS leg, never degrade to the bare
		// first-match read (which silently sorted by the wrong column).
		var legAliases []string
		var legTypes []*values.RecordType
		var collect func(op logical.LogicalOperator)
		collect = func(op logical.LogicalOperator) {
			if cj := gatedLegBox(op); cj != nil {
				collect(cj.Left)
				collect(cj.Right)
				return
			}
			if b := sourceBinding(op); b != "" {
				legAliases = append(legAliases, b)
				// The leg's flowed layout (nil when underivable — the
				// source value then stays lazy, loud at eval).
				legTypes = append(legTypes, t.ordinalLegType(tc, op))
			}
		}
		collect(j.Left)
		collect(j.Right)
		return sortSource{isJoin: true, legAliases: legAliases, legTypes: legTypes}
	}
	return sortSource{isJoin: false, singleType: t.ordinalLegType(tc, input)}
}

// sortKeyName returns the upper-cased name a sort key resolves against the folded
// output record. Single-table: the BARE column (`T1.COL1`→`COL1`). JOIN: the
// QUALIFIED key when the qualifier names a known leg (`T2.SK`→`T2.SK`), else the
// bare column. Returns "" when the key is not a simple column reference (a
// computed expression). Used only by the computed-key nameability guard;
// output membership is VALUE-based (sortKeyInOutput), not by this name.
func (s sortSource) sortKeyName(k logical.SortKey) string {
	field := sortKeyFieldRef(k)
	if field == "" {
		return ""
	}
	// The identity is read for the CENSUS alone — resolveKeyName's answer does
	// not depend on it — so the gate is hoisted above it. Census-off this is one
	// atomic load; the call it guards allocates a ToUpper per sort key.
	var ident string
	var present bool
	if values.Census() != nil {
		ident, present = sortKeyQualifierIdentity(k)
	}
	return s.resolveKeyName(field, ident, present)
}

// sortKeyQualifierIdentity returns the STRUCTURED qualifier a sort key carries,
// and whether it carries one at all. Those are different facts and the second is
// not derivable from the first: a key that states an UNQUALIFIED reference
// carries the identity "" and a key that states nothing also carries "", and
// they mean opposite things — the first says "the parser saw one segment", the
// second says "nobody captured what the parser saw".
//
// Two channels, in precedence order, because they are two different strengths of
// evidence:
//
//   - A resolved FieldValue over a QuantifiedObjectValue. This is the STRONGEST,
//     and it is the one that makes the EXISTS fold's split a round trip:
//     sortKeyFieldRef RENDERS `LEG.COL` out of exactly this correlation, and
//     splitQualifier then slices that rendering back apart. The identity was
//     never lost — it was joined and re-parsed.
//   - The parse-tree triple the key carries (Bare/Qualifier/Qualified), under
//     SortKey's own convention that a populated Bare marks a captured triple.
func sortKeyQualifierIdentity(k logical.SortKey) (string, bool) {
	if fv, ok := values.AsFieldValue(k.Value); ok {
		if qov, isQOV := values.AsQuantifiedObjectValue(fv.ChildValue()); isQOV {
			return unicode15.ToUpperString(qov.Correlation().Name()), true
		}
	}
	if k.Bare != "" {
		return unicode15.ToUpperString(k.Qualifier), true
	}
	return "", false
}

// sortKeyFieldRef returns the RAW (possibly-qualified) field reference a column
// sort key names — `T1.ID`, `COL1` — or "" when the key is a computed
// expression. Unlike sortKeyName it does NOT strip the qualifier, so callers can
// (a) build the source-column VALUE the key references for value-based output
// membership, and (b) name an appended hidden field by the qualified provenance
// (collision-free with an output alias — RFC-141 R4 P2b).
//
// VERBATIM: use (b) MINTS A FIELD NAME, so this is an output-naming authority
// wearing a reference's clothes, and it took its inputs from the same
// ColumnNameValue rendering and SortKey.Expr text that every neighbouring
// authority stopped folding.
func sortKeyFieldRef(k logical.SortKey) string {
	if fv, ok := values.AsFieldValue(k.Value); ok {
		// A composite leg reference (FieldValue{col, QOV(leg)}) — render LEG.COL.
		return values.ColumnNameValue(fv)
	}
	if k.Value != nil {
		// Non-field Value (computed expression) — not a nameable column.
		return ""
	}
	field := strings.TrimSpace(k.Expr)
	if field == "" {
		return ""
	}
	// A bare or qualified identifier only — reject anything with operators,
	// parentheses, or whitespace (a computed expression), which the folded
	// record cannot expose by a single name.
	for _, r := range field {
		if !(r == '_' || r == '.' || (r >= '0' && r <= '9') || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z')) {
			return ""
		}
	}
	return field
}

// sortKeySourceValue returns the SOURCE-COLUMN value a column sort key references
// — the value that, when evaluated against the existential SelectExpression's
// flowed outer/merged row, yields the column the user asked to sort by:
//
//   - single-table: a BARE FieldValue over the outer scan row (`t1.id`→FieldValue{ID}).
//   - JOIN leg: a QUALIFIED leg reference (`t2.sk`→FieldValue{Field:SK, Child:QOV(T2)})
//     so the NLJ rule's rebaseOuterLegValue rewrites it onto the authoritative
//     merged-row `LEG.COL` key (never the last-leg-wins bare key).
//
// This is the value used for VALUE-based output membership: a sort key is "in the
// output" iff an output field's VALUE equals this source-column value — NOT iff
// its bare name matches an output field NAME. The bare-name test conflated a
// qualified source reference (`t1.id`) with an unrelated output alias that shares
// the bare name (`col1 AS id` → output column named `ID`), so the sort ordered by
// the wrong column (RFC-141 R4 P2b). Returns nil for a computed key.
func (s sortSource) sortKeySourceValue(k logical.SortKey) values.Value {
	// Resolver Values are already exact and source-owned. Reconstructing them
	// from rendered names was needed only for the retired childless carrier; it
	// can change both the owner and a nested path. A missing Value is unresolved
	// metadata and makes the EXISTS fold inapplicable.
	if k.Value != nil {
		return k.Value
	}
	return nil
}

// legIndexOfNestedKey attributes a nested sort key to one of the join's legs.
//
// IDENTITY, never the rendered name. A nested key's own reference hangs off the
// leg's QuantifiedObjectValue, so the correlation IS the answer — and it is the
// only channel that survives a duplicate display alias, which classifySortSource
// collects BINDING correlations precisely to handle. Splitting a rendered
// `T1.N.SK` on a dot would be the RFC-197 channel this whole surface removes: the
// last-dot split yields `SK`, and the first yields a qualifier that a self-join
// spells identically for both legs.
//
// Declines (ok=false) when the key states no correlation. That is not a
// theoretical arm — an unqualified nested key over a single-table source carries
// no QOV at all — and there is no correct guess: the bare-name fallback the flat
// arm uses is last-leg-wins, which is the silent wrong-column read.
func (s sortSource) legIndexOfNestedKey(fv values.FieldValue) (int, bool) {
	qov, isQOV := values.AsQuantifiedObjectValue(fv.ChildValue())
	if !isQOV {
		return 0, false
	}
	for li, leg := range s.legAliases {
		if leg == "" {
			continue
		}
		if values.SameLeg(values.NamedCorrelationIdentifier(leg), qov.Correlation()) {
			return li, true
		}
	}
	return 0, false
}

// sortKeyInOutput reports whether some output field genuinely PROJECTS the source
// column a sort key references — a VALUE match against the source-column value,
// not a bare-name match against an output field's NAME. Returns the matching
// output field name (so the caller can pull the key up to it), or "" when the
// source column is not projected (a hidden remainingOrderBy column is appended).
func (s sortSource) sortKeyInOutput(k logical.SortKey, fields []values.RecordConstructorField) (string, bool) {
	src := s.sortKeySourceValue(k)
	if src == nil {
		return "", false
	}
	for _, f := range fields {
		if f.Value != nil && values.SemanticEqualsUnderAliasMap(src, f.Value, values.EmptyAliasMap()) {
			return f.Name, true
		}
	}
	return "", false
}

// resolveKeyName maps a (possibly qualified) sort-key field reference to the name
// it resolves against the folded output record, per the source's key shape.
func (s sortSource) resolveKeyName(field string, ident string, identPresent bool) string {
	up := unicode15.ToUpperString(field)
	if !s.isJoin {
		return stripSortQualifier(up)
	}
	recordExistsSortSplit(up, ident, identPresent)
	// JOIN source: keep the qualified `LEG.COL` key when the qualifier names a
	// known leg (it resolves the authoritative merged-row qualified key). A bare
	// key, or one whose qualifier is not a leg, falls back to the bare column.
	if qual, _, ok := splitQualifier(up); ok {
		for _, leg := range s.legAliases {
			if leg != "" && unicode15.ToUpperString(leg) == qual {
				return up
			}
		}
	}
	return stripSortQualifier(up)
}

// extraSortCol is a hidden remainingOrderBy column appended to the folded
// projection: a NAME (the qualified field reference for a flat key, the resolved
// PATH for a nested one) and the source-column VALUE it reads (bare for
// single-table, qualified leg ref for a JOIN).
//
// The name is HYGIENE, not the identity. It keeps a hidden column from being
// spelled like an output alias sharing the bare column name (RFC-141 R4 P2b) and
// from two struct members being spelled alike, and it is the DISPLAY name the
// re-applied sort renders into EXPLAIN. What actually resolves a sort key onto
// its column is the VALUE match in pullUpToOutputField, which emits a baked
// ORDINAL — so a name that collided anyway (a quoted identifier can contain a
// dot) still resolves correctly. Identity is the value; the name is what a human
// reads.
type extraSortCol struct {
	name string
	val  values.Value
}

// collectExtraSortColumns returns the hidden columns to append to the folded
// projection: the ORDER BY columns whose SOURCE column is NOT already projected
// by an output field (Java's remainingOrderByExpressions). Membership is
// VALUE-based (sortKeyInOutput) — a key is "in output" only when an output field
// genuinely projects its source column, never merely sharing a bare name with an
// output alias. A sort key whose column can't be named (a computed expression) is
// skipped here — the caller (translateProjectOverExistsFilter) has already bailed
// the fold for any computed key absent from the projection, so a computed key
// reaching this point is a SELECTED expression that pulls up to its own output
// field.
//
// Order is stable and de-duplicated BY VALUE, never by the appended column's name
// (see extraSortColOfValue). Naming is a separate concern handled by
// sortKeyExtraColumnName: a flat key keeps its QUALIFIED field reference so it
// cannot collide with an output column, and a nested key is named by its resolved
// PATH so two members of one struct root are not spelled alike.
func collectExtraSortColumns(chain []logical.LogicalOperator, fields []values.RecordConstructorField, src sortSource) []extraSortCol {
	var extra []extraSortCol
	for _, op := range chain {
		s, ok := op.(*logical.LogicalSort)
		if !ok {
			continue
		}
		for _, k := range s.Keys {
			name := sortKeyExtraColumnName(k)
			if name == "" {
				continue
			}
			if _, inOutput := src.sortKeyInOutput(k, fields); inOutput {
				continue
			}
			// The VALUE is computed BEFORE identity is asserted, because the
			// value IS the identity. The dedup this replaced consulted a
			// rendered name first and so decided on a spelling it had not yet
			// earned the right to trust: two nested keys of one struct root
			// both render the root, and the second key's column was dropped as
			// a duplicate of the first while reading a different member.
			val := src.sortKeySourceValue(k)
			if val == nil {
				continue
			}
			if extraSortColOfValue(extra, val) >= 0 {
				continue
			}
			extra = append(extra, extraSortCol{name: name, val: val})
		}
	}
	return extra
}

// extraSortColOfValue returns the index of an already-collected hidden column
// that reads the SAME source value, or -1. This is Java's membership test —
// Expressions.difference over canBeDerivedFrom (Expressions.java:124-146,
// Expression.java:254-264) — and it is deliberately the same comparison
// sortKeyInOutput applies against the OUTPUT, applied here among the appended
// columns themselves.
//
// THE EQUALITY IS SYMMETRIC AND MUST STAY SYMMETRIC. Java's derivation test is
// ASYMMETRIC and is sound only in the direction Java uses it: an order-by
// expression against the OUTPUT. Applied among the extras it inverts — for
// `ORDER BY n, n.sk` the member IS derivable from its struct root, so an
// asymmetric test would drop `n.sk`'s column and recreate exactly the defect
// this function was repaired for, with a Java citation attached to it. Anyone
// "upgrading" this to canBeDerivedFrom for closer Java alignment is reintroducing
// the bug.
//
// Equality separates the two keys structurally, not by name: EqualsWithoutChildren
// compares baked FieldValues by their full ordinal PATH, so `n.co` and `n.sk`
// share the Field `N` and stay distinct. The CHILDREN recursion is load-bearing
// on the join arm and must not be optimised away — two legs whose struct sits at
// the same ordinals have EQUAL paths, and only the QOV correlation child keeps
// `t1.n.sk` from merging with `t2.n.sk`.
func extraSortColOfValue(extra []extraSortCol, val values.Value) int {
	for i, e := range extra {
		if e.val != nil && values.SemanticEqualsUnderAliasMap(val, e.val, values.EmptyAliasMap()) {
			return i
		}
	}
	return -1
}

// sortKeyExtraColumnName names the hidden column a sort key gets appended as.
//
// A NESTED key is named by its RESOLVED PATH (`N.CO`), never by sortKeyFieldRef's
// flat rendering, which for an unqualified nested key returns a SINGLE segment of
// the path — the LEAF, `CO`. (fv.Child is nil, so the ToUpper(fv.Field) arm
// fires. Childlessness is what selects that arm and it says nothing about how
// many segments the key has: the source-relative mint fuses a whole descent onto
// a childless root, so a nested key reaches this arm routinely.) The flat name is
// a faithful answer to "what does this key spell" and a wrong answer to "which
// column is this", which is the question an appended field's name is asked. Two
// members of one struct root would otherwise be spelled alike in a single
// RecordConstructorValue — and a leaf name additionally collides with any
// top-level column sharing its spelling, which is a different column of a
// possibly different type.
//
// The nested-over-JOIN shape already renders the path (fv.Child is the leg's QOV,
// so sortKeyFieldRef takes the ColumnNameValue branch), and this recomputes the
// identical string there. FLAT keys keep their qualified provenance name
// (`T1.ID`), which is what keeps a hidden column from shadowing an output alias
// sharing the bare column name.
func sortKeyExtraColumnName(k logical.SortKey) string {
	if path, nested := values.NestedResolvedPath(k.Value); nested {
		return path
	}
	return sortKeyFieldRef(k)
}

// nestedResolvedSortKey reports whether a sort key carries a multi-accessor
// resolved path — THE definition of "this key is nested", read by every site that
// needs to know.
//
// It exists as one function because the predicate was hand-copied at three sites
// and a fourth was about to be added. That drift is not hypothetical: the arms
// that made a nested key carry a distinct per-member value were added ABOVE the
// name derivation without the naming site learning about it, which is precisely
// how two keys came to read different columns while being named the same.
// The predicate itself now lives in values.NestedResolvedPath, so the sort side
// and the projection/group-key sides cannot disagree about what "nested" means;
// this stays as the SortKey-shaped wrapper its three structural callers need.
func nestedResolvedSortKey(k logical.SortKey) (values.FieldValue, bool) {
	if _, nested := values.NestedResolvedPath(k.Value); !nested {
		return nil, false
	}
	return values.AsFieldValue(k.Value)
}

// stripSortQualifier returns the upper-cased BARE column name of a (possibly
// qualified) sort-key field reference: `T1.COL1` → `COL1`, `COL1` → `COL1`. A SQL
// `alias.column` reference has the column as its FINAL dotted segment, so we take
// everything after the last `.`. An empty or trailing-dot input yields the
// upper-cased whole (defensive).
func stripSortQualifier(field string) string {
	up := unicode15.ToUpperString(field)
	if i := strings.LastIndex(up, "."); i >= 0 && i+1 < len(up) {
		return up[i+1:]
	}
	return up
}

// recordExistsSortSplit files one splitQualifier decision into the qualifier
// recovery census. It is a free function rather than a wrapper around
// splitQualifier itself because the two callers reach the split through
// different paths and only they hold the sort key whose structured identity is
// the counterparty; a recorder inside splitQualifier would have to report every
// call as MANUFACTURED and would erase the one thing this site is measured for.
//
// The classification is delegated so this site cannot bucket its own
// disagreement as "no counterparty".
//
// The gate is read FIRST. Unlike its siblings this helper's own body is
// allocation-free, so the gate here buys little; the cost this site actually
// imposes census-off is sortKeyQualifierIdentity's ToUpper at the CALLER, and
// that is why it hoists the gate above the helper rather than relying on this
// one.
func recordExistsSortSplit(up, ident string, identPresent bool) {
	h := values.Census()
	if h == nil {
		return
	}
	class, _ := values.ClassifyQualifierRecovery(up, ident, identPresent)
	witnessIdent := ident
	if !identPresent {
		witnessIdent = ""
	} else if ident == "" {
		// An identity that is PRESENT and unqualified is not the same as an
		// absent one, and a witness rendering both as "" would hide exactly the
		// pair a DIVERGED reading turns on.
		witnessIdent = "<unqualified>"
	}
	h.QualifierRecovery(values.QualRecSiteExistsSortSplit, class, up, witnessIdent)
}

// splitQualifier splits an upper-cased `QUAL.COL` reference into (QUAL, COL, true).
// A bare name, an empty string, or a trailing/leading dot yields ("", "", false).
// Only a SINGLE qualifier is split (the LAST dot) — a deeper `A.B.C` is uncommon
// in the EXISTS fold and is treated as qualifier `A.B`, column `C`.
func splitQualifier(field string) (string, string, bool) {
	up := unicode15.ToUpperString(field)
	i := strings.LastIndex(up, ".")
	if i <= 0 || i+1 >= len(up) {
		return "", "", false
	}
	return up[:i], up[i+1:], true
}
