// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// SemanticAnalyzer.java, LogicalOperator.java, CountValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"fmt"

	"fdb.dev/internal/recordlayer/query/plan/cascades/properties"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/relapi"
	recordlayer "fdb.dev/pkg/recordlayer"
)

func (p *subqueryClause) BuildScalar(q antlrgen.IQueryContext) (values.CorrelationIdentifier, values.Type, error) {
	if q == nil {
		return values.CorrelationIdentifier{}, values.UnknownType, fmt.Errorf("scalar subquery: nil query context")
	}
	visitor, err := p.newSubqueryVisitor()
	if err != nil {
		return values.CorrelationIdentifier{}, values.UnknownType, err
	}
	parent := visitor.enclosingScope
	innerOp, err := visitor.VisitQuery(q)
	if err != nil {
		return values.CorrelationIdentifier{}, values.UnknownType, err
	}
	if innerOp != nil {
		// Resolve the scalar Main's FROM paths before wrapping outer CTE
		// definitions around it. Running the mutation passes over the wrapper
		// rewrites names inside those definitions as if they belonged to this
		// query block, which strands genuine outer correlations in nested CTEs.
		templateName := p.effectiveTemplateName()
		if err := demoteQualifiedTableUnnest(innerOp, templateName, p.md); err != nil {
			return values.CorrelationIdentifier{}, values.UnknownType, err
		}
		if err := rejectAtOrdinalityOnTable(innerOp, p.md); err != nil {
			return values.CorrelationIdentifier{}, values.UnknownType, err
		}
		if err := resolveQualifiedTableNames(innerOp, templateName); err != nil {
			return values.CorrelationIdentifier{}, values.UnknownType, err
		}
		logical.BindCTESources(innerOp, p.cteProducers)
		// Validation runs after wrapping so a scan of an outer CTE is known to
		// be a CTE, while a genuinely missing scalar source still carries 42F01
		// back through DML instead of becoming a generic translation failure.
		if err := validateTablesAndColumns(innerOp, p.md); err != nil {
			return values.CorrelationIdentifier{}, values.UnknownType, err
		}
	}
	if innerOp == nil {
		return values.CorrelationIdentifier{}, values.UnknownType, api.NewError(api.ErrCodeUnsupportedQuery, "scalar query has no logical plan")
	}
	if err = validateScalarSubqueryOutputArity(innerOp, p.md); err != nil {
		return values.CorrelationIdentifier{}, values.UnknownType, err
	}
	_, err = scalarSubqueryOutputTypeChecked(innerOp)
	if err != nil {
		return values.CorrelationIdentifier{}, values.UnknownType, err
	}
	exact, err := query.ExactLogicalResultType(innerOp, p.md)
	if err != nil {
		return values.CorrelationIdentifier{}, values.UnknownType, err
	}
	row, ok := exact.(*values.RecordType)
	if !ok || len(row.Fields) != 1 {
		return values.CorrelationIdentifier{}, values.UnknownType, api.NewError(api.ErrCodeSyntaxError, "scalar subquery must return exactly one column")
	}
	// Empty input produces SQL NULL even for a selected NOT NULL field.
	outputType := values.WithNullability(row.Fields[0].FieldType, true)
	bound, err := newBoundQuery(innerOp, parent)
	if err != nil {
		return values.CorrelationIdentifier{}, values.UnknownType, err
	}
	// Correlation is already known from the bound graph. Translation here
	// supplies the scalar cardinality proof, not a second classification path.
	ref, _, err := query.TranslateSubqueryToCascades(innerOp, p.md)
	if err != nil {
		return values.CorrelationIdentifier{}, values.UnknownType, err
	}
	if ref == nil {
		return values.CorrelationIdentifier{}, values.UnknownType, api.NewError(api.ErrCodeUnsupportedQuery, "scalar query has no relational expression")
	}
	alias := p.mintSubqueryAlias()
	if bound.correlated() {
		maximum := properties.ProvenCardinalitiesOf(ref.Get()).GetMaxCardinality()
		p.correlatedScalarSubqueries = append(p.correlatedScalarSubqueries, logical.CorrelatedScalarSubquery{
			Alias: alias, InnerPlan: innerOp, InnerAlias: p.mintSubqueryAlias().Name(), ScalarCol: row.Fields[0].Name,
			// The complete query retains written pagination. The existing
			// scalar barrier checks the resulting stream, never its input.
			StrictSingle: maximum.IsUnknown() || maximum.Value() > 1,
		})
	} else {
		p.scalarSubqueries = append(p.scalarSubqueries, logical.ScalarSubquery{Alias: alias, Plan: innerOp})
	}
	return alias, outputType, nil
}

