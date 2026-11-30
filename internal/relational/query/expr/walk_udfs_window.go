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
	"fmt"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/functions"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
)

// walkUserDefinedScalarFunction handles `name '(' args ')'` calls whose
// name is a bare ID (the grammar's UserDefinedScalarFunctionCall). The
// bare-name built-ins, including CARDINALITY and TEXT_CONTAINS_*, parse here
// rather than as ScalarFunctionCall because they are not in the grammar's
// `scalarFunctionName` keyword set. This is the
// single by-name built-in dispatch gate — a
// recognised name builds its dedicated Value; everything else declines so
// the caller falls back. A quoted name (`"cardinality"`) is a deliberate
// user-defined reference, not the built-in, so only the unquoted ID form
// is matched.
func (r *Resolver) walkUserDefinedScalarFunction(udf *antlrgen.UserDefinedScalarFunctionCallContext) (values.Value, error) {
	if udf == nil {
		return nil, fmt.Errorf("expr.walkUserDefinedScalarFunction: nil")
	}
	nameCtx := udf.UserDefinedScalarFunctionName()
	if nameCtx == nil {
		return nil, &UnsupportedExpressionShapeError{Shape: "UserDefinedScalarFunctionCall without name"}
	}
	nameNode, ok := nameCtx.(*antlrgen.UserDefinedScalarFunctionNameContext)
	if ok && nameNode.DOUBLE_QUOTE_ID() != nil && nameNode.GetText() == `"`+SQLFunctionArgument+`"` {
		return r.walkSQLFunctionArgument(udf.NamedOrUnnamedFunctionArgs())
	}
	if ok && !(nameNode.ID() != nil && unicode15.EqualFold(nameNode.ID().GetText(), "CARDINALITY")) {
		if v, isMacro, err := r.walkMacroCall(udf); isMacro || err != nil {
			return v, err
		}
	}
	if !ok || nameNode.ID() == nil {
		// Quoted (DOUBLE_QUOTE_ID) or otherwise non-bare — not a built-in.
		return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("user-defined scalar function %q", nameCtx.GetText())}
	}
	name := unicode15.ToUpperString(nameNode.ID().GetText())
	if typ, ok := textFunctionType(name); ok {
		return r.walkTextFunction(name, typ, udf.NamedOrUnnamedFunctionArgs())
	}
	switch name {
	case "CARDINALITY":
		return r.walkCardinality(udf.NamedOrUnnamedFunctionArgs())
	}
	return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("user-defined scalar function %q (not a built-in)", name)}
}

// walkMacroCall is a call of a schema macro function: its body with the
// arguments, promoted to the parameter types, substituted (Java's
// UserDefinedMacroFunction.encapsulate). ok is false when name is no macro.
func (r *Resolver) walkMacroCall(udf *antlrgen.UserDefinedScalarFunctionCallContext) (values.Value, bool, error) {
	lookup, isLookup := r.analyzer.Catalog().(MacroLookup)
	if !isLookup {
		return nil, false, nil
	}
	name := functions.NormalizeIdentifier(udf.UserDefinedScalarFunctionName().GetText())
	macro, err := lookup.LookupMacro(name)
	if err != nil || macro == nil {
		return nil, false, err
	}
	args, names, err := r.walkNamedOrUnnamedFunctionArgs(udf.NamedOrUnnamedFunctionArgs())
	if err != nil {
		return nil, true, err
	}
	v, err := r.expandMacroCall(macro, name, args, names)
	return v, true, err
}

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

// walkNamedOrUnnamedFunctionArgs is visitNamedOrUnnamedFunctionArgs: the
// arguments in call order, with their normalized names for a named call (nil
// for a positional one). A name given twice is a syntax error.
func (r *Resolver) walkNamedOrUnnamedFunctionArgs(ctx antlrgen.INamedOrUnnamedFunctionArgsContext) ([]values.Value, []string, error) {
	if ctx == nil {
		return []values.Value{}, nil, nil
	}
	named := ctx.AllNamedFunctionArg()
	if len(named) == 0 {
		args, err := r.walkFunctionArgList(ctx.AllFunctionArg())
		return args, nil, err
	}
	args := make([]values.Value, 0, len(named))
	names := make([]string, 0, len(named))
	for _, na := range named {
		v, err := r.walkExpressionInner(na.GetValue(), posOperand)
		if err != nil {
			return nil, nil, err
		}
		args = append(args, v)
		names = append(names, semantic.FromUidContext(na.GetKey(), false).Name())
	}
	if err := DuplicateArgumentNamesError(names); err != nil {
		return nil, nil, err
	}
	return args, names, nil
}

