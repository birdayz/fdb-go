// Portions derived from FoundationDB Record Layer (FieldValue.java,
// CastValue.java, ArithmeticValue.java, PromoteValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2024 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package values

import (
	"encoding/binary"

	"fdb.dev/internal/unicode15"
)

// NestedResolvedPath returns the upper-cased dotted PATH a FUSED NESTED field
// reference reads, and reports whether v is one.
//
// THE DEFINITION OF "NESTED" IS THE MULTI-ACCESSOR RESOLVED PATH, and it is one
// function because the predicate is the whole subtlety. The SQL resolver FUSES
// `n.sk` into ONE FieldValue with Resolved=[N,SK] — Java does exactly the same
// fuse (SemanticAnalyzer.lookupNestedField, SemanticAnalyzer.java:598
// `FieldValue.ofFieldsAndFuseIfPossible`) and then names the result by the
// REQUESTED IDENTIFIER `n.sk` rather than by the fused value
// (SemanticAnalyzer.java:599).
//
// `Field` cannot substitute, and the reason SURVIVED the mint fix that made it
// the LEAF name. It used to answer "what struct does this read out of", so
// `n.sk` and `n.co` shared it; it now answers "which member", so `t1.n.sk` and
// a flat `sk` share it instead. Either way it is one segment of a path and the
// question here needs all of them. Every output-naming authority must take the
// path. Reading `Field` there spells two different columns alike, and a
// name-keyed reader then serves one of them where the other was asked for.
//
// THE PATH IS QUALIFIED WHEN THE REFERENCE HAS A CHILD, and that is a decision,
// not a leak. With ≥2 FROM sources the resolver emits the reference through its
// quantifier (`resolveScopedColumn`'s correlated arm), so the FieldValue carries
// `Child = QOV(T1)` and this returns `T1.N.SK`; with one source it returns
// `N.SK`. MEASURED end-to-end: `SELECT n.sk, n.co FROM t1, t2` explains as
// `Project([T1.N#1.SK#0, T1.N#1.CO#1], ...)` against `Project([N#1.SK#0, ...])`
// for the single-source form.
//
// The qualifier is KEPT because dropping it would be the same conflation one
// level up: over `FROM t1, t2` where both declare an `n`, `T1.N.SK` and
// `T2.N.SK` are different columns and a bare `N.SK` collapses them in exactly
// the name-keyed maps this predicate exists to protect. It is also what the two
// neighbouring authority already does for a childful reference — `sortKeyFieldRef`
// renders `LEG.COL` (cascades_translator.go) — so qualifying here makes the
// nested arm agree with it rather than inventing another rule. The remaining asymmetry is
// ProjectionColumnName's own non-nested arm, which returns a bare `Field`; that
// arm is deliberately untouched, because changing it moves emitted names for
// every flat qualified projection and is a separate change.
//
// Java agrees, and structurally: the fused nested reference is named by the
// REQUESTED IDENTIFIER (`SemanticAnalyzer.java:599`), an `Identifier` whose
// `fullyQualifiedName()` retains its qualifiers, and the top-level projection
// then strips them for the user-visible label
// (`Identifier.withoutQualifier`, Identifier.java:101). Go does the same: the
// display label for both forms is the bare leaf `SK` — measured, so the
// qualifier is an INTERNAL slot key and never reaches the user.
//
// A path step can never contain the `#` that explainValueOrdinals escapes: a
// struct member name must be a valid protobuf identifier and DDL refuses
// anything else ("field name \"a#1\": a#1 it not a valid protobuf identifier",
// measured). That is now belt AND braces rather than the only argument — the
// escape no longer fires on an ordinal-free rendering at all. See the escape's
// own note in explainValueOrdinals.
func NestedResolvedPath(v Value) (string, bool) {
	fv, ok := v.(*fieldValue)
	if !ok || fv.Resolved == nil || len(fv.Resolved.Accessors) <= 1 {
		return "", false
	}
	// Verbatim, like every other naming authority: a nested path is built from
	// the accessors' own Field text, and those come from the descriptor.
	return ColumnNameValue(fv), true
}

