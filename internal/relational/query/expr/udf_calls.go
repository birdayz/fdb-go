// Portions derived from FoundationDB Record Layer (ExpressionVisitor.java,
// SemanticAnalyzer.java, SemanticException.java, BaseVisitor.java,
// and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package expr

import (
	"errors"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/functions"
	"fdb.dev/internal/relational/relapi"
)

// expandMacroCall binds a macro's parameters to the walked arguments of a call
// (names is nil for a positional one) and expands its body.
func (r *Resolver) expandMacroCall(macro *values.MacroFunction, name string, args []values.Value, names []string) (values.Value, error) {
	var err error
	// UserDefinedFunctionCatalog.lookup's validateCall: an argument naming no
	// parameter, a missing parameter without a default, or too many arguments
	// is no such function.
	notFound := api.NewErrorf(api.ErrCodeUndefinedFunction, "could not find function '%s'", name)
	byName := map[string]values.Value{}
	if names != nil {
		if !macro.HasNamedParameters() {
			return nil, notFound
		}
		for i, n := range names {
			if macro.ParamIndex(n) < 0 {
				return nil, notFound
			}
			byName[n] = args[i]
		}
	} else if len(args) > len(macro.Params) {
		return nil, notFound
	}
	bound := make([]values.Value, len(macro.Params))
	for i, param := range macro.Params {
		arg, given := byName[macro.ParamNames[i]]
		if names == nil && i < len(args) {
			arg, given = args[i], true
		}
		if !given {
			if macro.Defaults[i] == nil {
				return nil, notFound
			}
			bound[i] = macro.Defaults[i]
			continue
		}
		var flat values.Value
		if flat, err = functions.FlattenRecordWithOneField(arg); err != nil {
			return nil, err
		}
		if bound[i], err = promoteFunctionArgument(flat, param.FlowedType()); err != nil {
			return nil, err
		}
	}
	v, err := macro.Expand(bound)
	if err != nil {
		return nil, err
	}
	return r.lowerMacroBody(v)
}

// SQLFunctionArgument names the call a SQL function's expansion binds each
// argument with: `"$SQL_FUNCTION_ARGUMENT"(arg, CAST(NULL AS declared))`.
const SQLFunctionArgument = "$SQL_FUNCTION_ARGUMENT"

// SQLFunctionBody prefixes the alias a SQL function's expansion gives the
// function's body, whose columns are named as Java's function call names
// them (query.QuantifierColumnNames).
const SQLFunctionBody = "$SQL_FUNCTION_BODY_"

// sqlFunctionArgumentValue is the SQL function argument call: it promotes its first
// walked argument to the type of its second, the CAST(NULL AS declared type).
func sqlFunctionArgumentValue(args []values.Value) (values.Value, error) {
	if len(args) != 2 {
		return nil, api.NewError(api.ErrCodeInternalError, "malformed SQL function argument")
	}
	return promoteFunctionArgument(args[0], args[1].Type())
}

// promoteFunctionArgument is CatalogedFunction.promoteArgumentValueIfNeeded.
func promoteFunctionArgument(arg values.Value, target values.Type) (values.Value, error) {
	from := arg.Type()
	needed, ok := values.IsPromotionNeeded(from, target)
	if !ok {
		return nil, api.NewError(api.ErrCodeCannotConvertType, incompatibleTypeMessage)
	}
	if !needed {
		return arg, nil
	}
	if !values.IsPromotable(from, target) {
		return nil, api.NewError(api.ErrCodeInvalidArgumentForFunction,
			"The function is not defined for the given argument types argument type doesn't match with function definition")
	}
	if from != nil && from.Equals(target) {
		return arg, nil
	}
	return values.NewPromoteValue(arg, target), nil
}

// incompatibleTypeMessage is SemanticException INCOMPATIBLE_TYPE's text.
const incompatibleTypeMessage = "A value cannot be assigned to a variable because the type of the value does not match the type of the variable and cannot be promoted to the type of the variable."

// cardinalityValue is CARDINALITY over the walked arguments.
func cardinalityValue(args []values.Value) (values.Value, error) {
	if len(args) != 1 {
		return nil, api.NewErrorf(api.ErrCodeCannotConvertType,
			"CARDINALITY takes exactly one argument, got %d", len(args))
	}
	arg := args[0]
	if arg == nil || !values.IsArray(arg.Type()) {
		// Java: SemanticException.check(isArray(), INCOMPATIBLE_TYPE,
		// "The argument of CARDINALITY() must be an array expression.").
		// The SQL layer surfaces that as CANNOT_CONVERT_TYPE (22000).
		return nil, api.NewErrorf(api.ErrCodeCannotConvertType,
			"the argument of CARDINALITY() must be an array expression")
	}
	return values.NewCardinalityValue(arg), nil
}

// windowEfSearchOption is the call-site option OPTIONS ef_search sets.
const windowEfSearchOption = "hnswEfSearch"

// rowNumberValue encapsulates ROW_NUMBER over the walked window: the sort check
// comes after every option value is parsed, then a repeated option is refused as
// the options are collected, and each is coerced to its declared type.
func rowNumberValue(partitions []values.Value, ordering []values.WindowOrderingPart, efSearch []any, unsupportedSort bool) (values.Value, error) {
	if unsupportedSort {
		return nil, api.NewError(api.ErrCodeUnsupportedSort, "provided sort specification not supported with window function")
	}
	builder := values.NewCallSiteOptionsBuilder()
	for _, raw := range efSearch {
		if err := builder.PutRaw(windowEfSearchOption, raw); err != nil {
			return nil, callSiteOptionError(err)
		}
	}
	rowNumber, err := values.EncapsulateRowNumber(values.PositionalCallSite().
		WithWindow(values.WindowSpecification{Partitioning: partitions, Ordering: ordering}).
		WithOptions(builder.Build()))
	if err != nil {
		return nil, callSiteOptionError(err)
	}
	return rowNumber, nil
}

// callSiteOptionError renders a call-site option failure as the SQL layer
// renders its SemanticException: the error code's text, then the detail.
func callSiteOptionError(err error) error {
	var option *values.CallSiteOptionError
	if !errors.As(err, &option) {
		return err
	}
	switch option.Code {
	case values.CallSiteIncompatibleType:
		return api.NewError(api.ErrCodeCannotConvertType, incompatibleTypeMessage+" "+option.Detail)
	case values.CallSiteFunctionUndefined:
		return api.NewError(api.ErrCodeInvalidArgumentForFunction,
			"The function is not defined for the given argument types "+option.Detail)
	}
	return err
}
