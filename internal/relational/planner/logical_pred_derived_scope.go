// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// SemanticAnalyzer.java, LogicalOperator.java, CountValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"errors"
	"maps"
	"strings"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/relapi"
	recordlayer "fdb.dev/pkg/recordlayer"
)

// exactVirtualScopeSource projects the exact result row of a logical body into
// the semantic scope representation used while resolving an enclosing query.
// This is the bridge for computed derived-table and CTE columns: their type is
// owned by the resolved Value in the body, not by any catalog column that a
// parse-tree-only derivation could copy.
//
// preferredNames is the body's SQL output-name authority. ExactLogicalResultType
// also carries names, but it deliberately normalizes logical projection labels;
// retaining the parsed names here preserves quoted output aliases at the
// semantic boundary. A width disagreement declines instead of pairing a type
// with the wrong output slot.
func exactVirtualScopeSource(
	alias string,
	op logical.LogicalOperator,
	md *recordlayer.RecordMetaData,
	preferredNames []string,
	cteScopes map[string]semantic.ScopeSource,
) (semantic.ScopeSource, bool) {
	if alias == "" || op == nil || md == nil {
		return semantic.ScopeSource{}, false
	}
	typ, err := query.ExactLogicalResultTypeWithCTEs(op, md, cteRegistryFromScopes(cteScopes))
	if err != nil {
		return semantic.ScopeSource{}, false
	}
	return virtualScopeSourceFromResultType(alias, op, md, typ, preferredNames, cteScopes)
}

func virtualScopeSourceFromResultType(
	alias string,
	op logical.LogicalOperator,
	md *recordlayer.RecordMetaData,
	typ values.Type,
	preferredNames []string,
	cteScopes map[string]semantic.ScopeSource,
) (semantic.ScopeSource, bool) {
	record, ok := typ.(*values.RecordType)
	if !ok || record == nil {
		return semantic.ScopeSource{}, false
	}
	if len(preferredNames) > 0 && len(preferredNames) != len(record.Fields) {
		return semantic.ScopeSource{}, false
	}
	// With no parsed projection to take names from — `SELECT *` has none — the
	// labels come from the derivation's own label authority, NOT from the exact
	// row's field names. A join row qualifies every leg column with its source
	// alias so the executor's row map can tell A.K from B.K; those are datum
	// keys. Publishing them here made `WITH d AS (SELECT * FROM a, b) SELECT
	// d.aid FROM d` fail with 42703, because the scope had registered a column
	// named A.AID under source D.
	//
	// A width disagreement declines rather than pairing a label with the wrong
	// slot, the same rule preferredNames follows.
	// preferredNames are a CTE's column list, which the statement wrote.
	var labels []query.OutputLabel
	for _, name := range preferredNames {
		labels = append(labels, query.OutputLabel{Name: name, Authored: true})
	}
	if len(labels) == 0 {
		derived, labelErr := query.ExactLogicalOutputLabelsAuthored(op, md, cteRegistryFromScopes(cteScopes))
		if labelErr != nil || len(derived) != len(record.Fields) {
			return semantic.ScopeSource{}, false
		}
		labels = derived
	}
	// A SQL function call reads its body through a quantifier
	// (SemanticAnalyzer.resolveTableFunction). Only the SQL names change: a
	// body whose labels are its row keeps them as its flowed layout.
	var rowLabels []query.OutputLabel
	if strings.HasPrefix(alias, expr.SQLFunctionBody) {
		names := query.QuantifierColumnNames(query.OutputLabelNames(labels))
		for i := range labels {
			if names[i] != labels[i].Name {
				if rowLabels == nil {
					rowLabels = append([]query.OutputLabel(nil), labels...)
				}
				labels[i] = query.OutputLabel{Name: names[i], Authored: true}
			}
		}
	}
	columns := make([]semantic.Column, len(record.Fields))
	// The FLOWED layout is the exact row itself, field names included: the
	// names the plan flows are the names this source's quantified object must
	// state, or the scope and the plan disagree about one row. A projection
	// over a join names a repeated bare leaf by its qualified datum key
	// (GA.G beside G) and a record constructor names a repeated output by the
	// name-addressability suffix (K, K_2); the exact derivation of a
	// PROJECTION or an AGGREGATE mirrors the record constructor the body
	// flows, and only there is it stated as the layout. A projection-less
	// join's exact type names its fields by the leg-qualified datum keys of
	// the retired row map (A.AID), which is not the row the executor's
	// positional merge flows, so such a body keeps the SQL labels as its only
	// row — the behaviour every read of it had before — rather than a layout
	// no binding declares. Publishing the SQL labels
	// as the layout instead made every read bound to the quantified object —
	// a WHERE, a sort key, an aggregate key or operand over a unique column of
	// such a body — refused at execution as `edge lookup U: read as
	// RECORD(G,G,W), declared RECORD(GA.G,G,W)` or as an undeclared binding,
	// where the projection the translator inlines answered. The SQL labels
	// stay the columns exposed for resolution, so a read that spells a
	// repeated name is ambiguous (42702) and a unique name resolves to its
	// position; a column whose label and flowed name differ is, by that same
	// rule, never resolved by name.
	var flowed []semantic.Column
	recordFlowed := bodyFlowsARecordConstructor(op)
	if recordFlowed || rowLabels != nil {
		flowed = make([]semantic.Column, len(record.Fields))
	}
	for i, field := range record.Fields {
		name := field.Name
		if len(labels) > 0 {
			name = labels[i].Name
		}
		column, exact := semanticColumnFromExactType(name, field.FieldType)
		if !exact {
			return semantic.ScopeSource{}, false
		}
		column.SQLAuthored = len(labels) > 0 && labels[i].Authored
		columns[i] = column
		if flowed != nil {
			flowed[i] = column
			if recordFlowed {
				flowed[i].Id = semantic.FromNormalized(field.Name)
			} else {
				flowed[i].Id = semantic.FromNormalized(rowLabels[i].Name)
			}
		}
	}
	aliasID := semantic.FromNormalized(alias)
	source := semantic.ScopeSource{
		Table: &semantic.StaticTable{
			TableName:    semantic.FromSegments([]string{alias}, false),
			TableColumns: columns,
		},
		Alias:           aliasID,
		CorrelationName: aliasID.Name(),
	}
	if flowed != nil {
		source.FlowedColumns = flowed
		source.FlowedNullable = record.Nullable
	}
	return source, true
}

