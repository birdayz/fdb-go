// Portions derived from FoundationDB Record Layer (FieldValue.java,
// CastValue.java, ArithmeticValue.java, PromoteValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2024 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package values

import (
	"fmt"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// fieldValue references a column by name on a base value. In the full
// Java model, FieldValue always has a child value (typically a
// QuantifiedObjectValue correlated to a quantifier) and a FieldPath
// (multi-step for nested access). In Go, Child is optional for backward
// compatibility: nil Child = leaf field reference (flat model used by
// existing code).
//
// With Child set, FieldValue participates in correlation tracking:
// GetCorrelatedToOfValue walks into Children() and discovers the
// child's correlation. This is essential for push-through rules that
// need to know whether a value is correlated to a specific quantifier.
//
// Field-name contract: callers constructing FieldValue via the SQL
// resolver (expr.ResolveIdentifier) receive the case-folded (upper-
// case) form, matching Identifier.Name(). Downstream row producers
// MUST normalise their map keys to the same form.
type fieldValue struct {
	Field string
	Typ   Type
	Child Value // base value (nil = legacy flat field reference)

	// Resolved is the baked-ordinal path — Java's construction-time
	// FieldPath resolution, where the accessor IS an ordinal and runtime access
	// is positional: resolveOrdinal returns the accessor's ordinal directly, so
	// a positional-row read is row.Get(ordinal) — position-preserving by
	// construction, and therefore sound under DUPLICATE output names, which no
	// name-based resolution can address at all: a by-name lookup DECLINES on an
	// ambiguous name (RecordType.FieldIndexUnique) and a name-keyed map collapses
	// the duplicates. Field is a DISPLAY name for diagnostics and Explain.
	//
	// Every RUNTIME-evaluated FieldValue is BAKED (Resolved non-nil): the
	// runtime name-resolution fallback is deleted, so a LAZY node (nil) that
	// reaches evaluation fails loud (OrdinalResolutionError). Lazy nodes
	// survive only as PLAN-TIME artifacts that are never evaluated against a
	// row — match-candidate columns, ordering-hint name carriers (compared by
	// name, never evaluated), and transient resolver/translator trees that the
	// bake walks (bakeFlatRefsAgainstColumns, bakeGroupByOutputRefs,
	// pullUpSortKeyValue, the seed constructions) bind before the plan
	// finalizes.
	//
	// Two bake KINDS (see FieldPath.FrontierPinned for why the distinction is
	// load-bearing):
	//   - MACHINERY-OWNED (FrontierPinned): built by the join/gather seed
	//     machinery over a typed leg QOV (newFieldValueOfOrdinal) or fused by
	//     the rebase walks; the ordinal is FINAL for the executor's assembled
	//     row / leg window.
	//   - SOURCE-RELATIVE (unpinned single-accessor): the resolver's
	//     construction bind against the reference's OWN source's declared
	//     column order; translator walks rebase it onto composed frontiers,
	//     and at runtime it reads through its leg's window.
	//
	// Identity (Java's FieldValue identity contract): BAKED nodes compare by
	// per-element ORDINAL
	// list equality (FieldPath.Equals); baked vs lazy is UNEQUAL (worst case a
	// missed dedup, never a conflation); lazy vs lazy is name-only.
	// FrontierPinned is EXCLUDED from identity/hash/Explain (an evaluation-
	// contract marker, not a value distinction — like Java excluding name/type
	// from resolvedAccessor equality). Every FieldValue copy/rebuild site MUST
	// preserve Resolved — dropping it silently degrades a baked node to lazy,
	// which is loud at evaluation but conflates duplicate same-named columns
	// in plan-time matching.
	//
	// Field is DISPLAY ONLY, and it names the LAST accessor. Java's fused
	// FieldValue has no root-name accessor at all — the one single-name question
	// askable of it is getLastFieldName (FieldValue.java:134-135 → FieldPath's
	// at :463-466, `getOptionalFieldNames().get(size()-1)`) — so the leaf is the
	// only answer with a spec behind it, and every mint of the fused shape now
	// gives it: the planner's rewrite machinery (compose, the rebase/withChildren
	// fuse arms, select-merge, match-info merge, index expansion, unnest, the
	// left-outer wrappers) and the SQL resolver's fuseNestedAccessors alike. A
	// resolver-produced `n.sk` is fieldValue{Field:"SK", Accessors:[N,SK]}.
	//
	// It was NOT always so. fuseNestedAccessors copied the root node whole and
	// left Field naming the struct ROOT, so `Field` answered differently
	// depending on which mint made the value — which is why nothing downstream
	// may read Field as the column's IDENTITY even now that the two agree.
	// Identity is the resolved path (AccessorNamePath / FieldPath.Equals); Field
	// is a label. Reading it as identity is what collapsed two ORDER BY keys of
	// one struct root (RFC-227), and a value whose Field disagrees with its last
	// accessor is still expressible — nothing validates it at construction, so
	// the naming authorities stay path-based by design rather than by luck.
	Resolved *fieldPath

	// rootType and resultType are exact immutable snapshots populated by the
	// RFC-232 resolver.  They deliberately coexist with the legacy-private
	// fields while the package's internal consumers are migrated; admission via
	// AsFieldValue requires both snapshots and therefore cannot recognize an
	// incompletely initialized node.
	rootType   *exactType
	resultType *exactType
}

func (f *fieldValue) Children() []Value {
	if f.Child == nil {
		return []Value{}
	}
	return []Value{f.Child}
}

func (f *fieldValue) Name() string { return "field" }

// Type returns the field's rich Type. FieldValue stores
// the column type as-is; callers that know NOT NULL information
// from the catalog set Typ to the non-nullable form.
func (f *fieldValue) Type() Type {
	if f != nil && f.resultType != nil {
		return f.resultType.thawShared()
	}
	if f.Typ == nil {
		return UnknownType
	}
	return f.Typ
}

// OrdinalRow is the ordinal-model runtime row FieldValue.Evaluate
// reads. It is satisfied structurally by executor.PositionalRow, which lives
// in a higher layer — the interface here avoids the import cycle.
//
// Get(ordinal) is the ONLY read: every FieldValue carries a plan-time-baked
// ordinal (Resolved) and reads its slot positionally — Java's
// MessageHelpers.getFieldValueForFieldOrdinals. A miss is a loud error (never
// a silent NULL): column existence is validated at plan time (42703), so a
// runtime miss is a malformed plan. There is no name-keyed read arm — Java's
// runtime never sees a column name (FieldValue.java:164-169).
type OrdinalRow interface {
	Get(ordinal int) (any, bool)
}

// ordinalRowNames extracts the row type's column names for diagnostics, when
// the OrdinalRow implementation exposes them (executor.PositionalRow does).
func ordinalRowNames(row OrdinalRow) []string {
	if tn, ok := row.(interface{ TypeNames() []string }); ok {
		return tn.TypeNames()
	}
	return nil
}

// rowIsMultiLeg reports whether an ordinal row is a MULTI-LEG composed row (a
// merged concat / clustered box row) — consulted via an optional interface the
// executor's PositionalRow/spanAwareRow implement. A multi-leg row cannot
// serve a SOURCE-RELATIVE baked ordinal (the ordinal addresses one leg's own
// window); the correlated fall-through arms go LOUD instead of reading a
// foreign slot (correct-or-loud).
func rowIsMultiLeg(row OrdinalRow) bool {
	ml, ok := row.(interface{ MultiLeg() bool })
	return ok && ml.MultiLeg()
}

// evaluateOrdinal reads f's column from an ordinal-model runtime row: the
// plan-time-baked ordinal (resolveOrdinal) reads its slot positionally — NO
// name resolution of any kind. A miss is loud. For a multi-accessor
// baked path the root read yields the NESTED record, and the remaining
// accessors descend into it (descendResolvedPath).
func (f *fieldValue) evaluateOrdinal(row OrdinalRow) (any, error) {
	if ord, ok := f.resolveOrdinal(); ok {
		if v, inRange := row.Get(ord); inRange {
			return f.descendResolvedPath(v)
		}
		return nil, &OrdinalResolutionError{Field: f.Field, Ordinal: ord, Available: ordinalRowNames(row)}
	}
	// There is NO runtime name-resolution fallback.
	// Every column reference must bind its ordinal at plan time; an
	// UNBAKED reference has no stable ordinal and fails LOUD here (correct-or-loud —
	// never a silent name read that could serve the wrong slot).
	return nil, &OrdinalResolutionError{Field: f.Field, Ordinal: -1, Available: ordinalRowNames(row)}
}

// evaluateDatumBinding resolves a correlation bound to a DATUM rather than an
// OrdinalRow. The leg adapter unwraps a bare-scalar `_0` carrier to its datum
// (executor.isBareScalarRow), so the binding has ALREADY consumed the accessor
// that would have addressed slot 0: the bound value IS the root read, and the
// path's REMAINDER is what is left to apply.
//
// Returning the datum whole dropped that remainder. That is invisible to every
// single-accessor reference — for which the remainder is empty — and so went
// unseen until a DESCENT hit it: a struct-element unnest (`orders.items AS i`)
// binds its element as one raw proto message, and `i.sku` is the two-accessor
// path `/I/SKU`, so the WHOLE element was served where the member was asked
// for. In a predicate comparing to a string that is never equal, which turned a
// wrong read into `WHERE i.sku = 'x'` returning ZERO rows.
//
// descendResolvedPath is the same helper evaluateOrdinal applies after its own
// root read, and it is a no-op on a remainder-free path — so this restores the
// invariant that a binding is always read THROUGH the path, rather than adding
// a case. Java expresses the same thing without a separate arm at all:
// QuantifiedObjectValue hands over the whole bound object
// (QuantifiedObjectValue.java:82-95) and FieldValue applies the entire
// remaining ordinal path to it (FieldValue.java:164-175 →
// MessageHelpers.java:93-106).
//
// A nil binding is the null leg (outer-join no-match) — NULL, not loud. A
// FrontierPinned node bound to a non-ordinal value is a frontier-contract
// violation.
//
// An UNBAKED node (no Resolved path) reads the datum WHOLE, and deliberately so.
// It is tempting to make that loud on the grounds that a node with no remainder
// cannot say which member it wanted — but the whole-datum read is a LIVE and
// CORRECT convention, not an oversight: the sort-key leg fallback mints an
// unbaked `newFieldValue(qov, col, …)` when a leg's layout is not derivable
// (cascades_translator.go), and for a leg bound to a datum the whole datum is
// exactly the right answer. Going loud would break that read. What actually
// keeps a MEMBER reference out of this arm is that a member reference is baked —
// it arrives carrying the path whose remainder is applied below. The
// pinned/unpinned asymmetry is pinned by
// TestFieldValue_UnpinnedNonOrdinalBinding_IsSilent, which exists so that a
// change to this arm is a deliberate red->green edit rather than silent drift.
func (f *fieldValue) evaluateDatumBinding(bound any) (any, error) {
	if bound == nil {
		return nil, nil
	}
	if err := f.frontierContractGuard(); err != nil {
		return nil, err
	}
	return f.descendResolvedPath(bound)
}

// frontierContractGuard enforces the FRONTIER CONTRACT for a
// FrontierPinned baked node: the executor guarantees a positional row, so a
// non-nil context that is NOT a positional/ordinal row is a planner/executor
// bug — reported as a loud *BakedNameContextError rather than a silent NULL that
// would hide it. An unpinned node (and a nil context — the
// appendNullLeg / nil-binding NULL) returns nil (no
// violation). The pinned-node "never silently NULL off the positional
// frontier" invariant lives here, at the non-positional tail of Evaluate /
// evaluateCorrelated.
func (f *fieldValue) frontierContractGuard() error {
	if f.Resolved == nil || !f.Resolved.FrontierPinned {
		return nil
	}
	return &BakedNameContextError{Field: f.Field, Ordinal: f.Resolved.Root().Ordinal}
}

// descendResolvedPath applies a baked path's accessors BEYOND the root to the
// root read's result — Java resolves the whole FieldPath against nested
// Message fields by ordinal (FieldValue.java fieldOrdinals doc); Go's nested
// records surface as a proto.Message or a name-keyed record map, so a nested
// step reads by the accessor's per-step name there (exactly what the chained
// lazy nodes the compose rule fuses did: child evaluates to the record, the
// outer node reads its Field on it) and by ordinal on a positional nested
// row. NULL propagates (a nil nested record yields NULL, matching the
// chained-lazy nil-context arm); an unreadable non-nil nested value is loud
// for a pinned path (a quiet NULL would hide a frontier bug) and NULL for an
// unpinned one (the lazy tail's historical behavior).
func (f *fieldValue) descendResolvedPath(rootVal any) (any, error) {
	// <= 1 (not == 1): a hand-built zero-accessor path violates the type
	// invariant, but a slice-bounds panic in the eval hot path is the wrong
	// place to report it.
	if f.Resolved == nil || len(f.Resolved.Accessors) <= 1 {
		return rootVal, nil
	}
	cur := rootVal
	for _, acc := range f.Resolved.Accessors[1:] {
		if cur == nil {
			return nil, nil
		}
		// No live path flows a name-keyed record map into a fused path's
		// nested step: nested records surface as a proto.Message (the record
		// layer's verbatim struct column, name-addressed like Java's
		// MessageHelpers.getFieldOnMessage) or a positional row (ordinal). A
		// map nested value takes the default arm: loud for a pinned path,
		// NULL for an unpinned one — never a silent name read.
		switch rec := cur.(type) {
		case OrdinalRow:
			v, inRange := rec.Get(acc.Ordinal)
			if !inRange {
				return nil, &OrdinalResolutionError{Field: acc.Field, Ordinal: acc.Ordinal, Available: ordinalRowNames(rec)}
			}
			cur = v
		case proto.Message:
			// A STRUCT column materializes as its raw proto message (the
			// executor's row layer flows nested records verbatim). Go descends it
			// by field NAME. That is the DIVERGENCE this step carries on the
			// `.Field` ratchet (RFC-197's `boundary` bucket).
			//
			// Java descends by ORDINAL. FieldValue.eval calls
			// MessageHelpers.getFieldValueForFieldOrdinals (FieldValue.java:169),
			// which reaches the descriptor through
			// findFieldDescriptorOnMessageByOrdinal — a bounds check and
			// `getFields().get(ordinal)` (MessageHelpers.java:170-175), throwing
			// InvalidExpressionException out of range rather than missing quietly.
			// The NAME is consumed exactly ONCE, at construction: resolveFieldPath
			// maps it through recordType.getFieldNameToOrdinalMap() and raises
			// RECORD_DOES_NOT_CONTAIN_FIELD when it is absent, storing
			// resolvedAccessor.of(field, ordinal) (FieldValue.java:272-300 —
			// the name branch is :283-290, the store :297). The
			// name-taking overloads (getFieldOnMessage(msg, String)) exist in
			// MessageHelpers but FieldValue.eval is not a caller.
			//
			// So this is RFC-197's own thesis, in the reference implementation, at
			// precisely the boundary Go still asks the name — which is why the two
			// debt entries on protoFieldByName's spelling attempts retire together
			// on ONE fix (resolve the nested path to field numbers at the
			// boundary), and why "it may well be correct" no longer holds.
			// Deliberately NOT converted here, and the reason is stronger than an
			// unaudited maybe: on the producers that actually reach this arm the
			// Ordinal is KNOWN NOT to be the descriptor's declaration index.
			// unnest_seed.go and unnest_gather.go mint their struct-descent
			// suffixes as `resolvedAccessor{Field: ..., Ordinal: -1}` on the
			// stated grounds that the ordinal is never consulted here, so an
			// ordinal descent would index at -1; and expr.fuseNestedAccessors
			// copies a position in the SQL struct type's declared field list,
			// which equals the emitted descriptor's declaration index only by
			// convention. Converting the read before the producers is a silent
			// wrong-column read. Pinned by
			// TestFieldValue_DescendProtoMessage_MustNotConsultTheOrdinal, which
			// is what must be updated when the producers become ordinal-true —
			// that edit is the signal these two debt entries are retirable.
			//
			// An unset singular field is NULL (ProtoFieldReadsValue), a
			// declared default included.
			v, found := protoFieldByName(rec.ProtoReflect(), acc.Field)
			if !found {
				if f.Resolved.FrontierPinned {
					return nil, &OrdinalResolutionError{Field: acc.Field, Ordinal: acc.Ordinal}
				}
				return nil, nil
			}
			cur = v
		default:
			if f.Resolved.FrontierPinned {
				return nil, &OrdinalResolutionError{Field: acc.Field, Ordinal: acc.Ordinal}
			}
			return nil, nil
		}
	}
	return cur, nil
}

func (f *fieldValue) Evaluate(evalCtx any) (any, error) {
	if isAdmittedFieldValue(f) {
		return f.evaluateResolved(evalCtx)
	}
	if f.Child != nil {
		if qov, isQOV := f.Child.(*quantifiedObjectValue); isQOV {
			return f.evaluateCorrelated(qov, evalCtx)
		}
		cv, err := f.Child.Evaluate(evalCtx)
		if err != nil {
			return nil, err
		}
		evalCtx = cv
	}
	if evalCtx == nil {
		return nil, nil
	}
	// The ordinal-model row is the ONLY runtime row — resolve by
	// ordinal, loud on a miss.
	if row, ok := evalCtx.(OrdinalRow); ok {
		return f.evaluateOrdinal(row)
	}
	if rc, ok := evalCtx.(*RowEvalContext); ok {
		if rc.Positional != nil {
			return f.evaluateOrdinal(rc.Positional)
		}
	}
	// A protobuf MESSAGE context is a STRUCT value being descended — the
	// grouping path's primitive leaf accessors
	// (PrimitiveAccessorsForType) chain FieldValue over a struct-typed
	// child whose row value is the raw message. Java's FieldValue.eval
	// resolves exactly this via MessageHelpers.getFieldOnMessage; Go's
	// twin is protoFieldByName, the same struct descent the executor's
	// record→row layer uses (upper/lower name folding included). An
	// ABSENT field is SQL NULL (presence check inside); a field name the
	// descriptor lacks falls through to the loud tail — that is a
	// planner bug, not data.
	if pm, ok := evalCtx.(interface{ ProtoReflect() protoreflect.Message }); ok {
		if v, found := protoFieldByName(pm.ProtoReflect(), f.Field); found {
			return v, nil
		}
	} else if m, ok := evalCtx.(protoreflect.Message); ok {
		if v, found := protoFieldByName(m, f.Field); found {
			return v, nil
		}
	}
	// Unrecognized NON-NIL context: nothing resolved. Production flows an
	// OrdinalRow / *RowEvalContext(+Positional) / CorrelationBinder /
	// proto message (struct descent) / nil — reaching
	// here is a planner/executor bug, LOUD for pinned and unpinned alike;
	// a silent NULL would hide it. (A nil context is the
	// appendNullLeg NULL, handled above.)
	return nil, &UnboundEvalContextError{Field: f.Field, CtxType: fmt.Sprintf("%T", evalCtx)}
}

func (f *fieldValue) evaluateCorrelated(qov *quantifiedObjectValue, evalCtx any) (any, error) {
	// nil context = NULL for baked and lazy alike — the
	// appendNullLeg / nil-binding NULL, mirroring
	// Evaluate's own nil arm. The loud tail guard below is only for
	// unrecognized NON-nil contexts.
	if evalCtx == nil {
		return nil, nil
	}
	// The ordinal-model row is the ONLY runtime row — resolve by
	// ordinal, loud on a miss.
	switch ctx := evalCtx.(type) {
	case OrdinalRow:
		// A bare ordinal-model row IS the single non-join frontier
		// quantifier's row — a correlated reference to that quantifier
		// resolves by ordinal against it, loud on a miss. An UNPINNED
		// leg-relative baked reference over a MULTI-LEG row is the one
		// exception: its ROOT ordinal addresses its source's own window, which
		// this row is not — reading it here would silently serve another leg's
		// slot (correct-or-loud). Keyed on the ROOT's leg-relativity, not the
		// accessor count, so a FUSED (multi-accessor) unpinned twin of the same
		// reference goes loud too rather than reading+descending a foreign slot.
		if f.RootIsLegRelativeUnpinned() && rowIsMultiLeg(ctx) {
			return nil, &UnboundEvalContextError{Field: f.Field, Correlation: qov.correlation.Name(), CtxType: "OrdinalRow (multi-leg row cannot serve a source-relative ordinal)"}
		}
		return f.evaluateOrdinal(ctx)
	case *RowEvalContext:
		if ctx.Correlations != nil {
			if bound, ok := ctx.Correlations.GetCorrelationBinding(qov.correlation); ok {
				// A quantifier bound to an ordinal-model row resolves by
				// ordinal; anything else is a DATUM binding (see
				// evaluateDatumBinding).
				if row, ok := bound.(OrdinalRow); ok {
					return f.evaluateOrdinal(row)
				}
				return f.evaluateDatumBinding(bound)
			}
		}
		// No explicit correlation binding matched, so the reference is to
		// the frontier quantifier itself — resolve by ordinal against the
		// authoritative positional row, loud on a miss. An UNPINNED
		// leg-relative baked reference over a MULTI-LEG row must NOT fall
		// through: its ROOT ordinal addresses its source's own window and the
		// leg binder above already declined the correlation — a whole-row read
		// would silently serve another leg's slot (correct-or-loud). Keyed on
		// the ROOT's leg-relativity, not the accessor count, so a FUSED
		// (multi-accessor) unpinned twin goes loud too.
		if ctx.Positional != nil {
			if f.RootIsLegRelativeUnpinned() && rowIsMultiLeg(ctx.Positional) {
				return nil, &UnboundEvalContextError{Field: f.Field, Correlation: qov.correlation.Name(), CtxType: "*RowEvalContext (multi-leg row cannot serve a source-relative ordinal)"}
			}
			return f.evaluateOrdinal(ctx.Positional)
		}
		// Nothing matched and no frontier row supplied: a dangling correlation.
		// Loud for pinned and unpinned alike — never a silent NULL.
		return nil, &UnboundEvalContextError{Field: f.Field, Correlation: qov.correlation.Name(), CtxType: "*RowEvalContext (correlation unbound, no positional)"}
	case CorrelationBinder:
		if bound, ok := ctx.GetCorrelationBinding(qov.correlation); ok {
			if row, ok := bound.(OrdinalRow); ok {
				return f.evaluateOrdinal(row)
			}
			return f.evaluateDatumBinding(bound)
		}
		// Correlation unbound in this binder: a dangling reference. Loud.
		return nil, &UnboundEvalContextError{Field: f.Field, Correlation: qov.correlation.Name(), CtxType: fmt.Sprintf("%T (unbound)", ctx)}
	}
	// Unrecognized NON-NIL context (no ordinal row supplied): nothing resolved.
	// Loud for pinned and unpinned alike, mirroring Evaluate's
	// own tail; a silent NULL would hide a planner/executor bug.
	return nil, &UnboundEvalContextError{Field: f.Field, Correlation: qov.correlation.Name(), CtxType: fmt.Sprintf("%T", evalCtx)}
}

// resolveOrdinal returns the baked path's root ordinal, or (0, false) when
// there is no resolved path. It never derives an ordinal from a runtime name:
// evaluateOrdinal treats an unresolved reference as an error.
func (f *fieldValue) resolveOrdinal() (int, bool) {
	// A BAKED node's position was resolved at construction
	// (newFieldValueOfOrdinal / newFieldValueWithResolvedOrdinal) — it is
	// authoritative and returned before any lazy child-type derivation:
	// positional by construction, duplicate-name-proof. The display name is
	// diagnostics-only. For a multi-accessor
	// path this is the ROOT ordinal (the slot the root read context resolves;
	// evaluateOrdinal descends the remaining accessors).
	if f.Resolved != nil {
		return f.Resolved.Root().Ordinal, true
	}
	if f.Child == nil {
		return 0, false
	}
	if _, ok := f.Child.Type().(*RecordType); !ok {
		return 0, false
	}
	// There is NO runtime name-derive fallback (no by-name lookup against rt here). A
	// FieldValue with a typed child but no baked Resolved ordinal is an
	// UNBAKED site: its ordinal must be bound at plan time. Return false so
	// evaluateOrdinal fails LOUD rather than re-deriving the ordinal by name at
	// runtime (Java binds every FieldPath ordinal at plan time; runtime never sees
	// a name — FieldValue.java:164-169).
	return 0, false
}

// SourceRelativeBaked reports whether f carries a SINGLE-accessor UNPINNED
// baked path — the construction-time bind against the
// reference's OWN source row (the resolver's declared-column-order ordinal).
// Such a node is ordinal-bound but NOT yet rebased onto any composed frontier
// (join box seed, gathered seed, merged concat, group-by output): the
// translator's rebase/collection walks over composed rows MUST rebind it
// through the walk's own authority (and count it as a leg reference), whereas
// a FrontierPinned (machinery-owned) path is final.
//
// A multi-accessor path is not necessarily final: machinery ownership is the
// frontier pin alone, independent of arity. An
// UNPINNED multi-accessor path (a user-written nested descent, minted as one
// node with a leg-relative root) still addresses its own source row and still
// has to be rebound — but this predicate answers false for it, so a walk that
// selects candidates with SourceRelativeBaked SKIPS it. That is not a
// conservative decline; it is a silent miss, and it shipped as one: an element
// MEMBER reference was skipped, mis-resolved over the composed row, and EXISTS
// dropped every row without an error. Use RootIsLegRelativeUnpinned to ask "is
// this still leg-relative", which is the question every rebase/collection walk
// actually has; use this predicate only where SINGLE-accessor is genuinely the
// requirement. At
// runtime it reads through its source's leg window (legWindowBinder). This is
// the source-vs-machinery half of the Go two-level-lowering bridge Java has no
// analog for (see FieldPath.FrontierPinned).
func (f *fieldValue) SourceRelativeBaked() bool {
	return f.Resolved != nil && !f.Resolved.FrontierPinned && len(f.Resolved.Accessors) == 1
}

// RootIsLegRelativeUnpinned reports whether f's baked path still carries a
// LEG-RELATIVE (source-relative, machinery-UNowned) ROOT ordinal — an UNPINNED
// bake, REGARDLESS of accessor count. The root ordinal addresses the
// reference's OWN source window, so it is NOT yet valid against a composed
// frontier (a MULTI-LEG merged row, or a leg-concatenation seed RC): it must be
// rebased by the reference's leg, and until then a MULTI-LEG merged row cannot
// serve it without a leg binding (its slot N is a foreign leg's).
//
// DELIBERATELY broader than SourceRelativeBaked, which additionally requires a
// SINGLE accessor. A FUSED unpinned path (composeFieldOverField / the
// withChildren rebuild-fuse — WithSuffix inherits the inner node's unpinned
// root) keeps a leg-relative ROOT yet has len(Accessors)>1, so SourceRelativeBaked
// misses it. Two consequences the narrow predicate got WRONG:
//   - EVAL (the multi-leg fall-through guards): the guard would read a foreign
//     leg's root slot and descend into it (silently NULL on
//     descendResolvedPath's unpinned default arm, or a wrong nested value).
//     Keying on the ROOT's leg-relativity makes the fused twin go LOUD too,
//     preserving the property Java gets structurally (FieldValue.eval resolves
//     the ordinal against the CHILD's own flowed Message, never a
//     differently-composed row).
//   - PLAN-TIME leg-concat collapse (values.Replace / the select-merge box
//     collapse): the fused node kept its RAW leg-relative root and fused its
//     suffix onto the WRONG leg's seed field for any non-first leg. Keying the
//     LegAwareRootOrdinal rebase on this predicate lands the fuse on the
//     reference's OWN leg.
//
// Kept DISTINCT from SourceRelativeBaked so the OTHER plan-time single-accessor
// sites (which legitimately want the narrower shape) are untouched; only the
// two guards and the two proven-buggy leg-concat collapse sites use this.
func (f *fieldValue) RootIsLegRelativeUnpinned() bool {
	return f.Resolved != nil && !f.Resolved.FrontierPinned
}

// OrdinalIn is the FieldValue-level fail-closed domain accessor — see
// FieldPath.OrdinalIn. A LAZY node (Resolved == nil) has no ordinal and fails
// closed here; it never falls back to the display name.
func (f *fieldValue) OrdinalIn(frontier OrdinalDomain) (int, bool) {
	if f == nil {
		return 0, false
	}
	return f.Resolved.OrdinalIn(frontier)
}
