// Portions derived from FoundationDB Record Layer (RelOpValue.java,
// SemanticAnalyzer.java, FieldValue.java, CastValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package expr

import (
	"errors"
	"fmt"
	"math"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/relapi"
)

// ResolveArithmetic builds the ArithmeticValue for an arithmetic, bit or
// bitmap operator as Java's ArithmeticValue.encapsulate does
// (values.NewArithmeticValue): the lane is resolved from the operand types,
// and a pair Java refuses is refused with its XX000 and message (a complex
// operand's SemanticException, then the lane's VerifyException).
func (r *Resolver) ResolveArithmetic(op values.ArithmeticOp, left, right values.Value) (values.Value, error) {
	if left == nil || right == nil {
		return nil, fmt.Errorf("expr.ResolveArithmetic: operand is nil")
	}
	v, err := values.NewArithmeticValue(op, left, right)
	if err != nil {
		return nil, arithmeticEncapsulationError(err)
	}
	// Java simplifies arithmetic over a typed NULL constant to NULL without
	// evaluating the other operand.
	if isTypedNullConstant(left) || isTypedNullConstant(right) {
		return values.NewNullValue(values.WithNullability(v.Type(), true)), nil
	}
	return v, nil
}

func isTypedNullConstant(v values.Value) bool {
	t := v.Type()
	if t == nil || t.Code() == values.TypeCodeUnknown || t.Code() == values.TypeCodeNull {
		return false
	}
	lit, ok := values.EvaluateConstant(v)
	return ok && lit == nil
}

// notNullConstant is a row-independent operand whose type rules out NULL, so
// IS [NOT] NULL over it folds without evaluating it, as in Java.
func notNullConstant(v values.Value) bool {
	t := v.Type()
	return t != nil && t.Code() != values.TypeCodeUnknown && !t.IsNullable() && values.IsConstantExpression(v)
}

// arithmeticEncapsulationError is Java's answer to a refused encapsulation:
// both of ArithmeticValue.encapsulate's exceptions reach the client as XX000
// with their message (SemanticException and VerifyException are unmapped
// internal errors there).
func arithmeticEncapsulationError(err error) error {
	var complexOperand *values.ArithmeticComplexOperandError
	var mismatch *values.ArithmeticLaneMismatchError
	if errors.As(err, &complexOperand) || errors.As(err, &mismatch) {
		return api.NewError(api.ErrCodeInternalError, err.Error())
	}
	return err
}

// ResolveCast wraps v in a CastValue with the target type. Rejects
// nil child (programmer error) and Unknown target (use the direct
// Value if the target is genuinely unknown).
func (r *Resolver) ResolveCast(v values.Value, target values.Type) (values.Value, error) {
	if v == nil {
		return nil, fmt.Errorf("expr.ResolveCast: child is nil")
	}
	if target == nil || target.Code() == values.TypeCodeUnknown {
		return nil, fmt.Errorf("expr.ResolveCast: target UnknownType")
	}
	// Java's CastValue.inject (CastValue.java:441-460): a NULL can result in
	// any type, so `CAST(NULL AS T)` is the typed NullValue, not a CastValue
	// over it -- a COALESCE head or a null-strict parent then sees a NULL.
	if _, isNull := v.(*values.NullValue); isNull {
		return values.NewNullValue(target), nil
	}
	// PLAN-TIME pair check (Java resolves the cast operator at
	// construction and fails "No cast defined from X to Y",
	// CastValue.java:480-489) — a per-row rejection alone leaves the
	// empty-table shape silently succeeding. Unknown-typed children keep
	// the runtime dispatch.
	if st := v.Type(); st != nil && st.Code() != values.TypeCodeUnknown {
		if !values.CastTypesDefined(st, target) {
			return nil, api.NewErrorf(api.ErrCodeInvalidCast,
				"No cast defined from %v to %v", st.Code(), target.Code())
		}
	}
	return values.NewCastValue(v, target), nil
}