// bodyFlowsARecordConstructor reports whether a body's row is a record
// constructor's — a projection or an aggregate at the top, under the
// row-preserving wrappers (filter, sort, limit, distinct) — so that the exact
// type's field names are the names the executor emits and may be stated as the
// source's flowed layout. A join, a scan or a set operation at the top flows a
// row the exact type does not name the same way.
func bodyFlowsARecordConstructor(op logical.LogicalOperator) bool {
	for {
		switch typed := op.(type) {
		case *logical.LogicalFilter:
			op = typed.Input
		case *logical.LogicalSort:
			op = typed.Input
		case *logical.LogicalLimit:
			op = typed.Input
		case *logical.LogicalDistinct:
			op = typed.Input
		case *logical.LogicalUnion:
			// A union flows its FIRST leg's row: the translator aligns every
			// other leg onto it (RFC-242), so the first leg's constructor is
			// the row the union emits.
			if len(typed.Inputs) == 0 {
				return false
			}
			op = typed.Inputs[0]
		case *logical.LogicalProject, *logical.LogicalAggregate:
			return true
		default:
			return false
		}
	}
}

// buildExactScopeSourceOrBodyError publishes a built body's exact schema
// while keeping construction errors distinct from unrepresentable rows.
//
// A body that BUILDS but whose row semantic.Column cannot carry losslessly is a
// DECLINE: nothing is wrong with the query, this derivation just has nothing to
// publish, and the caller has a fallback.
//
// A body that does not BUILD is a user error about the body itself — an
// ambiguous or unknown column inside the CTE. Swallowing that into a decline
// replaces the body's own 42702/42703 with the reader's generic "cannot resolve
// the join's sources" 0AF00: a worse message for a real mistake, and one that
// names the wrong query.
func buildExactScopeSourceOrBodyError(
	md *recordlayer.RecordMetaData,
	templateName string,
	alias string,
	sq *selectQuery,
	cteScopes map[string]semantic.ScopeSource,
	preferredNames []string,
) (semantic.ScopeSource, bool, error) {
	if sq == nil {
		return semantic.ScopeSource{}, false, nil
	}
	op, err := buildLogicalPlanForSelectWithCTECatalog(
		sq, md, templateName, cteScopes, nil,
	)
	if err != nil {
		return semantic.ScopeSource{}, false, err
	}
	if op == nil {
		return semantic.ScopeSource{}, false, nil
	}
	src, ok := exactVirtualScopeSource(alias, op, md, preferredNames, cteScopes)
	return src, ok, nil
}

