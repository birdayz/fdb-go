// Portions derived from FoundationDB Record Layer (RelOpValue.java,
// SemanticAnalyzer.java, FieldValue.java, CastValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package expr

import (
	"errors"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/semantic"
)

// DescendsIntoStruct reports whether a reference resolves by descending INTO a
// struct column rather than addressing a source column directly — `n.sk` where
// `n` is a struct column, as opposed to `t.sk` where `t` is a FROM source.
//
// The fact comes from the semantic layer's own accessor chain, never from the
// shape of the produced Value: exact field resolution yields a multi-accessor
// FieldPath today, but the number of accessors a root reference carries is a
// property of the source kind, so counting them would be an
// inference where the analyzer already states the answer. The accessor chain is
// the analogue of Java's lookupNestedField result — INFERRED FROM JAVA SOURCE,
// SemanticAnalyzer.java:578-601, not observed against a running server; what IS
// measured live is the outcome this gate produces, in
// conformance/nested_groupby_key_java_probe_test.go.
//
// A resolution FAILURE reports false with the error, so a caller gating on the
// descent never converts an unrelated lookup failure into its own verdict —
// existence and ambiguity stay owned by the checks that already report them.
func (r *Resolver) DescendsIntoStruct(qualifier, id semantic.Identifier) (bool, error) {
	if qualifier.IsZero() {
		return r.DescendsIntoStructPath([]semantic.Identifier{id})
	}
	return r.DescendsIntoStructPath([]semantic.Identifier{qualifier, id})
}

// DescendsIntoStructPath is DescendsIntoStruct over the full segment list. The
// two-part form can only ask about the first two segments, so an
// alias-qualified descent (`a.n.sk`) looked like a lookup of a source "A.N",
// failed, and reported "does not descend" — which let a nested grouping key
// past the gate that exists to refuse it.
func (r *Resolver) DescendsIntoStructPath(segs []semantic.Identifier) (bool, error) {
	_, _, accessors, err := r.analyzer.ResolveColumnRefPath(r.scope, segs)
	if err != nil {
		return false, err
	}
	return len(accessors) > 0, nil
}

// ResolveIdentifier produces a cascades Value for a bare or
// qualified identifier reference. qualifier may be the zero
// Identifier for bare lookups.
//
// Currently produces a values.FieldValue for scope-resolved
// columns. Once QuantifiedObjectValue lookup lands in the logical-
// builder, this will produce a FieldValue wrapping a
// QuantifiedObjectValue to carry the source correlation.
//
// Row-key contract: FieldValue.Field is stored in the Identifier's
// case-folded form (upper-case unless the source was quoted).
// Callers feeding FieldValue.Evaluate a row map MUST key the map
// with the same case-folded names — otherwise lookup silently
// returns nil. The SQL executor's row-projection layer is
// responsible for that normalisation. Documented explicitly here
// because a subtle-lookup-fail is an easy trap when integrating.
//
// Returns the underlying semantic errors verbatim so callers can
// match via errors.As.
func (r *Resolver) ResolveIdentifier(qualifier, id semantic.Identifier) (values.Value, error) {
	if qualifier.IsZero() {
		return r.ResolveIdentifierPath([]semantic.Identifier{id})
	}
	return r.ResolveIdentifierPath([]semantic.Identifier{qualifier, id})
}

// ResolveIdentifierPath is ResolveIdentifier for a dotted reference of
// ARBITRARY depth — the segment list exactly as the parse tree spelled it,
// never a joined string. Joining is lossy in both directions: a delimited
// identifier may CONTAIN a dot, and a three-segment reference joined into a
// two-part (qualifier, name) pair produces a qualifier ("A.N") that names
// neither a source nor a column, which is how `SELECT a.n.sk` came to be
// refused as an undefined column.
func (r *Resolver) ResolveIdentifierPath(segs []semantic.Identifier) (values.Value, error) {
	for _, p := range r.macroParams {
		if len(segs) == 0 || !p.name.EqualsIgnoreQuoting(segs[0]) {
			continue
		}
		if len(segs) == 1 {
			return p.value, nil
		}
		path := make([]values.FieldRequest, len(segs)-1)
		for i, seg := range segs[1:] {
			req, err := values.FieldByName(seg.Name())
			if err != nil {
				return nil, err
			}
			path[i] = req
		}
		v, err := values.ResolveFieldAccess(p.value, path)
		if err != nil {
			return nil, &semantic.ColumnNotFoundError{Path: append([]semantic.Identifier(nil), segs...)}
		}
		return v, nil
	}
	col, src, accessors, err := r.analyzer.ResolveColumnRefPath(r.scope, segs)
	if err != nil {
		var notFound *semantic.ColumnNotFoundError
		if len(segs) == 1 && errors.As(err, &notFound) {
			if row, ok, rowErr := r.resolveWholeRow(segs[0]); ok || rowErr != nil {
				return row, rowErr
			}
		}
		return nil, err
	}
	return r.resolvedPathValue(segs, col, src, accessors)
}

