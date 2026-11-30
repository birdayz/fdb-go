// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// SemanticAnalyzer.java, LogicalOperator.java, CountValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/unicode15"
	recordlayer "fdb.dev/pkg/recordlayer"
)

// bindExactCTEOutputMetadata is the post-CTE counterpart of the semantic
// projection and sort-key resolvers. An ON-only/otherwise statically
// underivable CTE is
// deliberately absent from the semantic scope: promoting its lossy schema
// would let ordinary reads bind to the wrong slot. Once the CTE body has been
// built, however, query.ExactLogicalResultType is an exact output contract.
// Use that contract only for plain structured projection and ORDER BY
// references over a single CTE input, and mint each value from a checked QOV +
// checked field path.
//
// Computed keys, ambiguous duplicate output labels, joins, and bodies whose
// exact result type cannot be derived remain unset. translateSort then rejects
// them loudly; no spelling is parsed or used as runtime identity here.
func bindExactCTEOutputMetadata(op logical.LogicalOperator, md *recordlayer.RecordMetaData) error {
	logical.BindCTESources(op, logical.CTERegistry{})
	return bindExactCTEOutputMetadataInScope(op, md, make(map[*logical.CTEProducer]*values.RecordType))
}

func bindExactCTEOutputMetadataInScope(
	op logical.LogicalOperator,
	md *recordlayer.RecordMetaData,
	cteTypes map[*logical.CTEProducer]*values.RecordType,
) error {
	if op == nil {
		return nil
	}
	// Discover referenced producers through retained edges, including ones whose
	// declaration envelope belongs to another query. A nil entry breaks recursive
	// self traversal while preserving the existing seed metadata path.
	var prepare func(logical.LogicalOperator) error
	prepare = func(current logical.LogicalOperator) error {
		if current == nil {
			return nil
		}
		if scan, ok := current.(*logical.LogicalScan); ok {
			producer := scan.Source.Producer()
			if producer != nil {
				if _, visited := cteTypes[producer]; !visited {
					cteTypes[producer] = nil
					if err := bindExactCTEOutputMetadataInScope(producer.Body(), md, cteTypes); err != nil {
						return err
					}
					if result, exact := exactCTEDefinitionRecordType(producer, md); exact {
						cteTypes[producer] = result
					}
				}
			}
			return nil
		}
		if cte, ok := current.(*logical.LogicalCTE); ok {
			return prepare(cte.Main)
		}
		for _, child := range current.Children() {
			if err := prepare(child); err != nil {
				return err
			}
		}
		return nil
	}
	if err := prepare(op); err != nil {
		return err
	}
	switch typed := op.(type) {
	case *logical.LogicalCTE:
		return bindExactCTEOutputMetadataInScope(typed.Main, md, cteTypes)
	case *logical.LogicalProject:
		if err := bindExactCTEProjection(typed, cteTypes); err != nil {
			return err
		}
	case *logical.LogicalSort:
		if err := bindExactCTESortKeysOnSort(typed, cteTypes); err != nil {
			return err
		}
	}
	for _, child := range op.Children() {
		if err := bindExactCTEOutputMetadataInScope(child, md, cteTypes); err != nil {
			return err
		}
	}
	return nil
}

func exactCTEDefinitionRecordType(
	cte *logical.CTEProducer,
	md *recordlayer.RecordMetaData,
) (*values.RecordType, bool) {
	if cte == nil || cte.Recursive() {
		return nil, false
	}
	typ, err := query.ExactLogicalResultType(cte.Body(), md)
	if err != nil {
		return nil, false
	}
	record, ok := typ.(*values.RecordType)
	if !ok || record == nil {
		return nil, false
	}
	fields := append([]values.Field(nil), record.Fields...)
	switch {
	case len(cte.ColumnAliases()) > 0:
		if len(cte.ColumnAliases()) != len(fields) {
			return nil, false
		}
		for i, alias := range cte.ColumnAliases() {
			// VERBATIM — the THIRD site applying this same alias list, beside
			// cteBoundRowType and cascades_translator's derivedOutputColumns.
			// A CTE column alias arrives already normalized by the parse
			// capture, so the fold could only destroy `WITH c("x")`, and it
			// did: the other two published `x` while this one published `X`,
			// which the executor reported as
			// `edge lookup C: read as RECORD(x), declared RECORD(X)` on
			// `WITH c("x") AS (…) SELECT * FROM c WHERE c."x" > 5`.
			//
			// cteBoundRowType's own comment says the three agree by
			// construction. That sentence is only true while all three spell
			// the alias the same way.
			//
			// This site being verbatim was necessary and not sufficient: the
			// alias was arriving here ALREADY folded, from a DOUBLE STRIP at
			// the parse capture (`NormalizeIdentifier(FullIdToName(fid))`,
			// where FullIdToName already strips, so the outer call saw an
			// unquoted `x` and upper-cased it). Four sites APPLY this list and
			// one CAPTURES it; every application was correct and every one was
			// handed X.
			fields[i].Name = alias
			fields[i].Ordinal = i
		}
	default:
		// Without a column list the CTE's columns are named by its BODY's SQL
		// output labels. That is not the same as the exact row's field names: a
		// join row qualifies every leg column with its source alias so the
		// executor's row map can keep A.K and B.K apart, and those datum keys
		// are what this map published. Every consumer of it — the projection
		// binder just below, the sort-key binder, the qualified-join lookup —
		// then matched a user's `D.AID` against a field called `A.AID`, found
		// nothing, and left the slot with no Value; the query died later as
		// `projection slot 0 has no resolved Value`, naming neither the column
		// nor the CTE.
		//
		// A body whose labels cannot be derived keeps the exact row's names
		// rather than declining: that is the pre-existing behaviour for every
		// shape whose labels and field names already agree, which is all of
		// them except a multi-leg star.
		if labels, labelErr := query.ExactLogicalOutputLabels(cte.Body(), md, nil); labelErr == nil &&
			len(labels) == len(fields) {
			for i := range fields {
				fields[i].Name = labels[i]
				fields[i].Ordinal = i
			}
		}
	}
	return &values.RecordType{
		RecordName: record.RecordName,
		Nullable:   record.Nullable,
		Fields:     fields,
		Legs:       append([]values.RecordTypeLeg(nil), record.Legs...),
	}, true
}

