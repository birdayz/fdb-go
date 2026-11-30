// Portions derived from FoundationDB Record Layer (ExpressionVisitor.java,
// SemanticAnalyzer.java, SemanticException.java, BaseVisitor.java,
// and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package expr

import (
	"fmt"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/functions"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/relapi"
)

// walkMathExpression walks an arithmetic atom (`a + b`, `a * b`)
// into a values.ArithmeticValue. Operator resolution reads the
// MathOperator context's terminal tokens. MOD / MODULE / DIV
// (integer division) aren't mapped to values.ArithmeticOp yet —
// the cascades enum covers +, -, *, / and grows with the Type
// hierarchy port.
func (r *Resolver) walkMathExpression(m *antlrgen.MathExpressionAtomContext) (values.Value, error) {
	op, err := arithmeticOpFromCtx(m.MathOperator())
	if err != nil {
		return nil, err
	}
	left, err := r.walkAtom(m.GetLeft())
	if err != nil {
		return nil, err
	}
	right, err := r.walkAtom(m.GetRight())
	if err != nil {
		return nil, err
	}
	return r.ResolveArithmetic(op, left, right)
}

// arithmeticOpFromCtx reads the MathOperator terminal tokens.
// Returns UnsupportedExpressionShapeError for operators not yet
// present in values.ArithmeticOp.
func arithmeticOpFromCtx(op antlrgen.IMathOperatorContext) (values.ArithmeticOp, error) {
	if op == nil {
		return values.OpAdd, fmt.Errorf("arithmeticOpFromCtx: nil")
	}
	mo, ok := op.(*antlrgen.MathOperatorContext)
	if !ok {
		return values.OpAdd, fmt.Errorf("arithmeticOpFromCtx: unexpected ctx %T", op)
	}
	switch {
	case mo.PLUS() != nil:
		return values.OpAdd, nil
	case mo.MINUS() != nil:
		return values.OpSub, nil
	case mo.STAR() != nil:
		return values.OpMul, nil
	case mo.DIVIDE() != nil, mo.DIV() != nil:
		// `/` and `DIV` both map to OpDiv. In MySQL `DIV` is the
		// integer-truncated division operator while `/` is true
		// division — at the seed they coincide because
		// ArithmeticValue.Evaluate is int64-only and Go's `/` on int64
		// already truncates toward zero. Once the Type hierarchy
		// lands and float arithmetic is wired, DIV will need its own
		// op (OpIntDiv) that coerces float operands to int before
		// dividing.
		return values.OpDiv, nil
	case mo.MOD() != nil, mo.MODULE() != nil:
		// MOD / MODULE / `%` all map to OpMod. The grammar treats
		// `MOD` as a keyword and `MODULE` as the synonym, plus `%`
		// as the operator (covered by mo.MODULE() in this grammar).
		return values.OpMod, nil
	}
	return values.OpAdd, &UnsupportedExpressionShapeError{Shape: "MathOperator: " + mo.GetText()}
}

// walkBitExpression handles bitwise operators (`&`, `|`, `^`, `<<`, `>>`).
// Produces a ScalarFunctionValue with the canonical operator name so
// evalScalarFunction can dispatch it.
func (r *Resolver) walkBitExpression(b *antlrgen.BitExpressionAtomContext) (values.Value, error) {
	left, err := r.walkAtom(b.GetLeft())
	if err != nil {
		return nil, err
	}
	right, err := r.walkAtom(b.GetRight())
	if err != nil {
		return nil, err
	}
	bo := b.BitOperator()
	if bo == nil {
		return nil, &UnsupportedExpressionShapeError{Shape: "BitExpressionAtom with nil operator"}
	}
	opText := bo.GetText()
	// The bit operators are ArithmeticValues in Java (LogicalOperator BITAND,
	// BITOR, BITXOR, ArithmeticValue.java:372-374), encapsulated like the
	// arithmetic operators.
	switch opText {
	case "&":
		return r.ResolveArithmetic(values.OpBitAnd, left, right)
	case "|":
		return r.ResolveArithmetic(values.OpBitOr, left, right)
	case "^":
		return r.ResolveArithmetic(values.OpBitXor, left, right)
	}
	var name string
	switch opText {
	case "<<":
		name = "BITSHL"
	case ">>":
		name = "BITSHR"
	default:
		return nil, &UnsupportedExpressionShapeError{Shape: "BitOperator: " + opText}
	}
	typ, ok := values.ScalarFunctionDeclaredResultType(name)
	if !ok {
		return nil, &UnsupportedExpressionShapeError{
			Shape: "uncatalogued BitExpressionAtom function " + name,
		}
	}
	return values.NewScalarFunctionValue(name, typ, left, right), nil
}

