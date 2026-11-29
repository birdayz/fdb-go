// Portions derived from FoundationDB Record Layer (FieldValue.java,
// CastValue.java, ArithmeticValue.java, PromoteValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2024 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package values

import (
	"fmt"
	"time"

	"github.com/google/uuid"

	"fdb.dev/internal/unicode15"
)

// ScalarFunctionValue is a row-scalar function call — `UPPER(name)`,
// `LENGTH(str)`, etc. Args carries the evaluated sub-Values; Name is
// the canonical (UPPER-CASE) function identifier as it appears in the
// catalog. Children returns Args so IsConstantValue / WalkValue
// recurse normally — `UPPER('foo')` is a constant composite and folds
// via EvaluateConstant; `UPPER(name)` is non-constant because the
// FieldValue arg is non-constant.
//
// The supported family is registered in scalarFunctionCatalog (string,
// math, date-part, bit, and null/comparison helpers). The same definition
// selects evaluator dispatch, result typing, and Cascades admission.
type ScalarFunctionValue struct {
	FuncName string
	Args     []Value
	Typ      Type
}

// NewScalarFunctionValue builds a ScalarFunctionValue. The function
// name is upper-cased so callers can pass case-insensitive identifiers.
func NewScalarFunctionValue(name string, typ Type, args ...Value) *ScalarFunctionValue {
	return &ScalarFunctionValue{FuncName: unicode15.ToUpperString(name), Args: args, Typ: typ}
}

func (s *ScalarFunctionValue) Children() []Value {
	if len(s.Args) == 0 {
		return []Value{}
	}
	return s.Args
}
func (*ScalarFunctionValue) Name() string { return "scalarfn" }

// Type returns the scalar function's result Type. Nullability follows Java's
// VariadicFunctionValue for the three functions Java has (:339-376): COALESCE
// is nullable only when every argument is, GREATEST and LEAST when any is.
// Every Go-only function is nullable, since several return NULL on non-NULL
// input.
func (s *ScalarFunctionValue) Type() Type {
	if s.Typ == nil {
		return UnknownType
	}
	switch s.FuncName {
	case "COALESCE":
		for _, a := range s.Args {
			if a != nil && a.Type() != nil && !a.Type().IsNullable() {
				return WithNullability(s.Typ, false)
			}
		}
	case "GREATEST", "LEAST":
		for _, a := range s.Args {
			if a == nil || a.Type() == nil || a.Type().IsNullable() {
				return WithNullability(s.Typ, true)
			}
		}
		return WithNullability(s.Typ, false)
	}
	return WithNullability(s.Typ, true)
}

func (s *ScalarFunctionValue) Evaluate(evalCtx any) (any, error) {
	result, err := s.evaluateUncoerced(evalCtx)
	if err != nil || result == nil {
		return result, err
	}
	return coerceNumericResult(result, s.Type()), nil
}

// evaluateUncoerced applies the function's semantic operator. Evaluate wraps
// its result with the declared-type carrier conversion so a statically DOUBLE
// scalar cannot feed an int64 into downstream arithmetic.
func (s *ScalarFunctionValue) evaluateUncoerced(evalCtx any) (any, error) {
	// COALESCE evaluates EVERY argument, as Java's VariadicFunctionValue.eval
	// does (:115-118): `COALESCE(1, 1/0)` raises the division. The Go-only
	// IFNULL and IF short-circuit: IFNULL stops at its first non-NULL argument
	// and IF evaluates only the taken branch.
	definition, knownFunction := scalarFunctionDefinitionFor(s.FuncName)
	if knownFunction {
		switch definition.operator {
		case scalarFunctionIfNull:
			// IFNULL is strictly two arguments; any other arity declines.
			if len(s.Args) != 2 {
				return nil, nil
			}
			for _, a := range s.Args {
				if a == nil {
					return nil, nil
				}
				av, err := a.Evaluate(evalCtx)
				if err != nil {
					return nil, err
				}
				if av != nil {
					return av, nil
				}
			}
			return nil, nil
		case scalarFunctionIf:
			if len(s.Args) != 3 || s.Args[0] == nil {
				return nil, nil
			}
			cond, err := s.Args[0].Evaluate(evalCtx)
			if err != nil {
				return nil, err
			}
			branch, ok := scalarIfBranch(cond)
			if !ok {
				// Unsupported condition type — decline like the strict arm.
				return nil, nil
			}
			if s.Args[branch] == nil {
				return nil, nil
			}
			return s.Args[branch].Evaluate(evalCtx)
		}
	}
	args := make([]any, len(s.Args))
	for i, a := range s.Args {
		if a == nil {
			return nil, nil
		}
		av, err := a.Evaluate(evalCtx)
		if err != nil {
			return nil, err
		}
		args[i] = av
	}
	if knownFunction && definition.argumentStrategy == scalarFunctionCommonNumericArguments {
		for i := range args {
			args[i] = coerceNumericResult(args[i], s.Type())
		}
	}
	return evalScalarFunctionCtx(s.FuncName, args, evalCtx)
}

