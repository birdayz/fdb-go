// Portions derived from FoundationDB Record Layer (RelOpValue.java,
// SemanticAnalyzer.java, FieldValue.java, CastValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package expr

import (
	"errors"
	"fmt"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/semantic"
)

// UnresolvableOrdinalError reports a column resolution whose source
// cannot bind a plan-time ordinal (no declared column order — an empty
// derived-table catalog or a computed alias outside it). Every
// production SQL resolution binds one (verified empirically across the
// yamsql, embedded, and full FDB driver suites: the lazy fallbacks were
// dead-in-effect), so this is LOUD at plan time — never a lazy
// FieldValue that dies later as a runtime OrdinalResolutionError or,
// worse, reads by name (WS-N Phase A slice 2: born-baked resolutions).
type UnresolvableOrdinalError struct {
	Field  string
	Source string
}

func (e *UnresolvableOrdinalError) Error() string {
	return fmt.Sprintf("column %q resolves against source %q, which declares no column order to bind a plan-time ordinal", e.Field, e.Source)
}

// SourceRowType is the exported view of sourceRowType, for callers outside this
// package that hold a resolved ScopeSource and need the row it flows — the
// enclosing-WITH bindings a derived body must be typed against, in particular.
func SourceRowType(src semantic.ScopeSource) *values.RecordType {
	return sourceRowType(src)
}

// sourceRowType builds the ROW the resolved source flows: its declared columns,
// in declared order, each carrying the catalog's own type.
//
// This is the layout a source-relative ordinal indexes, stated as a type rather
// than as a bare signature — which is what lets a reference's quantifier object
// CARRY it (Java's `QuantifiedObjectValue.of(getAlias(), getFlowedObjectType())`,
// Quantifier.java:801-803, where the flowed value is never untyped).
//
// Built with a struct literal, not NewRecordType: that constructor PANICS on a
// duplicate field name, and a catalog is not this function's to validate — a
// degenerate source should decline downstream, not abort resolution.
//
// A declared zero-column table has an exact empty row. nil means there is no
// table declaration, or the source's flowed whole object is not a record.
func sourceRowType(src semantic.ScopeSource) *values.RecordType {
	if src.FlowedObject != nil {
		record, _ := columnCascadesType(*src.FlowedObject).(*values.RecordType)
		return record
	}
	if src.Table == nil {
		return nil
	}
	cols := src.Table.Columns()
	if src.FlowedColumns != nil {
		cols = src.FlowedColumns
	}
	fields := make([]values.Field, len(cols))
	for i, c := range cols {
		fields[i] = values.Field{Name: c.Id.Name(), FieldType: columnCascadesType(c), Ordinal: i}
	}
	return &values.RecordType{Nullable: src.FlowedNullable, Fields: fields}
}

// sourceColumnAtOrdinal maps an already selected SQL attribute position onto
// the exact physical row; it never chooses a source by display name.
func sourceColumnAtOrdinal(src semantic.ScopeSource, position int) (int, *values.RecordType, bool) {
	rowType := sourceRowType(src)
	if src.Table == nil || rowType == nil {
		return 0, nil, false
	}
	labels := src.Table.Columns()
	if position < 0 || position >= len(labels) {
		return 0, nil, false
	}
	if src.ColumnOrdinals != nil {
		if len(src.ColumnOrdinals) != len(labels) {
			return 0, nil, false
		}
		ordinal := src.ColumnOrdinals[position]
		return ordinal, rowType, ordinal >= 0 && ordinal < len(rowType.Fields)
	}
	if src.FlowedObject == nil && (len(src.FlowedColumns) == 0 || len(labels) == len(rowType.Fields)) {
		return position, rowType, position < len(rowType.Fields)
	}
	// A record element's SQL list includes its ephemeral whole alias; only
	// its members are physical slots. Older hand-built wider virtual sources
	// likewise declare the physical name of each exposed slot directly.
	for i, field := range rowType.Fields {
		if field.Name == labels[position].Id.Name() {
			return i, rowType, true
		}
	}
	return 0, nil, false
}

// SourceColumnValue expands an already selected SQL attribute without resolving
// its display name again. Two star attributes may share that name and still
// denote different physical slots or different correlation identities.
func SourceColumnValue(src semantic.ScopeSource, position int) (values.Value, error) {
	if src.Table == nil || position < 0 || position >= len(src.Table.Columns()) {
		return nil, &UnresolvableOrdinalError{Source: src.CorrelationName}
	}
	return resolvedSourceColumnAt(src.Table.Columns()[position], src, position, nil)
}