// ProjectionColumnName is the projection output-column NAMING CONTRACT: the
// name a projected Value's result is keyed under, alias-absent, in the
// emitted positional row's type. A NESTED
// FieldValue projects under its resolved PATH ("N.SK"); any other FieldValue
// under its (possibly dotted)
// Field; any other Value under its upper-cased ORDINAL-FREE rendering (a
// computed expression like `n + 1` is keyed "(N + 1)"). Shared here so the
// planner/translator side can READ a projection's output by the exact key the
// executor WRITES — reading by any other rendering (e.g. the logical layer's
// un-parenthesized "N + 1") is a loud
// OrdinalResolutionError on valid SQL.
//
// ORDINAL-FREE IS THE WHOLE POINT OF THE THIRD ARM, and it was ExplainValue
// until the corpus showed what that costs. An ordinal is a PLAN-TIME BINDING of
// a reference; a column's name is not, so a name carrying one changes when the
// same reference is baked — the lockstep ColumnNameValue exists to hold. The
// composite arm was the one route that could mint such a name (the other two
// return schema text), and it did: `SELECT id + 1` inside a CTE keyed its output
// `(C1.ID#0 + 1)`, which the enclosing projection then re-read as a FIELD whose
// text contains a `#`, so the explain escape doubled it and the slot key read
// `(C1.ID##0 + 1)`. One line of the corpus carried it (cte.yaml#25) — the escape
// mechanism is in explainValueOrdinals' fieldValue arm, which now doubles only
// when it is rendering ordinals to disambiguate from.
//
// The nested arm is NOT a special case bolted on: it is the same rule the sort
// side already applies (sortKeyExtraColumnName) and the same rule Java applies
// to every resolved reference. `Field` carries ONE segment — the struct root
// when this was written, the leaf now — so without the path `SELECT n.sk, n.co`
// emitted two slots named `N` (measured, visible to the user as duplicate
// column labels over correct data) and `SELECT t1.n.sk, sk` would emit two
// named `SK`. The path is what separates them.
func ProjectionColumnName(v Value) string {
	if path, nested := NestedResolvedPath(v); nested {
		return path
	}
	if fv, ok := v.(*fieldValue); ok {
		return fv.Field
	}
	// Verbatim, like the two arms above it. A computed column's name is a
	// RENDERING of the expression, and both the writer of the slot and every
	// re-reader derive it from this one function — so folding buys nothing and
	// costs the case of any quoted identifier the expression mentions.
	return ColumnNameValue(v)
}

// OutputColumnName is the projection OUTPUT-name authority: the name that keys
// the emitted positional row's slot for a projected column, and therefore the name any downstream re-reader must use on the
// ordinal frontier — the upper-cased ALIAS when the column carries one, else
// the ProjectionColumnName rendering. It lives here so every site derives the
// name from ONE rule instead of a hand-synchronized copy — two copies of this
// rule have disagreed before (the
// executor wrote alias-preferring slot names while the recursive-CTE leg wrap
// re-read by ProjectionColumnName alone — a loud OrdinalResolutionError on
// valid SQL, no fallback by design). Both sites delegate here.
func OutputColumnName(v Value, alias string) string {
	if alias != "" {
		// The alias is taken VERBATIM. It reaches here already normalized by
		// the parse capture — unquoted folded UPPER, quoted kept as authored —
		// so a second fold can only destroy the quoted case, and `AS "x"` then
		// names the slot X, which is a name no reference to it can spell.
		return alias
	}
	return ProjectionColumnName(v)
}

// ProjectionSlotName is the name a projection's frozen output schema gives a
// slot BEFORE deduplication — the alias when the item carries one, the display
// name (qualifier stripped) for a column reference, and OutputColumnName's
// rendering for everything else. It is the rule exactProjectionForLogicalProject
// freezes with, and the rule a consumer must re-derive the natural schema by
// when it asks whether a frozen name is that schema's own deduplication
// suffix or an external rename. Two copies of
// the rule have disagreed before: the natural schema was once re-derived by
// OutputColumnName alone, which names a nested reference by its dotted path
// (`N.SK`) where the freeze names it `SK`, so `SELECT sk, n.sk` read the
// frozen `SK_2` as a rename and published the suffix as a label.
func ProjectionSlotName(v Value, alias string) string {
	name := OutputColumnName(v, alias)
	if alias == "" {
		if _, isReference := AsFieldValue(v); isReference {
			name = DisplayColumnName(v, "")
		}
	}
	return name
}

// DisplayColumnName is the USER-VISIBLE label for a projected column: the
// alias when the column carries one, else its own name with the QUALIFIER
// removed — Java's Identifier.withoutQualifier, applied by the top-level
// clearQualifier (Identifier.java:101-106). `SELECT n.sk` is column SK.
//
// This is deliberately NOT OutputColumnName. The qualifier belongs in the
// internal slot key, where it is what keeps two legs' same-named columns
// apart; it does not belong in anything a user names the column by. Wherever a
// projection's name CROSSES into SQL — a result-set label, a CTE's column list
// — the display form is the authority, and disagreeing about that is how one
// recursive CTE came to declare its column N.SK while every reference to it
// resolved SK.
//
// The leaf is taken from the RESOLVED ACCESSORS, never by splitting the
// rendered name: a column may legally be named with a dot in it (`"A.ID"`), and
// a last-dot split would tear that name in half.
func DisplayColumnName(v Value, alias string) string {
	if alias != "" {
		return alias
	}
	if field, ok := v.(*fieldValue); ok && field.Resolved != nil &&
		len(field.Resolved.Accessors) > 0 {
		leaf := field.Resolved.Accessors[len(field.Resolved.Accessors)-1].Field
		if leaf != "" {
			// VERBATIM. The accessor's Field is the name the referenced column
			// declares; folding it here published a derived table's column
			// under a spelling its own source does not have, which is a
			// disagreement between the scope and the plan about one row —
			// reported at runtime as `edge lookup D: read as RECORD(id,k),
			// declared RECORD(ID,K)` on valid SQL.
			return leaf
		}
	}
	return ProjectionColumnName(v)
}