// walkArrayConstructor builds an array literal `[a, b, c]` into an
// ArrayConstructorValue — the Go port of Java's
// LightArrayConstructorValue built by ExpressionVisitor.handleArray
// (fdb-relational ExpressionVisitor.visitArrayConstructor):
//
//   - The element type is the MaximumType fold over the element result
//     types (Java AbstractArrayConstructorValue.resolveElementType); an
//     unfoldable pair — `[1, 'a']` — is Java's SemanticException
//     INCOMPATIBLE_TYPE, surfaced by the relational layer as the 22000
//     CANNOT_CONVERT_TYPE class.
//   - Each element whose type differs from the resolved element type
//     (nullability normalized away) gets a machine-inserted promotion
//     (Java injectPromotions → PromoteValue.inject), so `[1, 2.5]`
//     evaluates as [1.0, 2.5] with element type DOUBLE.
//   - `[]` with no elements is the untyped empty array (Java
//     emptyArrayOfNone, result type NONE) — it evaluates to an empty
//     slice and takes a concrete element type only from its consumer
//     (an INSERT target column, a CAST).
//
// Evaluation yields []any (Java evals to a List) — the K-NN
// query-vector consumers (evalFloat64Slice, DistanceValue) lift the
// numeric elements to []float64 themselves.
func (r *Resolver) walkArrayConstructor(ac antlrgen.IArrayConstructorContext, allowNullElements bool) (values.Value, error) {
	acc, ok := ac.(*antlrgen.ArrayConstructorContext)
	if !ok || acc == nil {
		return nil, &UnsupportedExpressionShapeError{Shape: "malformed array constructor"}
	}
	exprsCtx := acc.Expressions()
	if exprsCtx == nil {
		return values.NewArrayConstructorValue(values.NoneType, nil), nil
	}
	ec, ok := exprsCtx.(*antlrgen.ExpressionsContext)
	if !ok {
		return nil, &UnsupportedExpressionShapeError{Shape: "malformed array elements"}
	}
	elems := ec.AllExpression()
	children := make([]values.Value, 0, len(elems))
	var elemType values.Type
	for _, e := range elems {
		v, err := r.walkExpressionEntry(e)
		if err != nil {
			return nil, err
		}
		// An ARRAY element is never NULL (Java's handleArray,
		// ExpressionVisitor.java:1186-1203): a NULL-typed element is refused
		// here, a nullable one when it evaluates to NULL.
		if !allowNullElements && v.Type() != nil && v.Type().Code() == values.TypeCodeNull {
			return nil, api.NewError(api.ErrCodeUnsupportedOperation, "An ARRAY value cannot have NULL elements")
		}
		// SQL NULL already has Type.nullType, so the common-type fold and
		// the subsequent prepared promotion see the same declared source.
		vt := v.Type()
		if elemType == nil {
			elemType = vt
		} else if next, err := foldElementType(elemType, vt); err != nil {
			return nil, err
		} else {
			elemType = next
		}
		children = append(children, v)
	}
	// The untyped empty array `[]` has the type NONE, which has no nullable form.
	// Java's injectPromotions takes child.getResultType().nullable() of every
	// element, so an element of type NONE, alone (`[[]]`) or next to typed ones
	// (`[[], [1]]`), fails Verify, and the VerifyException surfaces as
	// INTERNAL_ERROR (XX000). It is that error here, not a panic of the promotion.
	if err := refuseUntypedEmptyArrayElement(children); err != nil {
		return nil, err
	}
	// injectPromotions: compare with nullability normalized away, as
	// Java compares child.getResultType().nullable() against
	// elementType.nullable(). PromoteValue rejects an Unknown target,
	// so an unresolved element type skips injection (the consumer's
	// per-element coercion still applies).
	if elemType != nil && elemType.Code() != values.TypeCodeUnknown && elemType.Code() != values.TypeCodeNull {
		if !allowNullElements {
			elemType = values.WithNullability(elemType, false)
		}
		nullableElem := values.WithNullability(elemType, true)
		for i, c := range children {
			ct := c.Type()
			if ct == nil || !values.WithNullability(ct, true).Equals(nullableElem) {
				children[i] = values.NewPromoteValue(c, elemType)
			}
		}
	}
	return values.NewArrayConstructorValue(elemType, children), nil
}