// ResolveIsNull builds `v IS NULL`. Unary — Comparison.Operand is
// nil (Eval ignores it for unary types).
func (r *Resolver) ResolveIsNull(v values.Value) (predicates.QueryPredicate, error) {
	if v == nil {
		return nil, fmt.Errorf("expr.ResolveIsNull: operand is nil")
	}
	if notNullConstant(v) {
		return predicates.NewConstantPredicate(predicates.TriFalse), nil
	}
	return predicates.NewComparisonPredicate(v, predicates.Comparison{Type: predicates.ComparisonIsNull}), nil
}

// ResolveIsNotNull builds `v IS NOT NULL`. Unary.
func (r *Resolver) ResolveIsNotNull(v values.Value) (predicates.QueryPredicate, error) {
	if v == nil {
		return nil, fmt.Errorf("expr.ResolveIsNotNull: operand is nil")
	}
	if notNullConstant(v) {
		return predicates.NewConstantPredicate(predicates.TriTrue), nil
	}
	return predicates.NewComparisonPredicate(v, predicates.Comparison{Type: predicates.ComparisonIsNotNull}), nil
}

// ResolveAnd combines N predicates via Kleene AND. A single
// predicate returns verbatim (no wrapping); empty list returns
// ConstantPredicate(TRUE) — the AND identity.
func (r *Resolver) ResolveAnd(preds ...predicates.QueryPredicate) predicates.QueryPredicate {
	switch len(preds) {
	case 0:
		return predicates.NewConstantPredicate(predicates.TriTrue)
	case 1:
		return preds[0]
	}
	return predicates.NewAnd(preds...)
}

// ResolveOr combines N predicates via Kleene OR. Empty list returns
// ConstantPredicate(FALSE) — the OR identity. Single predicate
// returns verbatim.
func (r *Resolver) ResolveOr(preds ...predicates.QueryPredicate) predicates.QueryPredicate {
	switch len(preds) {
	case 0:
		return predicates.NewConstantPredicate(predicates.TriFalse)
	case 1:
		return preds[0]
	}
	return predicates.NewOr(preds...)
}

// ResolveNot wraps a predicate in a Kleene NOT. Nil child returns
// ConstantPredicate(UNKNOWN) — the only sensible interpretation.
func (r *Resolver) ResolveNot(pred predicates.QueryPredicate) predicates.QueryPredicate {
	if pred == nil {
		return predicates.NewConstantPredicate(predicates.TriUnknown)
	}
	return predicates.NewNot(pred)
}

// ResolveFunctionCall dispatches a function call against the given
// catalogue. For known aggregates (COUNT/SUM/MIN/MAX/AVG) it returns
// the corresponding values.AggregateValue. Scalar function support
// comes once the scalar-function catalogue is wired in.
//
// isStar=true signals the argument was `*` (COUNT(*)) — args must be
// empty in that case.
func (r *Resolver) ResolveFunctionCall(
	funcCatalog *semantic.FunctionCatalog,
	name semantic.Identifier,
	isStar bool,
	args []values.Value,
) (values.Value, error) {
	if funcCatalog == nil {
		return nil, fmt.Errorf("expr.ResolveFunctionCall: function catalog is nil")
	}
	spec, ok := funcCatalog.Lookup(name)
	if !ok {
		return nil, &semantic.FunctionNotFoundError{Name: name}
	}
	if isStar {
		if !spec.AllowsStar {
			return nil, fmt.Errorf("expr.ResolveFunctionCall: %s does not accept *", name)
		}
		if len(args) > 0 {
			return nil, fmt.Errorf("expr.ResolveFunctionCall: star form takes no args; got %d", len(args))
		}
	} else {
		if err := spec.ValidateArity(len(args)); err != nil {
			return nil, err
		}
	}
	if spec.Kind != semantic.FunctionAggregate {
		return nil, fmt.Errorf("expr.ResolveFunctionCall: scalar function %s not supported in seed", name)
	}
	// Aggregate dispatch — seed knows the five SQL standards.
	op, ok := aggregateOpForName(spec.Name, isStar)
	if !ok {
		return nil, fmt.Errorf("expr.ResolveFunctionCall: unknown aggregate %s", spec.Name)
	}
	if op == values.AggCountStar {
		return values.NewAggregateValue(op, nil), nil
	}
	return values.NewAggregateValue(op, args[0]), nil
}

