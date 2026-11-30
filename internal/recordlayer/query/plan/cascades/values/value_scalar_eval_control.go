// Portions derived from FoundationDB Record Layer (FieldValue.java,
// CastValue.java, ArithmeticValue.java, PromoteValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2024 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package values

import "fmt"

func evalScalarCoalesce(_ string, args []any) (any, error) {
	// First non-nil argument wins; all nil → nil. Empty argument
	// list also folds to nil so a degenerate `COALESCE()` doesn't
	// error at plan time (the parser rejects zero-arg COALESCE
	// anyway, so this is just a defensive default).
	for _, a := range args {
		if a != nil {
			return a, nil
		}
	}
	return nil, nil
}

func evalScalarNullIf(_ string, args []any) (any, error) {
	// NULLIF(a, b) → NULL when a == b; otherwise a. Compare via
	// nullifEqual so int/float values compare after numeric promotion.
	if len(args) != 2 {
		return nil, nil
	}
	if args[0] == nil {
		return nil, nil
	}
	if args[1] != nil && nullifEqual(args[0], args[1]) {
		return nil, nil
	}
	return args[0], nil
}

func evalScalarIfNull(_ string, args []any) (any, error) {
	// IFNULL(a, b) — `a` if non-null, else `b`. 2-arg COALESCE alias
	// (MySQL/SQLite spelling).
	if len(args) != 2 {
		return nil, nil
	}
	if args[0] != nil {
		return args[0], nil
	}
	return args[1], nil
}

func evalScalarIf(_ string, args []any) (any, error) {
	// IF(cond, then, else) — evaluates condition first; returns
	// `then` if truthy, `else` otherwise. Truthy: non-zero numeric,
	// non-empty string, true bool.
	if len(args) != 3 {
		return nil, nil
	}
	if branch, ok := scalarIfBranch(args[0]); ok {
		return args[branch], nil
	}
	// Unsupported condition type — decline so runtime can error.
	return nil, nil
}

func evalScalarGreatest(name string, args []any) (any, error) {
	return evalScalarExtremum(name, true, args)
}

func evalScalarLeast(name string, args []any) (any, error) {
	return evalScalarExtremum(name, false, args)
}

// evalScalarExtremum is the shared GREATEST / LEAST body.
func evalScalarExtremum(name string, isGreatest bool, args []any) (any, error) {
	// GREATEST/LEAST — Java conformance: any NULL arg → NULL result
	// (Postgres skips, Oracle and Java propagate). Cross-type comparisons
	// error with 22000 CANNOT_CONVERT_TYPE.
	if len(args) == 0 {
		return nil, nil
	}
	best := args[0]
	if best == nil {
		return nil, nil
	}
	for _, a := range args[1:] {
		if a == nil {
			return nil, nil
		}
		cmp, ok := compareScalar(best, a)
		if !ok {
			return nil, &ScalarTypeMismatchError{
				Message: fmt.Sprintf("incompatible types for %s: %T vs %T", name, best, a),
			}
		}
		if (isGreatest && cmp < 0) || (!isGreatest && cmp > 0) {
			best = a
		}
	}
	return best, nil
}
