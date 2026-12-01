// Portions derived from FoundationDB Record Layer (ExpressionVisitor.java,
// SemanticAnalyzer.java, SemanticException.java, BaseVisitor.java,
// and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package expr

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// caseResultType computes a CASE expression's result type as the common
// supertype (Java's Type.maximumType) of its THEN/ELSE branch values, made
// nullable (a CASE with no matching branch and no ELSE yields NULL). Falls
// back to UnknownType when any branch type is itself unknown or the branches
// cannot be unified — preserving the prior conservative behaviour rather than
// guessing. Without this the result-set column metadata reports UNKNOWN for
// every CASE (Java reports the branch type).
func caseResultType(alternatives []values.Value) values.Type {
	return values.CommonValueType(alternatives)
}