// aggregateOpForName maps a normalized aggregate function name +
// star flag to the corresponding values.AggregateOp. Not exported
// — called via ResolveFunctionCall.
func aggregateOpForName(name string, isStar bool) (values.AggregateOp, bool) {
	switch name {
	case "COUNT":
		if isStar {
			return values.AggCountStar, true
		}
		return values.AggCount, true
	case "SUM":
		return values.AggSum, true
	case "MIN":
		return values.AggMin, true
	case "MAX":
		return values.AggMax, true
	case "AVG":
		return values.AggAvg, true
	}
	return values.AggInvalid, false
}

// sqlTypeToCascadesType maps primitive semantic.Column.Type spellings.
// columnCascadesType carries nullability and structured RECORD/ENUM/ARRAY
// declarations; a bare ENUM kind here is unresolved, never a STRING.
//
// INTEGER is a recognized SYNONYM for INT (the standard SQL spelling —
// the metadata-derivation paths in cascades_generator / system_rows
// already emit "INTEGER", so it must not silently fall to UNKNOWN
// here). Both bridge to the legacy nullable-LONG default (matching
// Java Record Layer's int64 representation), consistent with the
// existing INT→LONG width contract.
//
// "INT NOT NULL" / "INTEGER NOT NULL" map to the NON-NULL INT singleton
// (NotNullInt) — Java's Type.primitiveType(INT, false). This is the
// planner-internal spelling for a column known to be a non-null integer
// at construction time, notably the array-unnest WITH ORDINALITY ordinal
// (RFC-142): a 1-based, never-NULL INT whose result-set metadata must
// report INT, not UNKNOWN, and which matches the translator's ordinal
// FieldValue type (values.NotNullInt). Real catalog columns never carry
// this spelling, so the legacy INT→LONG bridge above is undisturbed.
func sqlTypeToCascadesType(sqlType string) values.Type {
	switch sqlType {
	case "INT", "INTEGER":
		// Genuine 32-bit INT (TypeCodeInt), NOT the width the retired
		// `TypeInt` alias carried (it WAS NullableLong): Java types INTEGER
		// columns INT and dispatches the int32-bounded arithmetic lane
		// (ADD_II = Math.addExact(int,int) — overflow at 2^31 errors
		// 22003 where the LONG lane silently returns the wide value).
		// Only the NOT NULL spelling carried the real code before —
		// a nullable INTEGER column silently lost its width.
		return values.NullableInt
	case "INT NOT NULL", "INTEGER NOT NULL":
		return values.NotNullInt
	case "BIGINT":
		return values.NullableLong
	case "BIGINT NOT NULL":
		return values.NotNullLong
	case "STRING":
		return values.TypeString
	case "UUID":
		// UUID is a first-class scalar (Java's DataType.Primitives.UUID),
		// stored as the tuple_fields.UUID message. Carrying the real UUID
		// type — not Unknown — lets the predicate builder promote a STRING
		// comparand (`uuid_col = '<uuid>'`) to UUID so the index-scan range
		// packs a tuple.UUID and the non-boolean predicate gate rejects a
		// bare `WHERE uuid_col`.
		return values.NullableUuid
	case "BOOL":
		return values.TypeBool
	case "FLOAT":
		// Genuine 32-bit FLOAT (TypeCodeFloat): Java computes FLOAT
		// arithmetic in float32 (ADD_FF — overflow saturates to ±Inf at
		// ~3.4e38 where the double lane returns the finite wide value).
		// The old "FLOAT, DOUBLE → NullableDouble" conflation erased the
		// width.
		return values.NullableFloat
	case "FLOAT NOT NULL":
		return values.NotNullFloat
	case "DOUBLE", "DOUBLE NOT NULL":
		// Carrying the real TypeCodeDouble — rather than Unknown — lets
		// the predicate-lift type gate reject a bare `WHERE <double_col>`
		// as non-boolean (42804) instead of silently lifting it to
		// `col = TRUE` (RFC-146).
		return values.NullableDouble
	case "BYTES":
		// Real TypeCodeBytes, same reason as FLOAT/DOUBLE.
		return values.NullableBytes
	case "VERSION":
		// The __ROW_VERSION pseudo-column's type — Java's
		// Type.primitiveType(TypeCode.VERSION, true) (PseudoField.java:37).
		return values.NullableVersion
	case "RECORD":
		// A struct column's real type needs its FIELD LIST, which this
		// string-keyed mapping does not have — columnCascadesType builds it.
		// Reaching here means a RECORD arrived without a column to read the
		// fields from, and UNKNOWN is the honest answer for that.
		return values.TypeUnknown
	}
	return values.TypeUnknown
}

