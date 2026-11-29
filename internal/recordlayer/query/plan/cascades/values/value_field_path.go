// Portions derived from FoundationDB Record Layer (FieldValue.java,
// CastValue.java, ArithmeticValue.java, PromoteValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2024 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package values

import (
	"fmt"
	"strconv"
	"strings"

	"fdb.dev/internal/unicode15"
)

// resolvedAccessor is the construction-time-resolved accessor a BAKED
// FieldValue carries — Java's FieldValue.resolvedAccessor (FieldValue.java:~630),
// whose equals/hashCode are ordinal-only.
//
// IMMUTABLE after construction: FieldValue copy sites deliberately SHARE the
// pointer (withChildren, the pullup/pushdown passthrough copies). Any future
// change to the accessor must REPLACE it
// with a new value, never mutate in place, or every shared copy silently
// changes identity.
type resolvedAccessor struct {
	// Field is the PER-STEP display name (Java resolvedAccessor.getField();
	// "" = pure ordinal access, Java's null name). NOT part of the path's
	// identity — Java's element equality is ordinal-only
	// (FieldValue.java:675-689); the name survives only for nested-record
	// descent by per-step name (descendResolvedPath, into a proto.Message or a
	// nested record map) and Explain rendering.
	Field   string
	Ordinal int

	// fieldType is the exact type captured when this ordinal is resolved. It is
	// intentionally absent from accessor identity, but makes the read view and
	// runtime shape checks independent of mutable caller Type graphs.
	fieldType *exactType
}

// OrdinalDomain names the LAYOUT an ordinal indexes — the third element of
// column identity (RFC-197: identity is (correlation, domain, ordinal path)).
//
// The same ordinal under the same correlation can address two different
// layouts: a MACHINERY-OWNED bake's ordinal is final for the executor's
// assembled row / leg window, while a SOURCE-RELATIVE bake's ordinal indexes
// the reference's OWN source's declared column order (see
// FieldPath.FrontierPinned). Comparing ordinals across those two layouts is a
// type error that reads as authoritative, which is strictly worse than the
// name conflation this workstream exists to end. So an ordinal is only
// comparable against a STATED layout, and OrdinalIn is the only way to ask.
//
// The token identifies a layout STRUCTURALLY: the ordered list of the layout's
// column names. That is exactly the soundness condition for reusing an ordinal
// — position k of two layouts with the same ordered column list is the same
// slot — and it is derivable independently by the producer (which resolves a
// name against a declared column order) and by the consumer (which holds the
// descriptor-shaped row type). Two structurally identical layouts of different
// provenance are interchangeable FOR POSITIONAL PURPOSES; distinguishing which
// quantifier a reference belongs to is the CORRELATION element's job, checked
// separately by every caller.
//
// The zero value is UNKNOWN: a producer that cannot state which layout its
// ordinal indexes mints no token, and OrdinalIn fails closed on it. Unknown is
// therefore the safe default for every construction site that has not been
// taught its domain — a declined optimization, never a wrong slot.
type OrdinalDomain struct {
	// sig is the layout signature. Unexported so the token cannot be
	// hand-forged from a name at a call site: the only ways to obtain one are
	// the two derivations below, both of which take a whole layout.
	sig string
}

// IsKnown reports whether the token names a layout at all. An unknown token
// (the zero value) never satisfies OrdinalIn, on either side of the check.
func (d OrdinalDomain) IsKnown() bool { return d.sig != "" }

// String renders the token for diagnostics. Not an identity: use ==.
func (d OrdinalDomain) String() string {
	if !d.IsKnown() {
		return "domain(unknown)"
	}
	return "domain(" + d.sig + ")"
}

// OrdinalDomainOfColumnNames derives the token for a layout given as an ordered
// column-name list — the shape the translator's bakers resolve against.
//
// The encoding is length-prefixed so it is INJECTIVE: ["A","B"] and ["A|B"]
// (or ["AB"]) must not collide, or two different layouts would answer to one
// token and the check would be theatre. Names are upper-cased because every
// resolution path in the engine matches case-insensitively.
// An empty list yields the UNKNOWN token: a layout with no columns states
// nothing, and treating "" as a real domain would make every not-yet-taught
// producer's zero token match it.
func OrdinalDomainOfColumnNames(cols []string) OrdinalDomain {
	if len(cols) == 0 {
		return OrdinalDomain{}
	}
	var b strings.Builder
	b.WriteString(strconv.Itoa(len(cols)))
	for _, c := range cols {
		u := unicode15.ToUpperString(c)
		b.WriteByte(';')
		b.WriteString(strconv.Itoa(len(u)))
		b.WriteByte(':')
		b.WriteString(u)
	}
	return OrdinalDomain{sig: b.String()}
}