// positionalFunctionArgs is a built-in's argument list: a built-in validates
// arity only and SemanticAnalyzer.resolveFunction re-wraps the values as
// positional (withArguments), so a named call's names are dropped.
func (r *Resolver) positionalFunctionArgs(ctx antlrgen.INamedOrUnnamedFunctionArgsContext) ([]values.Value, error) {
	args, _, err := r.walkNamedOrUnnamedFunctionArgs(ctx)
	return args, err
}

// SQLFunctionArgument names the call a SQL function's expansion binds each
// argument with: `"$SQL_FUNCTION_ARGUMENT"(arg, CAST(NULL AS declared))`.
const SQLFunctionArgument = "$SQL_FUNCTION_ARGUMENT"

// SQLFunctionBody prefixes the alias a SQL function's expansion gives the
// function's body, whose columns are named as Java's function call names
// them (query.QuantifierColumnNames).
const SQLFunctionBody = "$SQL_FUNCTION_BODY_"

// walkSQLFunctionArgument is Java's promoteArgumentValueIfNeeded: the argument
// promoted to its parameter's declared type, or 42883.
func (r *Resolver) walkSQLFunctionArgument(fa antlrgen.INamedOrUnnamedFunctionArgsContext) (values.Value, error) {
	args, err := r.positionalFunctionArgs(fa)
	if err != nil {
		return nil, err
	}
	return sqlFunctionArgumentValue(args)
}

// sqlFunctionArgumentValue is walkSQLFunctionArgument over the walked arguments.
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

// walkCardinality builds the dedicated CardinalityValue for
// `CARDINALITY(arr)`. Mirrors Java's CardinalityFn.encapsulateInternal:
// arity exactly 1, and the argument must be array-typed (Java's ctor
// asserts childValue.getResultType().isArray() → INCOMPATIBLE_TYPE). The
// array-type check lives here — the earliest point with the resolved
// argument Type and access to the SQLSTATE error codes — and raises
// CANNOT_CONVERT_TYPE (22000) for a non-array argument, matching the
// arrays-cardinality.yamsql expectation (SELECT CARDINALITY("id") /
// CARDINALITY(1) → CANNOT_CONVERT_TYPE). The result is a dedicated
// CardinalityValue, NOT a generic ScalarFunctionValue: CARDINALITY needs
// its own nullable-INT typing and array validation.
func (r *Resolver) walkCardinality(fa antlrgen.INamedOrUnnamedFunctionArgsContext) (values.Value, error) {
	args, err := r.positionalFunctionArgs(fa)
	if err != nil {
		return nil, err
	}
	return cardinalityValue(args)
}

// cardinalityValue is walkCardinality over the walked arguments.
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

// walkFunctionArgs walks a FunctionArgs context into the resolved
// argument Value list, recursing each arg through WalkExpression so
// nested expressions compose. Shared by the by-name built-in dispatch.
func (r *Resolver) walkFunctionArgs(fa antlrgen.IFunctionArgsContext) ([]values.Value, error) {
	if fa == nil {
		return []values.Value{}, nil
	}
	fac, ok := fa.(*antlrgen.FunctionArgsContext)
	if !ok {
		return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("FunctionArgs ctx %T", fa)}
	}
	return r.walkFunctionArgList(fac.AllFunctionArg())
}

// walkFunctionArgList walks positional arguments in order.
func (r *Resolver) walkFunctionArgList(list []antlrgen.IFunctionArgContext) ([]values.Value, error) {
	args := []values.Value{}
	for _, arg := range list {
		argCtx, ok := arg.(*antlrgen.FunctionArgContext)
		if !ok {
			return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("FunctionArg ctx %T", arg)}
		}
		if argCtx.Expression() == nil {
			return nil, &UnsupportedExpressionShapeError{Shape: "FunctionArg without Expression"}
		}
		v, err := r.walkExpressionInner(argCtx.Expression(), posOperand)
		if err != nil {
			return nil, err
		}
		args = append(args, v)
	}
	return args, nil
}