func bindExactCTESortKeysOnSort(
	sort *logical.LogicalSort,
	cteTypes map[*logical.CTEProducer]*values.RecordType,
) error {
	if sort == nil {
		return nil
	}
	scan := singleCTEInput(sort.Input)
	if scan == nil {
		return nil
	}
	record := cteTypes[scan.Source.Producer()]
	if record == nil {
		return nil
	}
	correlation := cteScanCorrelation(scan)
	if correlation == "" {
		return nil
	}

	for i := range sort.Keys {
		key := &sort.Keys[i]
		if key.Value != nil || key.Pos > 0 || key.HasAggregateOutputOrdinal ||
			key.AggregateOutputValueExact || key.Bare == "" || len(key.Segs) == 0 {
			continue
		}
		segments := append([]string(nil), key.Segs...)
		if len(segments) > 1 && cteSortQualifierMatchesScan(segments[0], scan) {
			segments = segments[1:]
		}
		if len(segments) == 0 {
			continue
		}
		rootOrdinal := -1
		for ordinal, field := range record.Fields {
			if unicode15.EqualFold(field.Name, segments[0]) {
				if rootOrdinal >= 0 {
					// Duplicate output labels carry no unique identity.
					rootOrdinal = -1
					break
				}
				rootOrdinal = ordinal
			}
		}
		if rootOrdinal < 0 {
			continue
		}

		owner, err := values.NewQuantifiedObjectValue(
			values.NamedCorrelationIdentifier(unicode15.ToUpperString(correlation)), record,
		)
		if err != nil {
			return err
		}
		requests := make([]values.FieldRequest, 0, len(segments))
		root, err := values.FieldByNameAndOrdinal(record.Fields[rootOrdinal].Name, rootOrdinal)
		if err != nil {
			return err
		}
		requests = append(requests, root)
		for _, segment := range segments[1:] {
			request, requestErr := values.FieldByName(segment)
			if requestErr != nil {
				return requestErr
			}
			requests = append(requests, request)
		}
		resolved, err := values.ResolveFieldAccess(owner, requests)
		if err != nil {
			return err
		}
		key.Value = resolved
	}
	return nil
}

// bindExactCTEProjection resolves only parsed, plain column projection slots
// over one CTE scan. It also admits a qualified reference to one uniquely
// addressed direct CTE scan in an all-inner direct-scan join tree. The CTE's
// built result record is the ordinal and type authority; rendered projection
// text is never inspected. Computed slots, duplicate output labels, and
// qualifiers that do not name the scan remain nil so translation rejects them
// loudly.
func bindExactCTEProjection(
	project *logical.LogicalProject,
	cteTypes map[*logical.CTEProducer]*values.RecordType,
) error {
	if project == nil {
		return nil
	}
	singleScan := singleCTEInput(project.Input)

	projected := make([]values.Value, len(project.Projections))
	copy(projected, project.ProjectedValues)
	changed := false
	for i := range project.Projections {
		if projected[i] != nil || (i < len(project.IsComputed) && project.IsComputed[i]) ||
			i >= len(project.ProjectionRefs) {
			continue
		}
		ref := project.ProjectionRefs[i]
		if !ref.Present || ref.Bare == "" {
			continue
		}
		scan := singleScan
		var record *values.RecordType
		if scan == nil {
			if !ref.Qualified {
				continue
			}
			scan, record = uniqueQualifiedDirectCTEJoinInput(
				project.Input, ref.Qualifier, cteTypes,
			)
			if scan == nil {
				continue
			}
		} else {
			record = cteTypes[scan.Source.Producer()]
		}
		if record == nil || (ref.Qualified && !cteSortQualifierMatchesScan(ref.Qualifier, scan)) {
			continue
		}
		correlation := cteScanCorrelation(scan)
		if correlation == "" {
			continue
		}

		ordinal := -1
		for candidate, field := range record.Fields {
			if !unicode15.EqualFold(field.Name, ref.Bare) {
				continue
			}
			if ordinal >= 0 {
				// A duplicate output label has no unique column identity.
				ordinal = -1
				break
			}
			ordinal = candidate
		}
		if ordinal < 0 {
			continue
		}

		owner, err := values.NewQuantifiedObjectValue(
			values.NamedCorrelationIdentifier(unicode15.ToUpperString(correlation)), record,
		)
		if err != nil {
			return err
		}
		request, err := values.FieldByNameAndOrdinal(record.Fields[ordinal].Name, ordinal)
		if err != nil {
			return err
		}
		resolved, err := values.ResolveFieldAccess(owner, []values.FieldRequest{request})
		if err != nil {
			return err
		}
		projected[i] = resolved
		changed = true
	}
	if changed {
		project.ProjectedValues = projected
	}
	return nil
}