// resolveWholeRow resolves a bare identifier that names no column but a FROM
// source to that source's row as a struct, as Java's resolveIdentifier falls
// back to the quantifier (`SELECT t FROM t`).
func (r *Resolver) resolveWholeRow(id semantic.Identifier) (values.Value, bool, error) {
	if r.scope == nil {
		return nil, false, nil
	}
	for _, src := range r.scope.Sources() {
		if src.Table == nil || !src.Alias.EqualsIgnoreQuoting(id) {
			continue
		}
		var fields []values.RecordConstructorField
		for _, col := range src.Table.Columns() {
			if col.Ephemeral {
				continue
			}
			v, err := r.ResolveSourceQualifiedIdentifierPath([]semantic.Identifier{src.Alias, col.Id})
			if err != nil {
				return nil, true, err
			}
			fields = append(fields, values.RecordConstructorField{Name: col.Id.Name(), Value: v})
		}
		if len(fields) == 0 {
			return nil, false, nil
		}
		return values.NewRecordConstructorValue(fields...), true, nil
	}
	return nil, false, nil
}

// expandStarRecord is Java's expandStar packed into one record: the columns of
// the qualified source, or of every source in scope, or the fields of a struct
// column the qualifier names when no source does (expandStar's case 3).
func (r *Resolver) expandStarRecord(qualifier *semantic.Identifier) (values.Value, error) {
	var fields []values.RecordConstructorField
	if r.scope != nil {
		if qualifier != nil && !r.scopeNamesSource(*qualifier) {
			return r.expandStructRecord(*qualifier)
		}
		for _, src := range r.scope.Sources() {
			if src.Table == nil || (qualifier != nil && !src.Alias.EqualsIgnoreQuoting(*qualifier)) {
				continue
			}
			for i, col := range src.Table.Columns() {
				if col.Ephemeral {
					continue
				}
				// By position: a derived source may repeat a column name.
				v, err := resolvedSourceColumnAt(col, src, i, nil)
				if err != nil {
					return nil, err
				}
				fields = append(fields, values.RecordConstructorField{Name: col.Id.Name(), Value: v})
			}
		}
	}
	if len(fields) == 0 {
		return nil, &UnsupportedExpressionShapeError{Shape: "RecordConstructor over STAR with no columns"}
	}
	return values.NewRecordConstructorValue(fields...), nil
}

// scopeNamesSource reports whether a source in scope is named qualifier.
func (r *Resolver) scopeNamesSource(qualifier semantic.Identifier) bool {
	for _, src := range r.scope.Sources() {
		if src.Alias.EqualsIgnoreQuoting(qualifier) {
			return true
		}
	}
	return false
}

// expandStructRecord packs the fields of the struct column qualifier names
// into one record.
func (r *Resolver) expandStructRecord(qualifier semantic.Identifier) (values.Value, error) {
	value, err := r.ResolveIdentifierPath([]semantic.Identifier{qualifier})
	if err != nil {
		return nil, err
	}
	record, ok := value.Type().(*values.RecordType)
	if !ok {
		return nil, &NonStructStarError{Qualifier: qualifier.Name()}
	}
	fields := make([]values.RecordConstructorField, 0, len(record.Fields))
	for i, field := range record.Fields {
		// A pseudo-field is invisible to a star, as it is on a table.
		if values.IsRowVersionPseudoField(field.Name, field.FieldType) {
			continue
		}
		request, err := values.FieldByNameAndOrdinal(field.Name, i)
		if err != nil {
			return nil, err
		}
		bound, err := values.ResolveFieldAccess(value, []values.FieldRequest{request})
		if err != nil {
			return nil, err
		}
		fields = append(fields, values.RecordConstructorField{Name: field.Name, Value: bound})
	}
	if len(fields) == 0 {
		return nil, &UnsupportedExpressionShapeError{Shape: "RecordConstructor over STAR with no columns"}
	}
	return values.NewRecordConstructorValue(fields...), nil
}

