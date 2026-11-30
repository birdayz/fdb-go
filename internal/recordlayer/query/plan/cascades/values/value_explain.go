// Portions derived from FoundationDB Record Layer (FieldValue.java,
// CastValue.java, ArithmeticValue.java, PromoteValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2024 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package values

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/google/uuid"
)

// ExplainValue renders a Value as a readable expression string.
// Free function rather than a Value-interface method so existing
// third-party Value impls (once the port grows) don't have to
// track another method. Walks children recursively for composite
// values like ArithmeticValue / CastValue.
//
// Output style matches SQL-ish expression rendering:
//
//	ConstantValue     → the literal as %v
//	FieldValue        → the field name
//	ArithmeticValue   → (left OP right)
//	BooleanValue      → TRUE / FALSE / NULL
//	CastValue         → CAST(child AS TypeX)
//	NullValue         → NULL
func ExplainValue(v Value) string { return explainValueOrdinals(v, true) }

// ExplainPlanValues renders one plan node's retained Value program in a stable
// local correlation namespace. Unique correlations are allocation identities,
// so their process-global numeric suffixes must not leak into plan text: doing
// so makes two structurally identical plans explain differently solely because
// another query happened to allocate aliases first.
//
// A program with one unique correlation and no bare QOV omits that root, which
// preserves the familiar `ID#0` spelling for a projection over one input. With
// multiple unique roots (or a bare scalar QOV) the roots are numbered q$0,
// q$1, ... by first structural occurrence. Named correlations — including a
// quoted user alias whose text looks like q$7 — are never rewritten.
func ExplainPlanValues(vs []Value) []string {
	unique, hasBareUniqueQOV := uniqueExplainRoots(vs, CorrelationIdentifier{})
	aliases := make(map[CorrelationIdentifier]string, len(unique))
	if len(unique) == 1 && !hasBareUniqueQOV {
		aliases[unique[0]] = ""
	} else {
		numberExplainRoots(aliases, unique)
	}
	result := make([]string, len(vs))
	for i, v := range vs {
		result[i] = explainValueOrdinalsWithAliases(v, true, aliases)
	}
	return result
}

// uniqueExplainRoots lists the unique correlations vs read, other than skip,
// in first structural occurrence, and reports whether one is read as a bare
// QOV.
func uniqueExplainRoots(vs []Value, skip CorrelationIdentifier) ([]CorrelationIdentifier, bool) {
	unique := make([]CorrelationIdentifier, 0, 2)
	seen := make(map[CorrelationIdentifier]struct{})
	hasBareUniqueQOV := false
	add := func(correlation CorrelationIdentifier) {
		if correlation.kind != correlationKindUnique || correlation == skip {
			return
		}
		if _, ok := seen[correlation]; ok {
			return
		}
		seen[correlation] = struct{}{}
		unique = append(unique, correlation)
	}
	for _, v := range vs {
		if qov, ok := v.(*quantifiedObjectValue); ok && qov != nil &&
			qov.correlation.kind == correlationKindUnique && qov.correlation != skip {
			hasBareUniqueQOV = true
		}
		WalkValue(v, func(node Value) bool {
			switch value := node.(type) {
			case *quantifiedObjectValue:
				if value != nil {
					add(value.correlation)
				}
			case *ScalarSubqueryValue:
				if value != nil {
					add(value.Alias)
				}
			case *UnmatchedAggregateValue:
				if value != nil {
					add(value.UnmatchedID)
				}
			}
			return true
		})
	}
	return unique, hasBareUniqueQOV
}

func numberExplainRoots(aliases map[CorrelationIdentifier]string, unique []CorrelationIdentifier) {
	for i, correlation := range unique {
		aliases[correlation] = "q$" + intToDec(int64(i))
	}
}

// ExplainValueOverInput renders v like ExplainValue with the input correlation
// spelled as the current row, as Java prints a plan's own input as `_`. The
// input alias is minted per planning run; printing it would make the plan text
// depend on allocation order, and so would any other unique root v reads (an
// outer row the plan is correlated to), which is numbered as ExplainPlanValues
// numbers its roots.
func ExplainValueOverInput(v Value, input CorrelationIdentifier) string {
	aliases := map[CorrelationIdentifier]string{input: currentCorrelation.Name()}
	unique, _ := uniqueExplainRoots([]Value{v}, input)
	numberExplainRoots(aliases, unique)
	return explainValueOrdinalsWithAliases(v, true, aliases)
}

func explainValueOrdinals(v Value, withOrdinals bool) string {
	return explainValueOrdinalsWithAliases(v, withOrdinals, nil)
}