// uniqueQualifiedDirectCTEJoinInput recognizes only the topology in which a
// qualified source-relative Value remains exact without flattening the CTE's
// schema into the enclosing query scope: an all-inner join tree whose leaves
// are direct scans, with exactly one scan addressed by the qualifier, and that
// scan naming a CTE whose fully built result type is available. A wrapper,
// derived source, outer join, or colliding qualifier keeps the projection
// unresolved and therefore loud.
func uniqueQualifiedDirectCTEJoinInput(
	op logical.LogicalOperator,
	qualifier string,
	cteTypes map[*logical.CTEProducer]*values.RecordType,
) (*logical.LogicalScan, *values.RecordType) {
	if qualifier == "" || len(cteTypes) == 0 {
		return nil, nil
	}
	if _, ok := op.(*logical.LogicalJoin); !ok {
		return nil, nil
	}
	valid := true
	matches := 0
	var matchedScan *logical.LogicalScan
	var matchedRecord *values.RecordType
	var walk func(logical.LogicalOperator)
	walk = func(candidate logical.LogicalOperator) {
		if !valid || candidate == nil {
			valid = false
			return
		}
		switch typed := candidate.(type) {
		case *logical.LogicalJoin:
			if typed.Kind != logical.JoinInner {
				valid = false
				return
			}
			walk(typed.Left)
			walk(typed.Right)
		case *logical.LogicalScan:
			if !directCTEJoinQualifierMatchesScan(qualifier, typed) {
				return
			}
			matches++
			if record := cteTypes[typed.Source.Producer()]; record != nil {
				matchedScan = typed
				matchedRecord = record
			}
		default:
			valid = false
		}
	}
	walk(op)
	if !valid || matches != 1 || matchedScan == nil || matchedRecord == nil {
		return nil, nil
	}
	return matchedScan, matchedRecord
}

// directCTEJoinQualifierMatchesScan applies SQL's authored qualifier rule at
// the narrow joined-CTE recovery boundary. An explicit alias hides the table
// name; Binding is an internal correlation identity and is never a SQL-visible
// qualifier. The broader sort helper below also recognizes those internal
// identities because it consumes already-normalized metadata, so it is not the
// authority for this parsed ProjectionRef.
func directCTEJoinQualifierMatchesScan(qualifier string, scan *logical.LogicalScan) bool {
	if qualifier == "" || scan == nil {
		return false
	}
	if scan.Alias != "" {
		return unicode15.EqualFold(qualifier, scan.Alias)
	}
	return unicode15.EqualFold(qualifier, scan.Table)
}

// singleCTEInput returns only the one-source, row-shape-preserving input class
// for which a CTE definition's output ordinals are still the consumer's input
// ordinals. A projection, join, aggregate, or union changes that contract and
// must stay loud until it carries its own exact metadata.
func singleCTEInput(op logical.LogicalOperator) *logical.LogicalScan {
	for op != nil {
		switch typed := op.(type) {
		case *logical.LogicalScan:
			return typed
		case *logical.LogicalFilter:
			op = typed.Input
		case *logical.LogicalSort:
			op = typed.Input
		case *logical.LogicalLimit:
			op = typed.Input
		case *logical.LogicalDistinct:
			op = typed.Input
		default:
			return nil
		}
	}
	return nil
}

func cteScanCorrelation(scan *logical.LogicalScan) string {
	if scan == nil {
		return ""
	}
	if scan.Binding != "" {
		return scan.Binding
	}
	if scan.Alias != "" {
		return scan.Alias
	}
	return scan.Table
}

func cteSortQualifierMatchesScan(qualifier string, scan *logical.LogicalScan) bool {
	if qualifier == "" || scan == nil {
		return false
	}
	return (scan.Binding != "" && unicode15.EqualFold(qualifier, scan.Binding)) ||
		(scan.Alias != "" && unicode15.EqualFold(qualifier, scan.Alias)) ||
		unicode15.EqualFold(qualifier, scan.Table)
}