// walkNonAggregateWindowedFunction builds a RowNumberValue from
//
//	ROW_NUMBER() OVER (PARTITION BY ... ORDER BY <distance>(field, q) [OPTIONS ef_search = N])
//
// Mirrors Java's ExpressionVisitor.visitNonAggregateWindowedFunction /
// visitOverClause. Only ROW_NUMBER is wired: Java implements the vector
// K-NN window function exclusively via ROW_NUMBER (RANK is index-only via a
// rank index; LAG/LEAD have no value class). The ORDER BY expression becomes
// the row-number argument (the distance value); PARTITION BY columns become
// the partitioning values; OPTIONS ef_search threads the HNSW search knob.
func (r *Resolver) walkNonAggregateWindowedFunction(fc *antlrgen.NonAggregateFunctionCallContext) (values.Value, error) {
	wfc, ok := fc.NonAggregateWindowedFunction().(*antlrgen.NonAggregateWindowedFunctionContext)
	if !ok || wfc == nil {
		return nil, &UnsupportedExpressionShapeError{Shape: "malformed non-aggregate windowed function"}
	}
	if wfc.ROW_NUMBER() == nil {
		fn := ""
		if wfc.GetFunctionName() != nil {
			fn = wfc.GetFunctionName().GetText()
		}
		return nil, &UnsupportedExpressionShapeError{
			Shape: fmt.Sprintf("window function %q (only ROW_NUMBER is supported)", fn),
		}
	}
	overc, ok := wfc.OverClause().(*antlrgen.OverClauseContext)
	if !ok || overc == nil {
		return nil, &UnsupportedExpressionShapeError{Shape: "ROW_NUMBER requires an OVER clause"}
	}
	if overc.WindowName() != nil {
		return nil, &UnsupportedExpressionShapeError{Shape: "named window functions not supported"}
	}
	specc, ok := overc.WindowSpec().(*antlrgen.WindowSpecContext)
	if !ok || specc == nil {
		return nil, &UnsupportedExpressionShapeError{Shape: "malformed window specification"}
	}

	// PARTITION BY columns → partitioning values.
	var partitions []values.Value
	if pc, ok := specc.PartitionClause().(*antlrgen.PartitionClauseContext); ok && pc != nil {
		for _, fid := range pc.AllFullId() {
			pv, err := r.walkColumnRef(fid)
			if err != nil {
				return nil, err
			}
			partitions = append(partitions, pv)
		}
	}

	// ORDER BY expressions → the row-number argument values (the distance
	// expression for K-NN). Java requires ascending (or unspecified) sort.
	var ordering []values.WindowOrderingPart
	unsupportedSort := false
	if obc, ok := specc.OrderByClause().(*antlrgen.OrderByClauseContext); ok && obc != nil {
		for _, obe := range obc.AllOrderByExpression() {
			obec, ok := obe.(*antlrgen.OrderByExpressionContext)
			if !ok {
				return nil, &UnsupportedExpressionShapeError{Shape: "malformed ORDER BY expression in OVER clause"}
			}
			part := values.WindowOrderingPart{}
			if occ, ok := obec.OrderClause().(*antlrgen.OrderClauseContext); ok && occ != nil && (occ.DESC() != nil || occ.LAST() != nil) {
				unsupportedSort = true
				part.Descending, part.NullsLast = occ.DESC() != nil, occ.LAST() != nil
			}
			av, err := r.walkExpressionEntry(obec.Expression())
			if err != nil {
				return nil, err
			}
			part.Value = av
			ordering = append(ordering, part)
		}
	}

	// OPTIONS: every value is parsed with the OVER clause (visitWindowOption),
	// before the sort check; a repeat is refused as the options are collected
	// (CallSiteArguments.Options.putRaw), and each is coerced to its declared
	// type as row_number is encapsulated.
	var options []any
	if woc, ok := specc.WindowOptionsClause().(*antlrgen.WindowOptionsClauseContext); ok && woc != nil {
		for _, opt := range woc.AllWindowOption() {
			optc, ok := opt.(*antlrgen.WindowOptionContext)
			if !ok || optc.EF_SEARCH() == nil || optc.GetEfSearch() == nil {
				return nil, api.NewErrorf(api.ErrCodeInternalError, "unexpected option %s", opt.GetText())
			}
			raw, err := ParseDecimal(optc.GetEfSearch().GetText())
			if err != nil {
				return nil, err
			}
			options = append(options, raw)
		}
	}
	return rowNumberValue(partitions, ordering, options, unsupportedSort)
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