// OrdinalDomainOfQuantified is OrdinalDomainOfType for a quantifier's flowed
// row, taking the token off the value's own exact handle. The spelling through
// FlowedType() thaws a whole ordinary Type graph and then walks it to build a
// string the handle can already answer with; a foreign QOV view still goes the
// long way round.
func OrdinalDomainOfQuantified(qov QuantifiedObjectValue) OrdinalDomain {
	if exact, ok := exactTypeOfValue(qov); ok {
		return ordinalDomainOfExact(exact)
	}
	if qov == nil {
		return OrdinalDomain{}
	}
	return OrdinalDomainOfType(qov.FlowedType())
}

// ordinalDomainOfExact is OrdinalDomainOfType for an interned exact node, with
// the answer memoized on the node — see exactType.ordinalDomain.
func ordinalDomainOfExact(e *exactType) OrdinalDomain {
	if e == nil {
		return OrdinalDomain{}
	}
	if cached := e.ordinalDomain.Load(); cached != nil {
		return *cached
	}
	domain := OrdinalDomainOfType(e.thawShared())
	e.ordinalDomain.Store(&domain)
	return domain
}

// OrdinalDomainOfType derives the token for a layout given as a flowed record
// type — the shape match candidates, seeds and the executor hold. Anything but
// a *RecordType (UnknownType, a primitive, a multi-record-type index's
// degraded row type) has no single column order and yields the UNKNOWN token,
// so a caller that cannot name its layout fails closed by construction.
func OrdinalDomainOfType(t Type) OrdinalDomain {
	rt, ok := t.(*RecordType)
	if !ok || len(rt.Fields) == 0 {
		return OrdinalDomain{}
	}
	names := make([]string, len(rt.Fields))
	for i, f := range rt.Fields {
		names[i] = f.Name
	}
	return OrdinalDomainOfColumnNames(names)
}