// NonStructStarError is Java's INVALID_COLUMN_REFERENCE for a star over a
// column that is not a struct.
type NonStructStarError struct{ Qualifier string }

func (e *NonStructStarError) Error() string {
	return "attempt to expand non-struct column " + e.Qualifier
}

// ResolveCorrelatedIdentifierPath is ResolveIdentifierPath for a FROM item's
// correlated path, Java's resolveCorrelatedIdentifier: one lookup over this
// scope and every enclosing one (semantic.Scope.ResolvePathAcrossLevels).
func (r *Resolver) ResolveCorrelatedIdentifierPath(segs []semantic.Identifier) (values.Value, error) {
	if r.scope == nil {
		return nil, &semantic.ColumnNotFoundError{Path: append([]semantic.Identifier(nil), segs...)}
	}
	col, src, accessors, err := r.scope.ResolvePathAcrossLevels(segs)
	if err != nil {
		return nil, err
	}
	return r.resolvedPathValue(segs, col, src, accessors)
}

// ResolveSourceQualifiedIdentifierPath is ResolveIdentifierPath for a path the
// caller has already established begins with a source's name
// (semantic.Scope.ResolveSourceQualifiedPath): the source-qualified reading
// only, never the struct-relative or doubled one.
func (r *Resolver) ResolveSourceQualifiedIdentifierPath(segs []semantic.Identifier) (values.Value, error) {
	if r.scope == nil {
		return nil, &semantic.ColumnNotFoundError{Path: append([]semantic.Identifier(nil), segs...)}
	}
	col, src, accessors, err := r.scope.ResolveSourceQualifiedPath(segs)
	if err != nil {
		return nil, err
	}
	return r.resolvedPathValue(segs, col, src, accessors)
}

// resolvedPathValue is the Value a resolved path denotes.
func (r *Resolver) resolvedPathValue(segs []semantic.Identifier, col semantic.Column, src semantic.ScopeSource, accessors []semantic.NestedAccessor) (values.Value, error) {
	var qualifier, id semantic.Identifier
	if len(segs) > 0 {
		id = segs[len(segs)-1]
	}
	if len(segs) > 1 {
		qualifier = segs[0]
	}
	// A reference that descended INTO a struct column resolves to ONE
	// FieldValue carrying the whole path, not a chain of them — Java's
	// ofFieldsAndFuseIfPossible collapses the nested access onto the root
	// read's own FieldPath (FieldValue.java:325-332, applied at
	// SemanticAnalyzer.java:598-599). The root accessor stays exactly the
	// reference the struct COLUMN alone would have produced, which is what
	// keeps the descent additive: the layout the root ordinal indexes, the
	// correlation it binds and the pin it carries are all decided by the
	// arms below, and the nested steps ride along as a suffix.
	//
	// The chain is handed to resolveScopedColumn rather than applied to its
	// result: an unfused root is not a value any caller of that function can
	// obtain, so forgetting the descent is not a thing this call site can do.
	refID := id
	if len(accessors) > 0 {
		refID = col.Id
	}
	return r.resolveScopedColumn(col, src, qualifier, refID, accessors)
}