// coerceNumericResult keeps a Go carrier aligned with its static numeric type.
// FLOAT computes at float32 precision but uses the row domain's float64
// carrier; DOUBLE widens every integral carrier.
func coerceNumericResult(result any, resultType Type) any {
	if resultType == nil {
		return result
	}
	switch resultType.Code() {
	case TypeCodeDouble:
		if numeric, _, ok := ToFloat64(result); ok {
			return numeric
		}
	case TypeCodeFloat:
		if numeric, ok := toFloat32Operand(result); ok {
			return float64(numeric)
		}
	}
	return result
}

// scalarIfBranch maps an evaluated IF/IIF condition to the argument
// index of the branch to take (1 = then, 2 = else). Truthy: non-zero
// numeric, non-empty string, true bool; NULL takes the else branch
// (SQL §6.30 — NULL is not truthy). Single authority shared with the
// strict evalScalarFunction arm so the two can never diverge.
func scalarIfBranch(cond any) (int, bool) {
	switch v := cond.(type) {
	case bool:
		if v {
			return 1, true
		}
		return 2, true
	case int64:
		if v != 0 {
			return 1, true
		}
		return 2, true
	case float64:
		if v != 0 {
			return 1, true
		}
		return 2, true
	case string:
		if v != "" {
			return 1, true
		}
		return 2, true
	case nil:
		return 2, true
	}
	return 0, false
}

func DependsOnStatementClock(v Value) bool {
	if v == nil {
		return false
	}
	if s, ok := v.(*ScalarFunctionValue); ok {
		if def, known := scalarFunctionDefinitionFor(s.FuncName); known {
			switch def.operator {
			case scalarFunctionStatementTimestamp, scalarFunctionStatementDate:
				return true
			}
		}
	}
	for _, c := range v.Children() {
		if DependsOnStatementClock(c) {
			return true
		}
	}
	return false
}

// scalarArgString renders a scalar-function argument as a string. A UUID flows
// through the value layer as a neutral [16]byte (RFC-162); a bare fmt.Sprintf
// "%v" would print it as a Go array literal ("[85 14 …]"), so string functions
// (CONCAT, SUBSTRING, REPLACE, …) over a UUID column would emit garbage. Render
// it as the canonical 36-char form, matching Java (where a UUID arg is a
// java.util.UUID whose toString() is canonical).
func scalarArgString(a any) string {
	if b, ok := a.([16]byte); ok {
		return uuid.UUID(b).String()
	}
	return fmt.Sprintf("%v", a)
}

// evalScalarFunctionCtx is evalScalarFunction with the evalCtx threaded
// for the statement-clock arms (CURRENT_TIMESTAMP family); every other
// function ignores the context.
func evalScalarFunctionCtx(name string, args []any, evalCtx any) (any, error) {
	definition, ok := scalarFunctionDefinitionFor(name)
	if !ok {
		return nil, nil
	}
	switch definition.operator {
	case scalarFunctionStatementTimestamp:
		return statementTime(evalCtx).Format(timestampLayout), nil
	case scalarFunctionStatementDate:
		return statementTime(evalCtx).Format(dateLayout), nil
	}
	return evalScalarFunction(name, args)
}

// statementTime resolves the statement-stable instant from the evalCtx
// (StatementClock) — every CURRENT_* reference in one statement observes
// the same time, per SQL — falling back to time.Now() for contexts that
// carry no clock.
func statementTime(evalCtx any) time.Time {
	if c, ok := evalCtx.(StatementClock); ok {
		return c.StatementNow().UTC()
	}
	return time.Now().UTC()
}