// refuseUntypedEmptyArrayElement is the INTERNAL_ERROR Java raises for an
// array literal with an element of type NONE: the untyped empty array `[]` as
// an element (ExpressionVisitor.handleArray, then ArrayFn's injectPromotions
// calling None.withNullability(true), whose Verify fails; ExceptionUtil maps the
// VerifyException to INTERNAL_ERROR).
func refuseUntypedEmptyArrayElement(children []values.Value) error {
	for _, c := range children {
		if isNoneType(c.Type()) {
			return untypedEmptyArrayElementError()
		}
	}
	return nil
}

// foldElementType is one step of the array literal's element type fold, Java's
// Type.maximumType of the type so far and the next element's. Where Java's
// maximumType throws on its Verify of an unresolved side (the untyped empty
// array's NONE, met outside its NONE arms), the literal is INTERNAL_ERROR
// (XX000); where it has no result, SemanticException INCOMPATIBLE_TYPE,
// CANNOT_CONVERT_TYPE.
func foldElementType(a, b values.Type) (values.Type, error) {
	if maximumThrows(a, b) {
		return nil, untypedEmptyArrayElementError()
	}
	if next := values.MaximumType(a, b); next != nil {
		return next, nil
	}
	return nil, api.NewErrorf(api.ErrCodeCannotConvertType,
		"could not resolve a common element type for the array literal")
}

// maximumThrows reports whether Java's Type.maximumType of a and b throws on
// the Verify of an unresolved NONE side, following its recursion:
//   - NONE beside an ARRAY is its NONE arm, a result; NONE beside anything else,
//     NONE included (Java has no NONE-to-NONE promotion), reaches the Verify;
//   - two non-erased arrays recurse into their element types;
//   - two records of one arity recurse field by field, in order, and stop at the
//     first field pair without a maximum (Java returns null there).
//
// Different codes otherwise return null or promote without reaching NONE.
func maximumThrows(a, b values.Type) bool {
	if a == nil || b == nil {
		return false
	}
	if isNoneType(a) || isNoneType(b) {
		other := b
		if isNoneType(b) {
			other = a
		}
		return isNoneType(other) || other.Code() != values.TypeCodeArray
	}
	if a.Code() != b.Code() {
		return false
	}
	switch a.Code() {
	case values.TypeCodeArray:
		aa, ok1 := a.(*values.ArrayType)
		ab, ok2 := b.(*values.ArrayType)
		return ok1 && ok2 && !aa.IsErased() && !ab.IsErased() && maximumThrows(aa.ElementType, ab.ElementType)
	case values.TypeCodeRecord:
		ra, ok1 := a.(*values.RecordType)
		rb, ok2 := b.(*values.RecordType)
		if !ok1 || !ok2 || len(ra.Fields) != len(rb.Fields) {
			return false
		}
		for i := range ra.Fields {
			fa, fb := ra.Fields[i].FieldType, rb.Fields[i].FieldType
			if maximumThrows(fa, fb) {
				return true
			}
			if values.MaximumType(fa, fb) == nil {
				return false
			}
		}
	}
	return false
}

func isNoneType(t values.Type) bool { return t != nil && t.Code() == values.TypeCodeNone }

func untypedEmptyArrayElementError() error {
	return api.NewError(api.ErrCodeInternalError, "an untyped empty array cannot be an element of an array literal")
}