// fieldPath is the multi-accessor path — Java's FieldValue.FieldPath
// (FieldValue.java:373): ONE FieldValue node holds a whole path, never chained
// nodes. IMMUTABLE after construction (replace-never-mutate):
// FieldValue copy sites share the pointer; WithSuffix
// returns a NEW path (Java :525-534). Single-accessor paths come from the
// resolver's construction binds and the seed machinery;
// multi-accessor paths are produced by the
// baked compose rule (fusing an inner path with an outer suffix).
// INVARIANT: a FieldPath carried by a FieldValue is NON-EMPTY — a zero-step
// path reads nothing and is not a meaningful accessor (Java's FieldPath.EMPTY
// exists only for prefix arithmetic Go doesn't port). Both constructors
// (newFieldPathOfSingle, WithSuffix) uphold it; Root()/Last() panic on a
// hand-built violation rather than tolerating it.
type fieldPath struct {
	Accessors []resolvedAccessor

	// Domain is the layout the ROOT accessor's ordinal indexes (RFC-197
	// step 0): for a FrontierPinned path the frontier the ordinal is FINAL
	// for, for an unpinned source-relative path the reference's OWN source.
	// Both readings are the same question — "which layout does this ordinal
	// address" — which is why one token and one check (OrdinalIn) serve both
	// bake kinds.
	//
	// Zero (unknown) when the constructing site could not state its layout.
	// That is a fail-closed default, not a gap to paper over at the consumer:
	// an ordinal whose domain is unknown is not comparable to anything.
	//
	// Lives ON THE PATH, once, beside FrontierPinned and for the same reason:
	// it governs the ROOT read context, and accessors beyond the first descend
	// nested records where the question does not arise.
	//
	// EXCLUDED from identity/hash/Explain exactly as FrontierPinned is — an
	// evaluation-contract marker, not a value distinction. Two references to
	// the same column that arrived through different producers must still
	// intern as one memo member.
	//
	// The preservation contract binds COPY, REBUILD and REBASE sites, and only
	// those: a rewrite that takes an existing reference and hands back "the
	// same column, moved" must carry the token across (the preserve-on-copy
	// contract Resolved itself imposes), because dropping it degrades a
	// domain-checkable node into one that fails closed — a lost optimization
	// rather than a wrong answer, but lost SILENTLY. WithChildren, RebaseValue,
	// WithSuffix and the pull-up walk are the enforced ones
	// (ordinal_domain_test.go's preservation cases fail if any of them stops
	// carrying it).
	//
	// PRODUCERS are under no such obligation, and most of them mint UNKNOWN
	// today. That is the designed default, not debt: a site that cannot name
	// the layout its ordinal indexes must say so, and OrdinalIn then declines
	// for it. Teaching a producer its domain is an improvement to be made
	// where the layout is genuinely in hand (newFieldValueOfOrdinal derives it
	// from the typed child it is given, which is the model); inventing one to
	// make the token non-zero would be the ordinal conflation this element
	// exists to prevent, wearing a proof's clothes.
	Domain OrdinalDomain

	// FrontierPinned marks a MACHINERY-OWNED bake: the node was built by the
	// join/gather seed machinery (newFieldValueOfOrdinal over a typed
	// leg QOV, or a rebase-walk fusion), its ordinal FINAL for the executor's
	// assembled row / leg window. Unpinned baked nodes are SOURCE-RELATIVE —
	// the resolver's bind against the reference's own source's declared
	// column order (see FieldValue.SourceRelativeBaked).
	//
	// The distinction is LOAD-BEARING: the seed-shape
	// probes (ordinalJoinSpansOf, IsOrdinalJoinRV, the leg-type harvesters)
	// key on the pin to tell a machinery-built leg-concat SEED from a user
	// projection of resolver-baked references over the same legs, and the
	// translator's rebase/collection walks must rebind source-relative nodes
	// through the composed frontier while leaving machinery-final nodes
	// untouched. Collapsing the two kinds requires rebinding EVERY reference
	// against its chosen physical layout at plan time (Java's
	// translateCorrelations model, where the planner rewrites correlations
	// structurally and no seed-vs-resolver provenance survives) — the
	// remaining architectural gap between Go's two-level join lowering and
	// Java's quantifier rewiring.
	//
	// The contract is a property of the VALUE, invariant under transformation
	// — pullup/pushdown passthrough copies strip Child but share this pointer,
	// so keying machinery-ownership on child presence would let a semantics-
	// preserving rewrite silently demote a node.
	// Lives ON THE PATH, once, not per-accessor: it governs the ROOT read
	// context; accessors beyond the first read nested records, where the bit
	// is meaningless (N copies of a one-meaning bit
	// desynchronize). EXCLUDED from identity/hash/Explain: an evaluation-
	// contract marker, not a value distinction.
	FrontierPinned bool
}

// OrdinalIn is the fail-closed domain accessor (RFC-197 step 0): it reports the
// ordinal this path reads IN the caller's stated layout, and answers ONLY when
// the path provably indexes THAT layout.
//
// It answers for a single-accessor path whose recorded domain IS the given
// frontier — for a FrontierPinned path that means the pin's frontier is the
// given one, for an unpinned path that its own source is. It FAILS CLOSED on
// everything else, and every arm below is a distinct way an ordinal comparison
// has been or could be wrong:
//
//   - a nil path (LAZY node): no ordinal exists to answer with.
//   - a multi-accessor (FUSED) path: its Root() ordinal addresses the OUTER
//     step, so answering with it drops the nested descent — `t.addr.city`
//     would read whatever slot ADDR occupies while claiming to be CITY.
//   - an unknown domain on either side: a producer that could not state its
//     layout, or a caller that cannot state its frontier. Neither can be
//     coerced into a comparison; there is nothing to check.
//   - a domain MISMATCH: the ordinal indexes a different layout. This is the
//     element revision 1 of RFC-197 omitted, and it is the whole reason the
//     domain is a parameter rather than a comment at the call site.
//   - a NEGATIVE ordinal: Java's resolvedAccessor asserts ordinal >= 0 at
//     construction (FieldValue.java:651), which is what makes its ordinal-only
//     equality safe. Go mints `Ordinal: -1` NAME-ONLY accessors at three
//     producer sites — unnest_seed.go, unnest_gather.go, and index_expansion.go
//     (its fan-out collection path, plus any step whose enclosing type is not a
//     record or whose name does not resolve) — where two accessors are ordinal-equal by
//     construction and the NAME is the only identity left. Answering -1 hands
//     a caller an ordinal that matches every other name-only accessor — the
//     wrong-column bind pinned in aggregate_group_key_accessor_name_test.go.
//
// A declined answer is a declined optimization; a wrong answer is wrong rows.
func (p *fieldPath) OrdinalIn(frontier OrdinalDomain) (int, bool) {
	if p == nil || len(p.Accessors) != 1 {
		return 0, false
	}
	if !frontier.IsKnown() || !p.Domain.IsKnown() || p.Domain != frontier {
		return 0, false
	}
	if ord := p.Accessors[0].Ordinal; ord >= 0 {
		return ord, true
	}
	return 0, false
}