// validateScalarSubqueryOutputArity enforces the scalar query's SQL output
// contract before its value is admitted into an enclosing exact projection.
// In particular, a two-column inner projection must report the semantic 42601
// rather than first becoming an UNKNOWN ScalarSubqueryValue and failing the
// outer projection's exact-type constructor with a generic 0AF00.
func validateScalarSubqueryOutputArity(op logical.LogicalOperator, md *recordlayer.RecordMetaData) error {
	if exact, exactErr := query.ExactLogicalResultType(op, md); exactErr == nil {
		if record, ok := exact.(*values.RecordType); ok && len(record.Fields) != 1 {
			return api.NewErrorf(api.ErrCodeSyntaxError,
				"scalar subquery must return exactly one column, got %d", len(record.Fields))
		}
		return nil
	}
	// Exact type derivation may itself be unavailable for a deliberately
	// underivable value. The logical output projection still states its arity,
	// so retain the semantic check without treating a failed type derivation as
	// permission to manufacture a type.
	if width, ok := scalarSubqueryStructuralOutputArity(op); ok && width != 1 {
		return api.NewErrorf(api.ErrCodeSyntaxError,
			"scalar subquery must return exactly one column, got %d", width)
	}
	return nil
}

func scalarSubqueryStructuralOutputArity(op logical.LogicalOperator) (int, bool) {
	switch typed := op.(type) {
	case *logical.LogicalFilter:
		return scalarSubqueryStructuralOutputArity(typed.Input)
	case *logical.LogicalSort:
		return scalarSubqueryStructuralOutputArity(typed.Input)
	case *logical.LogicalLimit:
		return scalarSubqueryStructuralOutputArity(typed.Input)
	case *logical.LogicalDistinct:
		return scalarSubqueryStructuralOutputArity(typed.Input)
	case *logical.LogicalCTE:
		return scalarSubqueryStructuralOutputArity(typed.Main)
	case *logical.LogicalProject:
		return len(typed.Projections), true
	case *logical.LogicalAggregate:
		return len(typed.GroupKeys) + len(typed.Calls), true
	case *logical.LogicalUnion:
		if len(typed.Inputs) > 0 {
			return scalarSubqueryStructuralOutputArity(typed.Inputs[0])
		}
	}
	return 0, false
}

// scalarSubqueryOutputTypeChecked derives the same exact scalar type while
// preserving semantic validation precedence for a known-invalid aggregate
// operand. The aggregate translator has the identical numeric-only gate, but
// scalar plans are translated after their enclosing plan; without this early
// check, UNKNOWN reaches the enclosing exact projection first and masks the
// intended 0A000 with 0AF00.
func scalarSubqueryOutputTypeChecked(op logical.LogicalOperator) (values.Type, error) {
	switch o := op.(type) {
	case *logical.LogicalLimit:
		return scalarSubqueryOutputTypeChecked(o.Input)
	case *logical.LogicalSort:
		return scalarSubqueryOutputTypeChecked(o.Input)
	case *logical.LogicalFilter:
		return scalarSubqueryOutputTypeChecked(o.Input)
	case *logical.LogicalDistinct:
		return scalarSubqueryOutputTypeChecked(o.Input)
	case *logical.LogicalCTE:
		// A declaration envelope places the scalar query in Main and retains
		// the producer separately.  The scalar's output contract is
		// therefore the Main result, not the wrapper node itself.  Omitting
		// this transparent arm discarded the exact aggregate type for
		// `(WITH ... SELECT MIN(...) FROM cte)` and minted an UNKNOWN
		// ScalarSubqueryValue in the enclosing projection.
		return scalarSubqueryOutputTypeChecked(o.Main)
	case *logical.LogicalProject:
		if len(o.Projections) == 1 && len(o.AggregateOutputOrdinals) == 1 {
			if agg := findAggregate(o.Input); agg != nil {
				ordinal := o.AggregateOutputOrdinals[0]
				switch {
				case ordinal >= 0 && ordinal < len(agg.GroupKeys):
					if v := agg.GroupKeys[ordinal].Value; v != nil && v.Type() != nil {
						return v.Type(), nil
					}
				case ordinal >= len(agg.GroupKeys) && ordinal < len(agg.GroupKeys)+len(agg.Calls):
					callIdx := ordinal - len(agg.GroupKeys)
					var operand []values.Value
					if callIdx < len(agg.AggregateOperands) {
						operand = []values.Value{agg.AggregateOperands[callIdx]}
					}
					return aggregateCallOutputTypeChecked(agg.Calls[callIdx], operand)
				}
			}
		}
		if len(o.Projections) == 1 && len(o.ProjectedValues) == 1 && o.ProjectedValues[0] != nil {
			if t := o.ProjectedValues[0].Type(); t != nil {
				return t, nil
			}
		}
		return values.UnknownType, nil
	case *logical.LogicalAggregate:
		if len(o.GroupKeys) == 0 && len(o.Calls) == 1 {
			return aggregateCallOutputTypeChecked(o.Calls[0], o.AggregateOperands)
		}
		return values.UnknownType, nil
	}
	return values.UnknownType, nil
}