// resolveScopedColumn turns an already-resolved (column, source) pair into the
// Value the reference denotes. refID is the identifier used to probe a local
// source for the correlated-shadow decision — the reference's own name for a
// direct column, and the STRUCT column's name for a reference that descends
// into one, because it is the struct column whose presence decides whether the
// resolution fell through to a parent scope.
//
// accessors is the descent the reference spelled, and it is a REQUIRED
// parameter rather than something the caller applies afterwards. Every arm
// below returns through the fuse, so the root each arm builds is a local that
// no caller can reach — the same shape Java has, where lookupNestedField's
// accessor list is a local (SemanticAnalyzer.java:578-597) and only the fused
// Expression escapes (SemanticAnalyzer.java:598-601). An empty chain is the
// ordinary flat reference and fuses to the root unchanged.
func (r *Resolver) resolveScopedColumn(col semantic.Column, src semantic.ScopeSource, qualifier, refID semantic.Identifier, accessors []semantic.NestedAccessor) (values.Value, error) {
	id := refID
	// Resolve to the OUTPUT column name verbatim (Java's SemanticAnalyzer.lookup
	// returns the output attribute as-is; FieldValue is indexed by the output
	// column). Derived-table/CTE quantifiers expose their columns under the
	// OUTPUT name the projection emits — no reverse-map to a source column.
	field := col.Id.Name()
	isLocal := false
	for _, localSrc := range r.scope.Sources() {
		if localSrc.CorrelationName == src.CorrelationName {
			isLocal = true
			break
		}
	}
	needsQualification := len(r.scope.Sources()) > 1 || src.CorrelationName != "" && !isLocal
	if src.CorrelationName != "" && needsQualification {
		// A PARENT-scope resolution (Java's zero-match fallthrough) whose
		// correlation name is SHADOWED by a local source is
		// emitted-uncorrelatable — QOV(name) would bind the INNER leg's
		// quantifier (the executor's rebase cannot tell the two apart).
		// Decline LOUDLY here; this matches Java's behavior (unique
		// quantifier ids everywhere) and will flip once cross-scope binding
		// ids are supported (a known follow-on). The UNSHADOWED fallthrough
		// (distinct inner alias) emits normally below and answers.
		//
		// This branch is the MULTI-SOURCE-inner catch: with ≥2 inner sources
		// needsQualification is already true, so a shadowing local leg that
		// LACKS the column is caught here at PLAN time (CorrelatedShadowError
		// → 42703). The SINGLE-source-inner shadow (`… EXISTS (SELECT 1 FROM
		// q AS p …)`) no longer reaches either arm: the duplicate-FROM-alias
		// mint gives a single-table correlated-EXISTS inner a unique
		// CorrelationName, so the parent hit is NOT isLocal, no local
		// corrName matches src's, and the fallthrough EMITS QOV(parent)
		// normally — the query ANSWERS with Java's semantics. Both variants
		// are pinned by an FDB integration test for duplicate FROM-alias
		// handling.
		for _, localSrc := range r.scope.Sources() {
			// Private source IDs do not expand the existing multi-source
			// qualified-fallthrough contract. Local per-attribute matches remain
			// legal, and single-source fallthrough remains supported.
			lexicalShadow := !isLocal && len(r.scope.Sources()) > 1 && qualifier.Name() != "" && localSrc.NamedBy(qualifier)
			if localSrc.CorrelationName != src.CorrelationName && !lexicalShadow {
				continue
			}
			// Relaxed: this asks whether the LOCAL source could have answered
			// the same reference, and the reference itself was resolved by a
			// scope pass that admits a case-insensitive match. A strict probe
			// here would call a local column absent that the resolver would
			// have found, and report a correlated shadow that is not one.
			if _, ok := semantic.LookupColumnRelaxed(localSrc.Table, id); ok {
				// The local source itself resolves this column — src IS
				// local (resolution never fell through).
				continue
			}
			return nil, &semantic.CorrelatedShadowError{Qualifier: qualifier.Name(), Field: field}
		}
		// The CORRELATED arm binds the SOURCE-RELATIVE ordinal at
		// construction (Java's FieldValue.ofFieldName against the referent's
		// result type). The node is SourceRelativeBaked — UNPINNED and
		// single-accessor — so every admission/placement gate that keys on
		// the lazy reference shape treats it exactly like its lazy twin. At
		// runtime the correlation binds a source-shaped row (the source's own
		// row or its leg window), where the declared-column-order ordinal
		// reads the same slot a name lookup would have found. Unresolvable
		// (computed alias, empty derived-table catalog) is LOUD at plan
		// time (UnresolvableOrdinalError — born-baked, slice 2).
		return correlatedColumnRef(col, src, accessors)
	}
	// Bind the LOGICAL ordinal at plan time (Java's FieldValue.ofFieldName
	// resolving against the referent's result type, FieldValue.java:273-299).
	// The referent is the resolved source's output row; its logical column
	// order is src.Table.Columns() (declared order). First-match by case-folded
	// name over ONE resolved source's own column list — NOT the rule for a merged
	// or leg-concat layout, where a name can legitimately name two columns and the
	// lookup must decline instead (values.RecordType.FieldIndexUnique).
	// Unresolvable
	// (computed alias, no source table) is LOUD at plan time
	// (UnresolvableOrdinalError — born-baked, slice 2).
	// The row type is discarded here and only here: this arm emits a CHILDLESS
	// (source-relative) reference, which has no quantifier object to carry it.
	// Its domain still states the layout the ordinal indexes.
	return sourceRelativeColumnRef(col, src, accessors)
}