// structColumnType builds the cascades RecordType for a STRUCT column from its
// declared field list.
//
// Typing a struct column UNKNOWN — which is what this code did while
// values.RecordType did not exist — is not a neutral placeholder, it is the
// type system stating something false about the column, and every gate keyed
// on the type then passes it. That is exactly how `WHERE home = home` reached
// a row-time comparator with no record arm and answered ZERO ROWS instead of
// being rejected: the operand gate in ResolveComparison reads the type, and an
// UNKNOWN operand is deliberately admitted (bound parameters need that).
//
// Returns UNKNOWN when the field list is absent (rlcatalog stops the descent
// on a recursive type, leaving StructFields empty) — an unknown-shaped record
// is still better described as unknown than as a record with no fields, which
// is a different, legal type.
func structColumnType(col semantic.Column) values.Type {
	if len(col.StructFields) == 0 {
		return values.TypeUnknown
	}
	fields := make([]values.Field, 0, len(col.StructFields))
	seen := make(map[string]struct{}, len(col.StructFields))
	for i, f := range col.StructFields {
		name := f.Id.Name()
		// NewRecordType PANICS on a duplicate field name. Proto field names
		// are unique within a message so this cannot fire from the catalog,
		// but a panic in library code is never the right failure for bad
		// input — decline to the honest UNKNOWN instead.
		if name != "" {
			if _, dup := seen[name]; dup {
				return values.TypeUnknown
			}
			seen[name] = struct{}{}
		}
		fields = append(fields, values.Field{
			Name:      name,
			Ordinal:   i,
			FieldType: columnCascadesType(f),
		})
	}
	// An empty StructTypeName is an ANONYMOUS record — a record constructor's
	// row published through a derived table or CTE, a synthetic fixture's
	// struct — and it stays anonymous: the proto repository mints a unique
	// message name for every anonymous shape (Java's ProtoUtils.uniqueTypeName),
	// whereas the literal kind "RECORD" used as a name made two different
	// anonymous shapes in one row claim one descriptor, and the driver handed
	// their array elements back as raw maps. Type is the SQL kind, never a name.
	return values.NewRecordType(col.StructTypeName, col.Nullable, fields)
}

// columnCascadesType maps a resolved semantic.Column to its cascades
// values.Type, wrapping the element type in an ArrayType when the column
// is a SQL ARRAY (a repeated proto field). The placeholder Type string
// carries only the element kind; col.IsArray is the array signal. An
// array-typed resolved Value is what lets CARDINALITY()'s isArray() check
// pass and what the result-set metadata reports as an array. The array's
// nullability follows col.Nullable; the element type stays the (legacy)
// scalar mapping of the Type string.
func columnCascadesType(col semantic.Column) values.Type {
	elem := sqlTypeToCascadesType(col.Type)
	if col.Type == "RECORD" {
		elem = structColumnType(col)
	} else if col.Type == "ENUM" {
		elem = enumColumnType(col)
	} else if col.Type == "VECTOR" {
		elem = values.NewVectorType(col.Nullable, col.VectorPrecision, col.VectorDimensions)
	}
	if !col.IsArray {
		// Honor the catalog's declared nullability (Java's
		// Type.primitiveType(typeCode, isNullable)): a NOT NULL column's
		// flowed type is non-nullable. Without this every resolver-produced
		// reference reads as nullable and the column-def derivation
		// (the former column derivation's flowed-type upgrade) wrongly reports
		// NOT NULL columns as nullable.
		if elem != nil && elem.Code() != values.TypeCodeUnknown && elem.IsNullable() != col.Nullable {
			elem = values.WithNullability(elem, col.Nullable)
		}
		return elem
	}
	// The ELEMENT type of a column array is always NOT NULL (Java DDL:
	// ArrayType.from(elementType.withNullable(false), isNullable) — the
	// array itself carries the nullability). This matters for array
	// comparisons: an array literal's element type is NOT NULL too
	// (Java Type.fromObject → primitiveType(typeCode, false)), and the
	// comparison gate requires the array types to match modulo OUTER
	// nullability only — a nullable element type here made Go reject
	// `arr = [1]` 42804 where live Java (4.12.11.0) returns rows.
	if elem != nil && elem.Code() != values.TypeCodeUnknown && elem.IsNullable() != col.ElementNullable {
		elem = values.WithNullability(elem, col.ElementNullable)
	}
	return values.NewArrayType(col.Nullable, elem)
}