// ProjectionOutputIdentityKey returns an opaque, boundary-safe discriminator
// for the parts of a projection's executor-visible output name that semantic
// Value identity does not already preserve.
//
// A non-empty alias is the entire output-name authority, normalized exactly as
// OutputColumnName normalizes it. Without an alias, the Value's tree shape,
// operators, literals, and correlation structure already participate in
// semantic identity; the missing discriminator is every FieldValue's rendered
// display path. In particular, baked FieldValues compare by ordinal path alone,
// while ProjectionColumnName and ExplainValue still render their Field text
// (and a multi-accessor Explain renders every resolvedAccessor.Field). Walking
// all nested FieldValues therefore distinguishes both A#0 from B#0 and
// arithmetic expressions containing those reads.
//
// CorrelationIdentifier spellings are deliberately excluded. They are
// alpha-renamable planner binders, not SQL output aliases:
// SemanticEqualsUnderAliasMap equates their Values through an AliasMap and
// SemanticHashCode is alias-invariant so hash-first memo lookup can find those
// equal expressions. A stable SQL-visible projection name is carried by an
// explicit projection alias or by FieldValue display paths, both folded here.
func ProjectionOutputIdentityKey(v Value, alias string) string {
	names := make([]string, 0, 1)
	category := byte(0) // Value-derived output name.
	if alias != "" {
		category = 1 // Explicit alias overrides the entire derived name.
		names = append(names, OutputColumnName(v, alias))
	} else {
		WalkValue(v, func(node Value) bool {
			if field, ok := node.(*fieldValue); ok {
				if field.Resolved != nil && len(field.Resolved.Accessors) > 1 {
					for _, accessor := range field.Resolved.Accessors {
						names = append(names, accessor.Field)
					}
				} else {
					names = append(names, field.Field)
				}
			}
			return true
		})
	}

	// The category byte keeps an explicit alias "X" distinct from an unaliased
	// computed expression whose only nested FieldValue is also "X": their name
	// lists match, but their emitted names are X vs the computed rendering.
	encoded := []byte{category}
	encoded = binary.AppendUvarint(encoded, uint64(len(names)))
	for _, name := range names {
		encoded = binary.AppendUvarint(encoded, uint64(len(name)))
		encoded = append(encoded, name...)
	}
	return string(encoded)
}

// ColumnNameValue renders v exactly like ExplainValue but WITHOUT the baked
// `#<ordinal>` accessor discriminators — the NAME-derivation rendering. Every
// place that derives an OUTPUT COLUMN NAME from a Value (aggregate result
// columns, group-key output columns, sort-key field refs, projection column
// defs) must use this form, never ExplainValue: a reference's column NAME
// must not change when the reference is bound to its ordinal at plan time,
// or the naming lockstep between the layers that render the
// name from DIFFERENT instances of the same reference (one baked, one lazy)
// silently breaks. ExplainValue keeps the ordinal discriminators for
// EXPLAIN/debug output, where collapsing two different reads is itself a bug.
func ColumnNameValue(v Value) string {
	// The tagged current correlation is the private owner of a physical row,
	// not a user-visible qualifier. Exact ordinal integration roots provider
	// keys on that carrier so they remain evaluable, but carrying `_current`
	// into a derived column name would turn SORT_KEY into
	// `_current.SORT_KEY`. Suppress only the tagged identifier here; an ordinary
	// user alias whose text is `_current` has a different correlation kind and
	// remains visible.
	return explainValueOrdinalsWithAliases(
		v,
		false,
		map[CorrelationIdentifier]string{CurrentCorrelation(): ""},
	)
}

// CanBridgeOrderingFieldValues reports whether two non-structurally-equal
// ordering Values may safely be reconciled by their ordinal-free column name.
//
// The bridge is deliberately narrow. SQL requested orderings are often
// plan-time-baked (COL#ordinal), while candidate orderings are rebuilt as lazy
// flat fields (COL); those two representations need to meet. Two baked fields
// never meet through this helper: different ordinals are different reads, even
// when their display names match. Childful/nested paths are also excluded
// because a leaf name does not identify their source slot.
//
// Callers must test structural equality first. This helper handles only the
// representation bridge, including the harmless case-only difference between
// two lazy flat field names.
func CanBridgeOrderingFieldValues(left, right Value) bool {
	leftField, leftOK := left.(*fieldValue)
	rightField, rightOK := right.(*fieldValue)
	if !leftOK || !rightOK ||
		leftField.Child != nil || rightField.Child != nil {
		return false
	}
	if leftField.Resolved != nil && rightField.Resolved != nil {
		return false
	}
	if leftField.Resolved != nil && len(leftField.Resolved.Accessors) != 1 {
		return false
	}
	if rightField.Resolved != nil && len(rightField.Resolved.Accessors) != 1 {
		return false
	}
	leftName := ColumnNameValue(left)
	rightName := ColumnNameValue(right)
	answer := leftName != "" && unicode15.EqualFold(leftName, rightName)
	// Census: this is the ANSWERING comparison a flat-dotted name can reach.
	if h := Census(); h != nil {
		h.OrderingBridgeDotted(leftName, rightName, answer)
	}
	return answer
}