// walkRecordConstructorInner resolves a record constructor in EXPRESSION
// position — Java's ExpressionVisitor.visitRecordConstructor
// (ExpressionVisitor.java:889-926).
//
// There is exactly ONE outcome: a record. A one-element constructor is NOT
// unwrapped, because Java does not unwrap it either — visitRecordConstructor
// goes straight to RecordConstructorValue.ofColumns
// (ExpressionVisitor.java:918-925) whatever the element count. `SELECT (1 + 2)`
// is therefore a one-field STRUCT and `SELECT ((1 + 2))` nests twice, both
// measured against the live JVM.
//
// That looks wrong until you see where the ambiguity is actually resolved. SQL
// gives `(expr)` and a one-tuple literal the same parse and has no syntax to
// separate them, so Java decides by POSITION rather than by parse: the
// constructor always builds the record, and every FUNCTION ARGUMENT is then
// flattened back to a scalar by functions.FlattenRecordWithOneField. That is
// why `(val) + 1` is a plain BIGINT while `SELECT (val)` is a struct — same
// parse, different position. Putting the unwrap HERE instead cannot express
// that difference: it collapses the projection case too, which is the
// divergence this shape used to have.
//
// Field names come from each element's optional `AS name`; an unnamed element
// takes its own inherent name (a column reference contributes the column name)
// and only a nameless expression falls back to the ordinal key `_i`.
//
// Building the second case is what lets a struct literal appear where a value
// is expected rather than only as a DML target — `SELECT (1, 1.0, 'a', true)`,
// and through it `COALESCE(null, (1, 1.0, 'a', true))`, whose NULL operand
// promotes to the record type through the existing NULL→RECORD lattice edge
// (Java PromoteValue.java:89) and whose result type is the field-name merge in
// MaximumType (Java Type.java:638-666). No second mechanism: the promotion and
// the merge were already there; only the producer was missing.
func (r *Resolver) walkRecordConstructorInner(rc antlrgen.IRecordConstructorContext, pos walkPos) (values.Value, error) {
	if rc == nil {
		return nil, fmt.Errorf("expr.walkRecordConstructor: nil")
	}
	rcc, ok := rc.(*antlrgen.RecordConstructorContext)
	if !ok {
		return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("RecordConstructor ctx %T", rc)}
	}
	// `(t.*)` / `(*)` pack the star's expansion into one record.
	if rcc.STAR() != nil {
		var qualifier *semantic.Identifier
		if rcc.Uid() != nil {
			id := semantic.FromUidContext(rcc.Uid(), r.analyzer.CaseSensitive())
			qualifier = &id
		}
		return r.expandStarRecord(qualifier)
	}
	exprs := rcc.AllExpressionWithOptionalName()
	if len(exprs) == 0 {
		return nil, &UnsupportedExpressionShapeError{Shape: "RecordConstructor with no elements"}
	}
	fields := make([]values.RecordConstructorField, 0, len(exprs))
	names := make([]string, 0, len(exprs))
	counts := map[string]int{}
	for _, e := range exprs {
		ewon, isEwon := e.(*antlrgen.ExpressionWithOptionalNameContext)
		if !isEwon {
			return nil, &UnsupportedExpressionShapeError{Shape: fmt.Sprintf("ExpressionWithOptionalName ctx %T", e)}
		}
		// Elements resolve in the CALLER'S position, not a fresh expression
		// position. Java has no position notion at all — a comparison is a
		// boolean-typed value wherever it appears — so forwarding the caller's
		// position is the closest Go analogue. It is also what keeps
		// `(a > 3) IS NULL` resolving.
		v, err := r.walkExpressionInner(ewon.Expression(), pos)
		if err != nil {
			return nil, err
		}
		name := inherentElementName(ewon, r.analyzer.CaseSensitive())
		if name != "" {
			counts[name]++
		}
		names = append(names, name)
		fields = append(fields, values.RecordConstructorField{Value: v})
	}
	// Expressions.underlyingAsColumns: an element keeps its name only when no
	// other element has it; the rest are positional.
	for i, name := range names {
		if name == "" || counts[name] > 1 {
			name = values.OrdinalFieldName(i)
		}
		fields[i].Name = name
	}
	rcv := values.NewRecordConstructorValue(fields...)
	// `STRUCT <name> (…)` declares the record's TYPE name. Java routes this
	// through RecordConstructorValue.ofColumnsAndName, which resolves the
	// result type as computeResultType(...).withName(name)
	// (RecordConstructorValue.java:485-487). The clause was parsed and then
	// dropped here, so every named literal produced an ANONYMOUS record and
	// the declared name never reached result metadata.
	if ofType := rcc.OfTypeClause(); ofType != nil && ofType.Uid() != nil {
		rcv.SetTypeName(functions.NormalizeIdentifier(ofType.Uid().GetText()))
	}
	return rcv, nil
}

// inherentElementName is the name a record element carries in Java: its AS
// alias, else a column reference's own (last) name, else none.
func inherentElementName(ewon *antlrgen.ExpressionWithOptionalNameContext, caseSensitive bool) string {
	if ewon.Uid() != nil {
		return semantic.FromUidContext(ewon.Uid(), caseSensitive).Name()
	}
	pred, ok := ewon.Expression().(*antlrgen.PredicatedExpressionContext)
	if !ok || pred.Predicate() != nil {
		return ""
	}
	col, ok := pred.ExpressionAtom().(*antlrgen.FullColumnNameExpressionAtomContext)
	if !ok || col.FullColumnName() == nil || col.FullColumnName().FullId() == nil {
		return ""
	}
	uids := col.FullColumnName().FullId().AllUid()
	if len(uids) == 0 {
		return ""
	}
	return semantic.FromUidContext(uids[len(uids)-1], caseSensitive).Name()
}