// RootOrdinalIn is the ARITY-TOLERANT counterpart to OrdinalIn: it reports the
// ordinal this path's ROOT accessor reads in the caller's layout, and only when
// that root provably indexes THAT layout.
//
// It exists because OrdinalIn refuses on arity BEFORE it reads the domain, so it
// returns false for every multi-accessor path and cannot distinguish "this root
// indexes the layout you asked about" from "it indexes a different one". Those
// are opposite facts for a caller re-anchoring a nested path, and collapsing
// them is what makes OrdinalIn unusable there rather than merely conservative.
//
// It answers about the ROOT only, deliberately: accessors beyond the first
// descend a nested record, where "which layout does this index" does not arise.
// A caller re-stating a root must still DERIVE the new ordinal from the target
// layout — this only says whether the carried one is comparable.
func (p *fieldPath) RootOrdinalIn(frontier OrdinalDomain) (int, bool) {
	if p == nil || len(p.Accessors) == 0 {
		return 0, false
	}
	if !frontier.IsKnown() || !p.Domain.IsKnown() || p.Domain != frontier {
		return 0, false
	}
	if ord := p.Accessors[0].Ordinal; ord >= 0 {
		return ord, true
	}
	return 0, false
}

// WithSuffix returns a NEW path with suffix's accessors appended — Java's
// FieldPath.withSuffix (FieldValue.java:525-534); neither input is mutated.
// The frontier pin comes from the RECEIVER: fusing inner.WithSuffix(outer)
// keeps the INNER path's root read context (the compose rule's shape), and
// the pin governs exactly that root.
func (p *fieldPath) WithSuffix(suffix *fieldPath) *fieldPath {
	if suffix == nil || len(suffix.Accessors) == 0 {
		// A nil/empty SUFFIX argument is a degenerate "append nothing" —
		// tolerated defensively. An empty RECEIVER violates the type's
		// non-empty invariant and gets no arm (don't
		// half-admit empties); empty+empty therefore passes the violating
		// receiver through — acceptable because an empty path is
		// hand-buildable only (both constructors uphold non-empty) and the
		// violation surfaces loudly at
		// the first Root()/Last().
		return p
	}
	merged := make([]resolvedAccessor, 0, len(p.Accessors)+len(suffix.Accessors))
	merged = append(merged, p.Accessors...)
	merged = append(merged, suffix.Accessors...)
	// The domain, like the pin, comes from the RECEIVER: both govern the ROOT
	// read context, and fusing keeps the inner path's root.
	cp := *p
	cp.Accessors = merged
	return &cp
}

// Root returns the first accessor — the one the ROOT read context resolves
// (a positional row slot).
func (p *fieldPath) Root() resolvedAccessor { return p.Accessors[0] }

// Last returns the final accessor — the path's display leaf (Java
// getLastFieldAccessor, FieldValue.java:459).
func (p *fieldPath) Last() resolvedAccessor { return p.Accessors[len(p.Accessors)-1] }

// Single returns the path's only accessor when the path is single-step —
// the shape the plain join-seed probes expect; ok=false for multi-accessor
// paths (those probes DECLINE fused shapes).
func (p *fieldPath) Single() (resolvedAccessor, bool) {
	if len(p.Accessors) != 1 {
		return resolvedAccessor{}, false
	}
	return p.Accessors[0], true
}