// resolvedSourceColumnRef constructs the exact whole-object QOV first, then
// resolves the complete semantic path atomically. A shadowing source is an
// UNNEST element: its virtual one-column table is lookup metadata, while the
// QOV flows the element itself. Therefore the virtual root step is omitted and
// a scalar element is represented by the QOV directly.
func resolvedSourceColumnRef(col semantic.Column, src semantic.ScopeSource, accessors []semantic.NestedAccessor) (values.Value, error) {
	if src.Table != nil {
		for i, candidate := range src.Table.Columns() {
			if candidate.Id.Name() == col.Id.Name() {
				return resolvedSourceColumnAt(col, src, i, accessors)
			}
		}
	}
	return nil, &UnresolvableOrdinalError{Field: col.Id.Name(), Source: src.CorrelationName}
}

func resolvedSourceColumnAt(col semantic.Column, src semantic.ScopeSource, position int, accessors []semantic.NestedAccessor) (values.Value, error) {
	field := col.Id.Name()
	ordinal, rowType, ok := sourceColumnAtOrdinal(src, position)
	wholeObject := src.Shadowing && len(src.FlowedColumns) == 0
	flowed := values.Type(rowType)
	if src.FlowedObject != nil {
		flowed = columnCascadesType(*src.FlowedObject)
		wholeObject = col.Ephemeral || rowType == nil
	} else if wholeObject {
		flowed = columnCascadesType(col)
	}
	if !wholeObject && !ok {
		return nil, &UnresolvableOrdinalError{Field: field, Source: src.CorrelationName}
	}
	corrName := src.CorrelationName
	if corrName == "" {
		corrName = src.Alias.Name()
	}
	if corrName == "" {
		return nil, fmt.Errorf("column %q has no correlation identity", field)
	}

	// A scalar lateral-unnest binding uses its virtual table only to resolve
	// the element name: the QOV is the whole element. WITH ORDINALITY supplies
	// FlowedColumns and therefore carries a genuine row QOV whose AS/AT columns
	// are addressed by their physical ordinals.
	qov, err := values.NewQuantifiedObjectValue(values.NamedCorrelationIdentifier(corrName), flowed)
	if err != nil {
		return nil, fmt.Errorf("resolve column %q exact source type: %w", field, err)
	}
	if wholeObject && len(accessors) == 0 {
		return qov, nil
	}

	path := make([]values.FieldRequest, 0, 1+len(accessors))
	if !wholeObject {
		// The request names the slot as the FLOWED layout names it — the name
		// the row beneath the quantified object carries — which for a column
		// whose SQL name and runtime name differ is the runtime one. The
		// reference was resolved by its SQL name above; the read is by ordinal,
		// and the name on it is what the ordinal read verifies against.
		slotName := field
		if ordinal < len(rowType.Fields) && rowType.Fields[ordinal].Name != "" {
			slotName = rowType.Fields[ordinal].Name
		}
		root, requestErr := values.FieldByNameAndOrdinal(slotName, ordinal)
		if requestErr != nil {
			return nil, requestErr
		}
		path = append(path, root)
	}
	for _, accessor := range accessors {
		request, requestErr := values.FieldByNameAndOrdinal(accessor.Name, accessor.Ordinal)
		if requestErr != nil {
			return nil, requestErr
		}
		path = append(path, request)
	}
	return values.ResolveFieldAccess(qov, path)
}

// sourceRelativeColumnRef is THE mint for a column reference that needs no
// correlation — the CHILDLESS (source-relative) shape, emitted when a single
// unambiguous source resolves the name.
//
// Like correlatedColumnRef it takes the descent as a REQUIRED parameter and
// returns only the fused value; the two mints are deliberately the same shape
// so that "which mint" is a question about the reference's correlation and
// never a question about whether the descent survives.
func sourceRelativeColumnRef(col semantic.Column, src semantic.ScopeSource, accessors []semantic.NestedAccessor) (values.Value, error) {
	return resolvedSourceColumnRef(col, src, accessors)
}