func explainValueOrdinalsWithAliases(v Value, withOrdinals bool, aliases map[CorrelationIdentifier]string) string {
	if v == nil {
		return ""
	}
	switch cv := v.(type) {
	case *ConstantValue:
		if cv.Value == nil {
			return "NULL"
		}
		if s, ok := cv.Value.(string); ok {
			return "'" + s + "'"
		}
		return valueLiteralString(cv.Value)
	case *fieldValue:
		return explainFieldValueOrdinals(cv, withOrdinals, aliases)
	case *ArithmeticValue:
		return "(" + explainValueOrdinalsWithAliases(cv.Left, withOrdinals, aliases) + " " + cv.Op.symbol() + " " + explainValueOrdinalsWithAliases(cv.Right, withOrdinals, aliases) + ")"
	case *StrictRankLimitValue:
		// Renders as the strict adjustment it computes (max(0, K-1)); matches the
		// prior ArithmeticValue "(K - 1)" form so plan output is unchanged.
		return "(" + explainValueOrdinalsWithAliases(cv.K, withOrdinals, aliases) + " - 1)"
	case *BooleanValue:
		if cv.Value == nil {
			return "NULL"
		}
		if *cv.Value {
			return "TRUE"
		}
		return "FALSE"
	case *CastValue:
		return "CAST(" + explainValueOrdinalsWithAliases(cv.Child, withOrdinals, aliases) + " AS " + explainTypeName(cv.Target) + ")"
	case *NotValue:
		// Java's NotValue.explain: `NOT <child>`.
		return "NOT " + explainValueOrdinalsWithAliases(cv.Child, withOrdinals, aliases)
	case *PatternForLikeValue:
		return explainPatternForLikeOrdinals(cv, withOrdinals, aliases)
	case *LikeOperatorValue:
		return explainValueOrdinalsWithAliases(cv.Probe, withOrdinals, aliases) + " LIKE " +
			explainValueOrdinalsWithAliases(cv.Pattern, withOrdinals, aliases)
	case *PromoteValue:
		return "PROMOTE(" + explainValueOrdinalsWithAliases(cv.Child, withOrdinals, aliases) + " TO " + explainTypeName(cv.Target) + ")"
	case *NarrowValue:
		return "NARROW(" + explainValueOrdinalsWithAliases(cv.Child, withOrdinals, aliases) + " TO " + explainTypeName(cv.Target) + ")"
	case *RecordConstructorValue:
		parts := make([]string, 0, len(cv.Fields))
		for _, f := range cv.Fields {
			parts = append(parts, f.Name+": "+explainValueOrdinalsWithAliases(f.Value, withOrdinals, aliases))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case *NullValue:
		return "NULL"
	case *AggregateValue:
		return explainAggregateOrdinals(cv, withOrdinals, aliases)
	case *quantifiedObjectValue:
		if alias, ok := aliases[cv.correlation]; ok {
			return alias
		}
		return cv.correlation.Name()
	case *ScalarFunctionValue:
		parts := make([]string, len(cv.Args))
		for i, a := range cv.Args {
			parts[i] = explainValueOrdinalsWithAliases(a, withOrdinals, aliases)
		}
		return cv.FuncName + "(" + strings.Join(parts, ", ") + ")"
	case *ConstantObjectValue:
		return "@" + cv.ConstantID
	case *ParameterValue:
		return explainParameterValue(cv)
	case *PickValue:
		return explainPickValueOrdinals(cv, withOrdinals, aliases)
	case *ConditionSelectorValue:
		conds := make([]string, len(cv.Implications))
		for i, c := range cv.Implications {
			conds[i] = explainValueOrdinalsWithAliases(c, withOrdinals, aliases)
		}
		return "WHEN(" + strings.Join(conds, ", ") + ")"
	case *SubscriptValue:
		return explainValueOrdinalsWithAliases(cv.Source, withOrdinals, aliases) + "[" +
			explainValueOrdinalsWithAliases(cv.Index, withOrdinals, aliases) + "]"
	case *CardinalityValue:
		// Java: ExplainTokens.addFunctionCall(FunctionNames.CARDINALITY, ...).
		// Renders `cardinality(<child>)`, e.g. `cardinality(_.int_arr)`.
		return "cardinality(" + explainValueOrdinalsWithAliases(cv.Child, withOrdinals, aliases) + ")"
	case *ScalarSubqueryValue:
		return explainScalarSubquery(cv, aliases)
	case *UnmatchedAggregateValue:
		alias := cv.UnmatchedID.Name()
		if mapped, ok := aliases[cv.UnmatchedID]; ok {
			alias = mapped
		}
		return "unmatched(" + alias + ")"
	case *ParameterObjectValue:
		return "$" + cv.ParameterName
	case *IndexEntryObjectValue:
		return cv.Explain()
	}
	return v.Name()
}

func explainScalarSubquery(cv *ScalarSubqueryValue, aliases map[CorrelationIdentifier]string) string {
	alias := cv.Alias.Name()
	if mapped, ok := aliases[cv.Alias]; ok {
		alias = mapped
	}
	// The separator belongs to the alias, not to the keyword: a program
	// whose SOLE unique root is this subquery has that root mapped to the
	// empty string by ExplainPlanValues' collapse, and the alias is then
	// absent rather than blank. `(SCALAR_SUBQUERY )` renders the collapse
	// as a missing operand.
	if alias == "" {
		return "(SCALAR_SUBQUERY)"
	}
	return "(SCALAR_SUBQUERY " + alias + ")"
}

func explainPickValueOrdinals(cv *PickValue, withOrdinals bool, aliases map[CorrelationIdentifier]string) string {
	parts := make([]string, len(cv.Alternatives))
	for i, a := range cv.Alternatives {
		parts[i] = explainValueOrdinalsWithAliases(a, withOrdinals, aliases)
	}
	sel := explainValueOrdinalsWithAliases(cv.Selector, withOrdinals, aliases)
	return "CASE(" + sel + ", [" + strings.Join(parts, ", ") + "])"
}

func explainFieldValueOrdinals(cv *fieldValue, withOrdinals bool, aliases map[CorrelationIdentifier]string) string {
	// The raw field text has '#' DOUBLED so the '#<ordinal>' suffix below is
	// unambiguous BY CONSTRUCTION: a quoted identifier may legally contain
	// '#' (the lexer's DOUBLE_QUOTE_ID accepts any non-quote character), so
	// without the escape a plain name-read of a field literally named "X#0"
	// renders identically to an ordinal read of X at slot 0. With doubling,
	// a rendering ends in an UNPAIRED '#' + digits iff it is an ordinal
	// read — the rendering is injective over (field text, ordinal).
	//
	// EXPLAIN-FORMAT pin, not identity (RFC-176 P3): plan identity was
	// once keyed on these renderings but is semantic since RFC-176 P2 — the escape stays because
	// debugging output that collapses two DIFFERENT reads is still a bug
	// (writeSemanticHash's FieldValue arm keeps the same injective
	// discriminator).
	//
	// THE ESCAPE IS SCOPED TO THE ORDINAL RENDERING, because that is the
	// only thing it disambiguates FROM. Without ordinals there is no
	// `#<ordinal>` suffix for a literal `#` to be confused with, so doubling
	// would corrupt the text while separating nothing — and this renderer's
	// ordinal-free form is the NAME form (ColumnNameValue), where the text
	// IS the contract: it keys a positional slot and a Datum map. Doubling
	// there disagreed with ProjectionColumnName's plain-field arm, which
	// returns Field verbatim, so one name-derivation route escaped a `#`
	// and its sibling did not.
	//
	// THE NAME PATH IS THEREFORE SAFE BY CONSTRUCTION, not by the schema.
	// It used to rest on DDL: a struct member name must be a valid protobuf
	// identifier, so `CREATE TYPE AS STRUCT hst ("a#1" BIGINT, ...)` is
	// rejected 42F59 `field name "a#1": a#1 it not a valid protobuf
	// identifier` (measured, pinned in the sqldriver suite). That argument
	// was load-bearing for NestedResolvedPath and it was ALSO INCOMPLETE:
	// a derived name is minted from this renderer too, and a derived name
	// is not a schema field, so DDL never constrained it. It carried an
	// ordinal — the very `#` the escape then doubled — and reached a slot
	// key as `(C1.ID##0 + 1)`. Ordinal-free name derivation removed the
	// source; the gate removes the mechanism.
	name := cv.Field
	if withOrdinals {
		name = strings.ReplaceAll(name, "#", "##")
	}
	// A multi-accessor baked path renders EVERY step as name#ordinal,
	// dot-joined (Java FieldPath.toString, FieldValue.java:428-433) — the
	// single-accessor rendering below is its one-step special case (the
	// step name IS cv.Field by construction).
	if cv.Resolved != nil && len(cv.Resolved.Accessors) > 1 {
		steps := make([]string, len(cv.Resolved.Accessors))
		for i, acc := range cv.Resolved.Accessors {
			steps[i] = acc.Field
			if withOrdinals {
				steps[i] = strings.ReplaceAll(steps[i], "#", "##") +
					"#" + strconv.Itoa(acc.Ordinal)
			}
		}
		path := strings.Join(steps, ".")
		if cv.Child != nil {
			if child := explainValueOrdinalsWithAliases(cv.Child, withOrdinals, aliases); child != "" {
				return child + "." + path
			}
		}
		return path
	}
	if cv.Child != nil {
		if child := explainValueOrdinalsWithAliases(cv.Child, withOrdinals, aliases); child != "" {
			name = child + "." + name
		}
	}
	// A baked ordinal accessor renders its ordinal (Java's FieldPath
	// `#ordinal` syntax) alongside the name: two reads of DUPLICATE-named
	// slots differ only by ordinal, and explain output rendering both as
	// the bare name would make different plans read identically.
	// FrontierPinned deliberately does NOT render: it is an
	// evaluation-contract marker, not part of the value's identity.
	// ColumnNameValue drops the discriminator: a column's NAME is the
	// same whether the reference is lazy or baked.
	if cv.Resolved != nil && withOrdinals {
		return name + "#" + strconv.Itoa(cv.Resolved.Root().Ordinal)
	}
	return name
}

func explainPatternForLikeOrdinals(cv *PatternForLikeValue, withOrdinals bool, aliases map[CorrelationIdentifier]string) string {
	// Java's `pattern ESCAPE escape` (PatternForLikeValue.java:182-188);
	// an absent ESCAPE, a NULL escape child, is not shown.
	out := explainValueOrdinalsWithAliases(cv.PatternChild, withOrdinals, aliases)
	if _, absent := cv.EscapeChild.(*NullValue); cv.EscapeChild != nil && !absent {
		out += " ESCAPE " + explainValueOrdinalsWithAliases(cv.EscapeChild, withOrdinals, aliases)
	}
	return out
}

func explainAggregateOrdinals(cv *AggregateValue, withOrdinals bool, aliases map[CorrelationIdentifier]string) string {
	if cv.Op == AggCountStar {
		return "COUNT(*)"
	}
	arg := explainValueOrdinalsWithAliases(cv.Operand, withOrdinals, aliases)
	if cv.Op == AggArrayAgg {
		if cv.IgnoreNulls {
			arg += " IGNORE NULLS"
		}
		if cv.Limit != ArrayAggNoLimit {
			arg += fmt.Sprintf(" LIMIT %d", cv.Limit)
		}
	}
	return cv.Op.Symbol() + "(" + arg + ")"
}

func explainParameterValue(cv *ParameterValue) string {
	// Render with the same `?` sigil the grammar accepts:
	// `?` for plain positional, `?N` once an ordinal is assigned,
	// `?name` for the lexer's NAMED_PARAMETER form. Keeps Explain
	// round-trippable to recognisable SQL.
	switch {
	case cv.Ordinal > 0:
		return "?" + intToDec(int64(cv.Ordinal))
	case cv.ParamName != "":
		return "?" + cv.ParamName
	default:
		// Unnumbered positional `?` — the per-statement ordinal
		// counter isn't wired yet, so render the surface form.
		return "?"
	}
}

// explainTypeName renders a Type as a short SQL-ish name for the
// CAST / PROMOTE rendering in ExplainValue.
//
// This rendering is INJECTIVE over the types it names, and must stay that way.
// It is not merely human-facing text: it is consumed as a SEMANTIC IDENTITY KEY
// by dedupSortKeys (sort-key equality), rule_intersection_merge (comparison-key
// equality) and max_match_map (query-value → candidate-value matching during
// index selection). Two distinct types rendering to one string is an identity
// collision in all three.
//
// Both collapses that used to live here were justified by byte-stability with
// the legacy ValueType.String() output, and both were wrong:
//
//   - DOUBLE/FLOAT produce DIFFERENT VALUES (binary32 rounding vs none). This
//     one was a live defect — the walker routed CAST(x AS FLOAT) through a
//     DOUBLE-coded type so the cast never rounded, and the rendering hid it.
//   - INT/LONG produce the same int64 whenever both succeed, so no sort or
//     comparison can diverge; but they are NOT interchangeable, because
//     CAST(v AS INTEGER) raises 22F3H above 2^31 where CAST(v AS BIGINT)
//     succeeds. "Nothing downstream can tell them apart" was too strong: the
//     error path tells them apart, and an identity map has no business
//     deciding that two operations differing in whether they raise are the
//     same operation.
//
// Byte-stability with a rendering that cannot express a real difference is not
// worth keeping. Splitting them moved 8 and 20 plan-shape golden lines
// respectively, each one a cast that had been claiming to be another type.
func explainTypeName(t Type) string {
	if t == nil {
		return "UNKNOWN"
	}
	switch t.Code() {
	case TypeCodeInt:
		return "INT"
	case TypeCodeLong:
		return "BIGINT"
	case TypeCodeString:
		return "STRING"
	case TypeCodeBoolean:
		return "BOOL"
	case TypeCodeFloat:
		return "FLOAT"
	case TypeCodeDouble:
		// FLOAT and DOUBLE render DISTINCTLY. Collapsing them was harmless
		// only while the walker mapped both CAST targets onto one type, so the
		// two really were the same operation; they are now genuinely different
		// (binary32 rounding vs none) and a rendering that hides that is a name
		// that lies. It also feeds a semantic decision: dedupSortKeys keys
		// sort-key identity on this very text, so two ORDER BY keys that differ
		// only in width would read as duplicates. INT/LONG stay collapsed above
		// because they sort identically — both are int64 in the row domain —
		// so nothing downstream can tell them apart.
		return "DOUBLE"
	case TypeCodeDate:
		return "DATE"
	case TypeCodeTimestamp:
		return "TIMESTAMP"
	case TypeCodeUuid:
		return "UUID"
	}
	return "UNKNOWN"
}

// Symbol returns the SQL-text form of the arithmetic operator.
// Exposed for callers that want to render the op without going
// through ExplainValue (e.g. error messages, plan diagnostics).
// Lower-case `symbol` continues to be the package-internal alias.
func (o ArithmeticOp) Symbol() string { return o.symbol() }

func (o ArithmeticOp) symbol() string {
	switch o {
	case OpAdd:
		return "+"
	case OpSub:
		return "-"
	case OpMul:
		return "*"
	case OpDiv:
		return "/"
	case OpMod:
		return "%"
	case OpBitOr:
		return "|"
	case OpBitAnd:
		return "&"
	case OpBitXor:
		return "^"
	case OpBitmapBucketNumber, OpBitmapBucketOffset, OpBitmapBitPosition:
		// Java's LogicalOperator infix notation is the function's name
		// (ArithmeticValue.java:375-377).
		return o.LogicalOperatorName()
	}
	return "?"
}

func valueLiteralString(v any) string {
	switch x := v.(type) {
	case int64:
		return intToDec(x)
	case int:
		return intToDec(int64(x))
	case int32:
		return intToDec(int64(x))
	case int16:
		return intToDec(int64(x))
	case int8:
		return intToDec(int64(x))
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	case float32:
		return strconv.FormatFloat(float64(x), 'g', -1, 32)
	case bool:
		if x {
			return "TRUE"
		}
		return "FALSE"
	case string:
		return "'" + x + "'"
	case [16]byte:
		// A UUID flows through the value layer as a neutral [16]byte (RFC-162).
		// Render the canonical 36-char form so EXPLAIN reads sensibly and
		// ExplainValue-based structural equality stays injective over distinct
		// UUID constants (two UUIDs must not both collapse to "?").
		return "'" + uuid.UUID(x).String() + "'"
	case []byte:
		// SQL hex-literal form — matches formatCompareOperand, so
		// the Explain and the RHS renderer agree. Also makes
		// ExplainValue-based equality injective over byte slices:
		// `X'0102'` ≠ `X'0103'`.
		const hex = "0123456789abcdef"
		buf := make([]byte, 0, 3+2*len(x))
		buf = append(buf, 'X', '\'')
		for _, b := range x {
			buf = append(buf, hex[b>>4], hex[b&0xf])
		}
		buf = append(buf, '\'')
		return string(buf)
	case []any:
		// Paren list so different element-counts / elements render
		// differently — required for structural equality via
		// ExplainValue. Matches formatCompareOperand's IN-list form.
		parts := make([]string, len(x))
		for i, e := range x {
			if e == nil {
				parts[i] = "NULL"
				continue
			}
			if s, ok := e.(string); ok {
				parts[i] = "'" + s + "'"
				continue
			}
			parts[i] = valueLiteralString(e)
		}
		return "(" + strings.Join(parts, ", ") + ")"
	}
	return "?"
}

func intToDec(n int64) string {
	// Defer to strconv.FormatInt — the previous hand-rolled
	// implementation negated `n` before walking the digits, which
	// overflows for n == math.MinInt64 (|MinInt64| > MaxInt64) and
	// produced "-" instead of "-9223372036854775808". valueLiteralString
	// feeds into ExplainValue, and ExplainValue is the plan-cache key
	// seam — a wrong literal rendering would collide cache keys
	// across distinct queries.
	return strconv.FormatInt(n, 10)
}