// Equals is Java FieldPath.equals (FieldValue.java:411-420): element-wise list
// equality over the accessors' ORDINALS (Java's
// resolvedAccessor.equals is getOrdinal()-only, :675-689). The per-step Field
// is NOT compared — display/rendering, not identity. FrontierPinned is
// likewise excluded (evaluation contract, not identity).
func (p *fieldPath) Equals(o *fieldPath) bool {
	if p == o {
		return true
	}
	if p == nil || o == nil || len(p.Accessors) != len(o.Accessors) {
		return false
	}
	for i := range p.Accessors {
		// ORDINAL-ONLY element identity: Java's
		// resolvedAccessor.equals compares getOrdinal() alone
		// (FieldValue.java:675-689 — name and type excluded), and FieldPath
		// equality is the accessor-list equality over it (:411-420). A
		// (Field, Ordinal) pair identity would be a REFINEMENT that
		// could only under-dedup — ordinal-only makes alias-mapped baked
		// references over same-shaped legs intern as one memo member,
		// exactly Java's dedup. The per-step Field survives on the accessor
		// for nested-record descent and Explain rendering only.
		if p.Accessors[i].Ordinal != o.Accessors[i].Ordinal {
			return false
		}
	}
	return true
}

// BakedNameContextError reports a BAKED FieldValue (ordinal authoritative)
// evaluated against a NAME-keyed or unrecognized row context.
// Never a silent name read or silent NULL: the display name is
// diagnostics-only and resolving by it would return the FIRST of duplicate
// same-named columns — the conflation ordinal identity exists to avoid.
// (A nil context stays NULL — that is the appendNullLeg / nil-binding path.)
type BakedNameContextError struct {
	Field   string
	Ordinal int
}

func (e *BakedNameContextError) Error() string {
	return fmt.Sprintf("baked FieldValue %s#%d evaluated against a non-positional row context — the ordinal frontier must supply a positional row (planner/executor bug)", e.Field, e.Ordinal)
}

// UnboundEvalContextError reports a FieldValue whose evaluation resolved to
// NOTHING: an UNRECOGNIZED non-nil context type, or a correlated reference whose
// correlation is UNBOUND and whose context supplies no frontier positional row.
// Production flows only OrdinalRow / *RowEvalContext / CorrelationBinder
// / nil, so reaching one of these tails is a planner/executor bug — LOUD for
// pinned and unpinned alike; a silent NULL would hide it.
// DISTINCT from BakedNameContextError (a PINNED node meeting a name-keyed context
// that DID resolve to a value): here nothing resolved at all. A nil context stays
// NULL (the appendNullLeg / nil-binding path) and never reaches here;
// a correlation that DID match a non-ordinal value (e.g. the executor's
// buildLegBinder raw leg) returns that value and never reaches here either.
type UnboundEvalContextError struct {
	Field       string
	Correlation string
	CtxType     string
}

func (e *UnboundEvalContextError) Error() string {
	if e.Correlation != "" {
		return fmt.Sprintf("correlated FieldValue %q (correlation %q) evaluated against an unbound/unrecognized context (%s) — no frontier row resolved (planner/executor bug)", e.Field, e.Correlation, e.CtxType)
	}
	return fmt.Sprintf("FieldValue %q evaluated against an unrecognized non-nil context (%s) — no frontier row resolved (planner/executor bug)", e.Field, e.CtxType)
}

// ContainsBakedOrdinal reports whether any FieldValue in v's subtree carries
// a MACHINERY-OWNED (FrontierPinned) baked-ordinal marker — the structural
// "is this an ordinal-join value tree" probe the join machinery keys on
// (SelectMergeRule target loop, the executor's ordinal-join construction).
// Deliberately blind to UNPINNED baked nodes (source-relative resolver
// bakes): those carry no join-frontier contract and must not trip join-seed
// machinery.
func ContainsBakedOrdinal(v Value) bool {
	found := false
	WalkValue(v, func(n Value) bool {
		if found {
			return false
		}
		if fv, ok := n.(*fieldValue); ok && fv.Resolved != nil && fv.Resolved.FrontierPinned {
			found = true
			return false
		}
		return true
	})
	return found
}