// correlatedColumnRef is THE mint for a column reference that binds a
// CORRELATED source. Every such reference in this package is born here: the
// root read the (col, src) pair names, with the descent the reference spelled
// already fused onto it.
//
// The accessor chain is a REQUIRED parameter and the root is a LOCAL, so the
// function has no signature by which a caller could obtain a root and forget
// the descent. That is the whole point of it existing, and it is Java's shape
// rather than an invention: lookupNestedField builds its accessor list as a
// local (SemanticAnalyzer.java:578-597), resolves the field path and fuses it
// onto the existing expression, and returns only the fused Expression
// (SemanticAnalyzer.java:598-601). Nothing in Java's tree can hold the chain
// apart from the value it belongs to. Go's analyzer, by contrast, RETURNS the
// chain to its callers — that is the one structural difference that made a
// wrong-column read expressible at all, and this function is where it stops.
// Minting the root alone reads the whole struct where a member was named,
// which no error reports and which a client scanning into `any` cannot see.
//
// THE FLOWED TYPE IS NOT THIS FUNCTION'S DECISION, AND IT WAS NEVER THE CALL
// SITES' EITHER. The two mints this replaces documented their `flowed`
// argument differently, which read like two rules needing a parameter to keep
// apart. They are one rule. Both passed sourceColumnOrdinal's answer through
// unmodified; neither computed anything. What differed was only what each
// caller could LOCALLY PROVE about that answer:
//
//   - the projection mint said it does not get to decide the question, because
//     a later-dup leg can also be a lateral unnest's binding, so it could not
//     rule out a shadowing source;
//   - the shadowing mint said it is reached only for a shadowing source, so the
//     answer is always UNKNOWN — the element is a scalar, never the virtual
//     one-column row that made its name resolve.
//
// The second is an observation about a caller's precondition, not a different
// construction rule: it predicts which branch of flowedTypeFor will be taken,
// and predicting a decision is not making one. The decision itself has a single
// site — flowedTypeFor, reached once per resolution through sourceColumnOrdinal,
// whose own contract is that "the shadowing narrowing is applied here once, for
// everyone, by construction". So there is nothing here to parameterize; a flag
// varying it would give call sites a way to override a decision neither of them
// was making. Both arms are driven through this one mint by test, because a rule
// asserted to be shared and exercised on one arm is a rule with an untested arm.
//
// The DOMAIN is likewise sourceColumnOrdinal's answer, unnarrowed, for the
// reason flowedTypeFor states: the domain names the layout the ordinal indexes,
// which is the virtual table's column list either way.
func correlatedColumnRef(col semantic.Column, src semantic.ScopeSource, accessors []semantic.NestedAccessor) (values.Value, error) {
	return resolvedSourceColumnRef(col, src, accessors)
}

// ResolveQualifiedProjection resolves a QUALIFIED projection reference on the
// join path: it ALWAYS runs the per-attribute ambiguity check (Java's 42702)
// and returns a non-nil Value only when the reference binds to a LATER
// duplicate-alias leg (src.CorrelationName differs from the alias) — the
// QOV-correlated read addressing THAT leg's quantifier, which the ordinal
// bake resolves positionally. nil Value + nil error keeps the caller's legacy
// alias-keyed emission (behavior-preserving for
// every non-duplicate query); non-ambiguity resolution misses also return
// nil,nil (column validation owns 42703 on this path, as before). The
// AmbiguousColumnError disposition is per-caller: the projection path
// SURFACES it; the ORDER BY (qualifyShadowedSortKeys) and GROUP BY
// (upgradeAggregateOperands) callers deliberately DISCARD it, because the
// upstream reference validation has already terminated an ambiguous
// sort/group key with 42702 before those helpers run — the swallow is not a
// dead error path, do not "fix" it into one.
func (r *Resolver) ResolveQualifiedProjection(qualifier, id semantic.Identifier) (values.Value, error) {
	return r.ResolveQualifiedProjectionPath([]semantic.Identifier{qualifier, id})
}

