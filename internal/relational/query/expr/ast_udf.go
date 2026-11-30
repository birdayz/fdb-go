package expr

import (
	"fmt"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/functions"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/unicode15"
)

// walkUserFunctionAST is walkUserDefinedScalarFunction: the call of a bare or
// quoted name. The SQL function's argument binding comes first, then a schema
// macro (CARDINALITY, written bare, is never looked up as one), and then the
// built-ins that parse as a bare-name call. A quoted name is a deliberate
// user-defined reference, so only the bare spelling is a built-in.
func (r *Resolver) walkUserFunctionAST(f *ast.FuncCallExpr) (values.Value, error) {
	name := f.Name()
	if name.Quoted && name.Name == SQLFunctionArgument {
		args, err := r.positionalArgsAST(f.Args())
		if err != nil {
			return nil, err
		}
		return sqlFunctionArgumentValue(args)
	}
	if name.Quoted || !unicode15.EqualFold(name.Name, "CARDINALITY") {
		if v, isMacro, err := r.walkMacroCallAST(f); isMacro || err != nil {
			return v, err
		}
	}
	if name.Quoted {
		return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("user-defined scalar function %q", name.String())}
	}
	upper := unicode15.ToUpperString(name.Name)
	if typ, ok := textFunctionType(upper); ok {
		args, err := r.positionalArgsAST(f.Args())
		if err != nil {
			return nil, err
		}
		return r.textFunctionValue(upper, typ, args)
	}
	if upper == "CARDINALITY" {
		args, err := r.positionalArgsAST(f.Args())
		if err != nil {
			return nil, err
		}
		return cardinalityValue(args)
	}
	return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("user-defined scalar function %q (not a built-in)", upper)}
}

// walkMacroCallAST is walkMacroCall: ok is false when the name is no macro.
func (r *Resolver) walkMacroCallAST(f *ast.FuncCallExpr) (values.Value, bool, error) {
	lookup, isLookup := r.analyzer.Catalog().(MacroLookup)
	if !isLookup {
		return nil, false, nil
	}
	// The lookup name is the identifier as the ANTLR walker reads it from the
	// text of the call: a quoted name verbatim, a bare one in upper case.
	name := functions.NormalizeIdentifier(f.Name().String())
	macro, err := lookup.LookupMacro(name)
	if err != nil || macro == nil {
		return nil, false, err
	}
	args, names, err := r.walkNamedOrUnnamedArgsAST(f.Args())
	if err != nil {
		return nil, true, err
	}
	v, err := r.expandMacroCall(macro, name, args, names)
	return v, true, err
}

// walkNamedOrUnnamedArgsAST is walkNamedOrUnnamedFunctionArgs: the arguments in
// call order, with their normalized names for a named call (nil for a
// positional one). A name given twice is a syntax error.
func (r *Resolver) walkNamedOrUnnamedArgsAST(args []ast.FuncArg) ([]values.Value, []string, error) {
	named := false
	for _, a := range args {
		if _, ok := a.Name(); ok {
			named = true
			break
		}
	}
	out := make([]values.Value, 0, len(args))
	if !named {
		for _, a := range args {
			v, err := r.walkExpressionInnerAST(a.Value(), posOperand)
			if err != nil {
				return nil, nil, err
			}
			out = append(out, v)
		}
		return out, nil, nil
	}
	names := make([]string, 0, len(args))
	for _, a := range args {
		v, err := r.walkExpressionInnerAST(a.Value(), posOperand)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, v)
		key, _ := a.Name()
		names = append(names, semantic.FromIdent(key, false).Name())
	}
	if err := DuplicateArgumentNamesError(names); err != nil {
		return nil, nil, err
	}
	return out, names, nil
}

// positionalArgsAST is positionalFunctionArgs: a built-in validates arity only,
// so a named call's names are dropped.
func (r *Resolver) positionalArgsAST(args []ast.FuncArg) ([]values.Value, error) {
	out, _, err := r.walkNamedOrUnnamedArgsAST(args)
	return out, err
}