// IsPositionalMergeRC is the VALUE-level half of the structural
// merge-select recognition (no imperative marker — the exact
// shape PartitionSelectRule.java:284-291 builds and nothing else can): an RC
// whose every field is auto-generated-named ("_i", in position order — Java
// Type.java:2922 isAutoGenerated) and whose value is a BARE QOV of a distinct
// quantifier. The SELECT-level half (the QOVs are the select's own owned
// ForEach quantifiers, covering them) lives at the interning gate; the
// executor checks the QOVs against its two legs. Unconstructible from SQL:
// the generator names all columns, so CTE column-rename selects never match.
// Lives beside ContainsBakedOrdinal — the two value-shape probes ordinal
// join construction triggers on.
func IsPositionalMergeRC(v Value) bool {
	rc, isRC := v.(*RecordConstructorValue)
	if !isRC || len(rc.Fields) < 2 {
		return false
	}
	seen := make(map[CorrelationIdentifier]struct{}, len(rc.Fields))
	for i, f := range rc.Fields {
		if f.Name != OrdinalFieldName(i) {
			return false
		}
		qov, isQOV := f.Value.(*quantifiedObjectValue)
		if !isQOV {
			return false
		}
		if _, dup := seen[qov.correlation]; dup {
			return false
		}
		seen[qov.correlation] = struct{}{}
	}
	return true
}

// IsOrdinalJoinRV reports whether v is an ordinal-model JOIN-SELECT result
// value: a raw (non-anchored) RC whose every field is a FrontierPinned baked
// reference over a quantifier — the flat N-leg seed and its TranslationMap-
// translated upper forms (fused multi-accessor paths included) — spanning at
// least two distinct root quantifiers. This is the ordinal counterpart of the
// AnchoredJoin marker for the interning gate: the shapes whose quantifiers
// have no external identity consumer, where alias-IDENTITY dedup re-explodes
// the join re-enumeration's shared sub-products per bipartition. A lazy field
// anywhere (CTE column renames, computed projections) declines — those
// selects keep the alias-identity dedup that Go's column derivation requires.
func IsOrdinalJoinRV(v Value) bool {
	rc, isRC := v.(*RecordConstructorValue)
	if !isRC || len(rc.Fields) < 2 {
		return false
	}
	roots := make(map[CorrelationIdentifier]struct{}, 2)
	for _, f := range rc.Fields {
		// A bare TYPED
		// QuantifiedObjectValue field is the gathered unnest's whole-object
		// element leg (the mixed no-AT seed) — as position-determined as a
		// FrontierPinned bake (a whole-leg reference; no name resolution can
		// hide in it), so it counts toward the roots. TYPED only: an untyped
		// bare QOV carries no leg contract and keeps declining — the
		// CTE-rename/lazy-field decline rationale is untouched.
		if qov, isQOV := f.Value.(*quantifiedObjectValue); isQOV {
			if qov.Type() == nil || qov.Type().Code() == TypeCodeUnknown {
				return false
			}
			roots[qov.correlation] = struct{}{}
			continue
		}
		fv, isFV := f.Value.(*fieldValue)
		if !isFV || fv.Resolved == nil || !fv.Resolved.FrontierPinned {
			return false
		}
		qov, isQOV := fv.Child.(*quantifiedObjectValue)
		if !isQOV {
			return false
		}
		roots[qov.correlation] = struct{}{}
	}
	return len(roots) >= 2
}

// OrdinalResolutionError is the loud internal error raised when
// a FieldValue's column cannot be resolved against the authoritative ordinal
// runtime row. Authority + a silent name-map fallback would mean a
// resolution bug never surfaces, so this is a query error, not a NULL. Ordinal
// is the resolved ordinal, or -1 for a flat-reference (name->ordinal) miss.
// Available carries the row type's column names (when the row exposes them) so
// the failure is diagnosable from the message alone.
type OrdinalResolutionError struct {
	Field     string
	Ordinal   int
	Available []string
}

func (e *OrdinalResolutionError) Error() string {
	return fmt.Sprintf("ordinal resolution: field %q not resolvable in the runtime row (ordinal %d, row columns %v) — malformed plan", e.Field, e.Ordinal, e.Available)
}