// enumColumnType reconstructs a checked enum declaration without invoking the
// schema constructor's panic contract on externally supplied semantic columns.
func enumColumnType(col semantic.Column) values.Type {
	if col.EnumTypeName == "" || len(col.EnumMembers) == 0 {
		return values.TypeUnknown
	}
	members := make([]values.EnumValue, len(col.EnumMembers))
	for i, member := range col.EnumMembers {
		if member.Name == "" {
			return values.TypeUnknown
		}
		members[i] = values.EnumValue{Name: member.Name, Number: member.Number}
	}
	typ := &values.EnumType{EnumName: col.EnumTypeName, Nullable: col.Nullable, Values: members}
	if _, err := values.SnapshotExactType(typ); err != nil {
		return values.TypeUnknown
	}
	return typ
}

// ResolveConstant wraps a Go-native literal in a cascades
// ConstantValue with the appropriate type tag. Useful for inlining
// literal arguments when building a Value tree from a parsed
// expression.
//
// Returns an error when the literal's runtime type doesn't map to a
// known type — nil, int, int32, int64, float32, float64, string,
// bool, []byte are supported. Integer literals width-narrow like Java
// ParseHelpers.parseDecimal (in-int32-range → INT, else LONG); a
// float64 carrier is a DOUBLE literal and a float32 carrier a FLOAT
// one, so arithmetic over them rides ArithmeticValue's matching
// per-width lanes.
func (r *Resolver) ResolveConstant(lit any) (values.Value, error) {
	switch v := lit.(type) {
	case nil:
		return values.NewNullValue(values.NullType), nil
	case bool:
		return values.NewBooleanValue(v), nil
	case int:
		return &values.ConstantValue{Value: int64(v), Typ: intLiteralType(int64(v))}, nil
	case int32:
		return &values.ConstantValue{Value: int64(v), Typ: values.NullableInt}, nil
	case int64:
		return &values.ConstantValue{Value: v, Typ: intLiteralType(v)}, nil
	case string:
		return &values.ConstantValue{Value: v, Typ: values.TypeString}, nil
	case float32:
		// A float32 carrier is a genuine FLOAT literal (Java's 'f'-suffix
		// arm of ParseHelpers.parseDecimal returns Float).
		return &values.ConstantValue{Value: float64(v), Typ: values.NullableFloat}, nil
	case float64:
		return &values.ConstantValue{Value: v, Typ: values.NullableDouble}, nil
	case []byte:
		return &values.ConstantValue{Value: v, Typ: values.NullableBytes}, nil
	}
	return nil, fmt.Errorf("expr.ResolveConstant: unsupported literal type %T", lit)
}

// intLiteralType mirrors Java ParseHelpers.parseDecimal: an unsuffixed
// integer literal that fits in int32 is typed INT (Math.toIntExact →
// Integer), else LONG. This is what puts `int_col + 1` on the int32
// arithmetic lane (Java ADD_II) instead of silently widening. The
// carrier stays int64 either way; only the static width narrows.
func intLiteralType(v int64) values.Type {
	if v >= math.MinInt32 && v <= math.MaxInt32 {
		return values.NullableInt
	}
	return values.NullableLong
}