// ResolveQualifiedProjectionPath is ResolveQualifiedProjection over the full
// segment list, so a projection that DESCENDS into a struct on the join path
// (`a.n.sk`) binds the same leg the flat reference would and then carries the
// descent as an accessor suffix — Java's ofFieldsAndFuseIfPossible applied to
// the leg-correlated root (SemanticAnalyzer.java:598-599). Resolving only the
// first two segments here would bind the right leg and read the WRONG column:
// the struct itself instead of the member the reference names.
func (r *Resolver) ResolveQualifiedProjectionPath(segs []semantic.Identifier) (values.Value, error) {
	col, src, accessors, err := r.analyzer.ResolveColumnRefPath(r.scope, segs)
	if err != nil {
		var ambig *semantic.AmbiguousColumnError
		if errors.As(err, &ambig) {
			return nil, err
		}
		return nil, nil
	}
	if src.CorrelationName == "" {
		return nil, nil
	}
	if src.CorrelationName == src.Alias.Name() && !r.QualifierIsDuplicated(src.Alias) {
		// Unique alias bound by its own name — the caller's ordinary
		// emission owns it.
		return nil, nil
	}
	// Bind the source-relative ordinal at construction when the source's
	// declared column order resolves it (see ResolveIdentifier's correlated
	// arm) — the LATER-DUP-LEG binding (`q AS a`) resolves through the leg
	// window, since a lazy ref over the ordinal row is a loud runtime error.
	// The FIRST dup leg (which keeps the alias as its binding) bakes the
	// SAME way: its correlation is unique at the quantifier level — only
	// the later duplicates were renamed — so QOV(alias) addresses exactly
	// one leg and the executor's binding-keyed leg windows resolve it.
	// This retires the flat "ALIAS.COL" projection carve-out (the last
	// flat-name projection mint).
	// A dup-alias branch under UNION ALL reaches here too and bakes the
	// same per-binding way — no upstream decline remains.
	// This mint is as much a shadowing mint as ResolveColumnShadowingQualified
	// is — a later-dup leg can also be a lateral unnest's binding — so it does
	// not get to decide the flowed type locally, and it no longer has anywhere
	// to state one: correlatedColumnRef owns the whole construction, descent
	// included.
	return correlatedColumnRef(col, src, accessors)
}

// QualifierIsDuplicated reports whether the given qualifier ALIAS names MORE
// than one local scope source (`FROM p AS a, q AS a`) — a duplicate plain
// alias. A duplicated qualifier cannot be served by ordinary display-keyed
// emission (the duplicate-FROM-alias mint gives the sources distinct
// correlations), so the caller forces the per-binding bake: a
// source-relative ordinal against the resolved leg. A unique alias bound by
// its own name stays with ordinary emission.
func (r *Resolver) QualifierIsDuplicated(qualifier semantic.Identifier) bool {
	if qualifier.IsZero() {
		return false
	}
	n := 0
	for _, s := range r.scope.Sources() {
		if s.NamedBy(qualifier) {
			n++
		}
	}
	return n > 1
}

// ResolveColumnShadowingQualified resolves a column reference and, when it binds
// to a SHADOWING scope source (a lateral array unnest's AS/AT binding, RFC-142),
// returns a Value QUALIFIED to that source's correlation (FieldValue over
// QuantifiedObjectValue) — even for a BARE column where ResolveIdentifier would
// normally emit an UNqualified FieldValue.
//
// This is load-bearing for `FROM t, t.arr AS v, u` where a LATER FROM item `u`
// also has a column `v`: the unnest's element flows the merged row under BOTH the
// bare key `v` AND the qualified key `v.v`, but a subsequent join's mergeRows
// overwrites the bare `v` last-leg-wins with u.v. A bare `SELECT v` resolved to
// the unnest must therefore read the QUALIFIED `v.v` key (which mergeRows
// preserves verbatim — dotted keys are never re-prefixed), not the clobbered bare
// key. ok=false (and a nil Value) when the column does not bind to a shadowing
// source — the caller keeps its existing bare-column handling. A resolution error
// is returned verbatim (callers already validate separately, so they may ignore
// it). RFC-142.
func (r *Resolver) ResolveColumnShadowingQualified(qualifier, id semantic.Identifier) (values.Value, bool, error) {
	col, src, accessors, err := r.analyzer.ResolveColumnRefNested(r.scope, qualifier, id)
	if err != nil {
		return nil, false, err
	}
	if !src.Shadowing || src.CorrelationName == "" {
		return nil, false, nil
	}
	// This helper is reached ONLY for a shadowing source (the guard above), so
	// the flowed type correlatedColumnRef states here is always UNKNOWN — the
	// element is a scalar, never the virtual one-column row that made its name
	// resolve (flowedTypeFor). Stating that row instead makes
	// values.IsMixedSeedElementType read the element as a join leg. That is a
	// PREDICTION about which branch flowedTypeFor takes for a shadowing source,
	// not a second construction rule: the mint is the same one the projection
	// path uses, and neither caller states a flowed type of its own.
	v, err := correlatedColumnRef(col, src, accessors)
	if err != nil {
		return nil, false, err
	}
	return v, true, nil
}