// boundDerivedSource converts a completed body without rebuilding its query.
// The owning visitor retains the defining environment and publishes projection
// labels before this boundary. Promotion metadata follows the same bound tree.
func boundDerivedSource(md *recordlayer.RecordMetaData, alias, binding string, body logical.LogicalOperator, cteScopes map[string]semantic.ScopeSource) (semantic.ScopeSource, error) {
	if body == nil {
		return semantic.ScopeSource{}, api.NewErrorf(api.ErrCodeUnsupportedQuery, "derived source %q has no prepared logical body", alias)
	}
	rows := cteRegistryFromScopes(cteScopes)
	typ, err := query.ExactLogicalResultTypeWithCTEs(body, md, rows)
	if err != nil {
		typ, err = query.LogicalResultTypeAfterUnionPromotionWithCTEs(body, md, rows)
		if err != nil {
			return semantic.ScopeSource{}, derivedBodyError(body, md, err)
		}
	}
	source, exact := virtualScopeSourceFromResultType(alias, body, md, typ, nil, cteScopes)
	if !exact {
		return semantic.ScopeSource{}, api.NewErrorf(api.ErrCodeUnsupportedQuery, "derived source %q has no representable exact semantic schema", alias)
	}
	aliasID := semantic.FromNormalized(alias)
	return cteSourceAs(source, aliasID, bindingOrAlias(binding, aliasID)), nil
}

// derivedBodyError is the error of a derived body that has no exact row. The
// derivation's own error carries no SQLSTATE; when the body reads a table the
// catalog lacks, Java's UNDEFINED_TABLE is what it raised on visiting that FROM
// item, and it is what the top-level SELECT reports.
func derivedBodyError(body logical.LogicalOperator, md *recordlayer.RecordMetaData, err error) error {
	var apiErr *api.Error
	if errors.As(err, &apiErr) {
		return err
	}
	if table, missing := missingScanTable(body, md); missing {
		return api.NewErrorf(api.ErrCodeUndefinedTable, "table %q does not exist", table)
	}
	return err
}

// missingScanTable is the first unqualified catalog table that op scans and the
// catalog lacks. A qualified one is left to resolveQualifiedTableNames, which
// strips the template; a scan of a CTE reads its producer.
func missingScanTable(op logical.LogicalOperator, md *recordlayer.RecordMetaData) (string, bool) {
	if op == nil || md == nil {
		return "", false
	}
	if scan, ok := op.(*logical.LogicalScan); ok && scan.Source.Producer() == nil &&
		len(scan.TablePath) <= 1 && md.GetRecordType(scan.Table) == nil {
		return scan.Table, true
	}
	for _, child := range op.Children() {
		if table, missing := missingScanTable(child, md); missing {
			return table, true
		}
	}
	return "", false
}

// buildDerivedTableSourceWithCTEsChecked preserves body errors separately from
// an exact row that the semantic column representation cannot carry.
func buildDerivedTableSourceWithCTEsChecked(
	md *recordlayer.RecordMetaData,
	alias string,
	inner antlrgen.IQueryContext,
	templateName string,
	cteScopes map[string]semantic.ScopeSource,
) (semantic.ScopeSource, error) {
	if md == nil || alias == "" || inner == nil {
		return semantic.ScopeSource{}, api.NewError(api.ErrCodeUnsupportedQuery, "derived source has no exact semantic schema")
	}
	visitor := NewPlanVisitorWithTemplate(md, templateName)
	visitor.cteScopes = maps.Clone(cteScopes)
	visitor.cteProducers = *cteRegistryFromScopes(cteScopes)
	op, err := visitor.buildCTEBodyQuery(inner)
	if err != nil {
		return semantic.ScopeSource{}, err
	}
	return boundDerivedSource(md, alias, "", op, cteScopes)
}
