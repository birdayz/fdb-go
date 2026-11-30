// Portions derived from FoundationDB Record Layer (Comparisons.java,
// RelOpValue.java, MessageHelpers.java, SemanticException.java, and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package predicates

import (
	"fmt"
	"strings"
	"time"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// TypeMismatchError is returned when a comparison encounters incompatible
// types (e.g., int64 vs string). The executor surfaces it as
// SQLSTATE 22000 (CANNOT_CONVERT_TYPE), matching Java's SemanticException.
type TypeMismatchError struct {
	Left  any
	Right any
}

func (e *TypeMismatchError) Error() string {
	return fmt.Sprintf("cannot convert types for comparison: %T vs %T", e.Left, e.Right)
}

func isNumericStringMismatch(a, b any) bool {
	aNum := isNumericType(a)
	bNum := isNumericType(b)
	_, aStr := a.(string)
	_, bStr := b.(string)
	return (aNum && bStr) || (bNum && aStr)
}

func isNumericType(v any) bool {
	switch v.(type) {
	case int, int8, int16, int32, int64,
		uint, uint8, uint16, uint32, uint64,
		float32, float64:
		return true
	}
	return false
}

// Comparisons.
//
// Ports Java's
// `com.apple.foundationdb.record.query.expressions.Comparisons.Type`
// enum + `ComparisonPredicate` / equivalent wrapper in cascades.
// A ComparisonPredicate carries an operand Value (left-hand side)
// and a Comparison (operator + literal right-hand side value).
//
// Operators: =, <>, <, <=, >, >=, IS NULL, IS NOT NULL,
// STARTS_WITH, IN, IS DISTINCT FROM, IS NOT DISTINCT FROM, LIKE
// (with ESCAPE), the TEXT_CONTAINS_* full-text family, and the
// DistanceRank vector comparisons — see the ComparisonType enum
// below. The RHS is a literal, a parameter (ParameterName, bound at
// execution), or a correlated Value (Operand). The ComparisonRange
// aggregator lives in comparison_range.go.

// ComparisonType is the operator carried by a Comparison. Enum
// values match Java's
// `com.apple.foundationdb.record.query.expressions.Comparisons.Type`
// ordering so serialised plans round-trip (once we have plan
// serialisation).
type ComparisonType int

const (
	ComparisonEquals                   ComparisonType = iota // =
	ComparisonNotEquals                                      // !=, <>
	ComparisonLessThan                                       // <
	ComparisonLessThanOrEq                                   // <=
	ComparisonGreaterThan                                    // >
	ComparisonGreaterThanEq                                  // >=
	ComparisonIsNull                                         // IS NULL (unary, LHS-only)
	ComparisonIsNotNull                                      // IS NOT NULL (unary, LHS-only)
	ComparisonStartsWith                                     // STARTS_WITH (string LHS, string RHS prefix)
	ComparisonIn                                             // IN (LHS any, RHS is a []any membership list)
	ComparisonIsDistinctFrom                                 // IS DISTINCT FROM (null-safe !=)
	ComparisonNotDistinctFrom                                // IS NOT DISTINCT FROM (null-safe =)
	ComparisonLike                                           // LIKE (string LHS, SQL pattern RHS: % / _)
	ComparisonTextContainsAll                                // TEXT_CONTAINS_ALL (full-text: all terms must match)
	ComparisonTextContainsAllWithin                          // TEXT_CONTAINS_ALL_WITHIN (full-text: all terms within distance)
	ComparisonTextContainsAny                                // TEXT_CONTAINS_ANY (full-text: any term matches)
	ComparisonTextContainsPhrase                             // TEXT_CONTAINS_PHRASE (full-text: exact phrase match)
	ComparisonTextContainsPrefix                             // TEXT_CONTAINS_PREFIX (full-text: prefix of any term)
	ComparisonTextContainsAllPrefixes                        // TEXT_CONTAINS_ALL_PREFIXES (full-text: all prefixes match)
	ComparisonTextContainsAnyPrefix                          // TEXT_CONTAINS_ANY_PREFIX (full-text: any prefix matches)
	ComparisonSort                                           // SORT (ordering comparison, not a filter)
	ComparisonDistanceRankEquals                             // DISTANCE_RANK_EQUALS (vector distance rank equality)
	ComparisonDistanceRankLessThan                           // DISTANCE_RANK_LESS_THAN (vector distance rank bound)
	ComparisonDistanceRankLessThanOrEq                       // DISTANCE_RANK_LESS_THAN_OR_EQUAL (vector distance rank bound)
)

// IsUnary reports whether the comparison takes no RHS operand
// (IS NULL / IS NOT NULL). Callers use this to skip Operand-based
// folding / plumbing for unary predicates.
func (c ComparisonType) IsUnary() bool {
	return c == ComparisonIsNull || c == ComparisonIsNotNull
}

// IsEquality reports whether the comparison semantically tests for
// (null-safe or null-aware) equality. Mirrors Java's
// `Comparisons.Type.isEquality()` — useful for index-pushdown
// decisions (equality predicates can use point-lookups; inequality
// needs ranges).
//
// IN is deliberately NOT an equality, matching Java's `IN,` — declared with the
// no-arg constructor, which chains to `this(false)`. It reads like one, and that
// is the trap: `x IN (1,2,3)` is a DISJUNCTION of equalities, so a caller acting
// on a true here would bind a single point-lookup key for a predicate that needs
// three. Java agrees twice over — `ScanComparisons.getComparisonType(IN)` falls
// to the `default: NONE` arm, so IN is not a scan bound at all.
func (c ComparisonType) IsEquality() bool {
	switch c {
	case ComparisonEquals, ComparisonIsNull, ComparisonNotDistinctFrom,
		ComparisonTextContainsAll, ComparisonTextContainsAllWithin,
		ComparisonTextContainsAny, ComparisonTextContainsPhrase,
		ComparisonDistanceRankEquals:
		return true
	}
	return false
}

// Negate returns the comparison type whose truth table is the logical negation
// of this one, plus a flag indicating whether a negation is known. Used by the
// NOT-over-Comparison rewrite rule when pushing a NOT down past a leaf
// comparison.
//
// It is Java's Comparisons.invertComparisonType (Comparisons.java:705-723) and
// nothing more, which means the DECLINES are the interesting half and they are
// enumerated rather than characterised:
//
//	EQUALS                 -> NOT_EQUALS       inverted
//	LESS_THAN              -> GREATER_THAN_OR_EQUALS
//	LESS_THAN_OR_EQUALS    -> GREATER_THAN
//	GREATER_THAN           -> LESS_THAN_OR_EQUALS
//	GREATER_THAN_OR_EQUALS -> LESS_THAN
//
// Everything else declines, and four of those declines are worth naming because
// a negation plainly EXISTS for them and is still not returned:
//
//   - IS NULL / IS NOT NULL. Java's first line is `if (type.isUnary()) return
//     null;`, so the unary null tests are refused before the switch is reached
//     — even though each is the other's exact negation.
//   - NOT_EQUALS. EQUALS inverts to it and it does not invert back; Java's
//     switch simply has no NOT_EQUALS arm.
//   - IS DISTINCT FROM / IS NOT DISTINCT FROM, likewise absent from the switch.
//
// These are not oversights to be closed here. This function is a 1:1 port and
// its result feeds a rewrite that changes what the planner's downstream rules
// see; widening it beyond Java would make Go's canonical predicate shape differ
// from Java's for the same query.
func (c ComparisonType) Negate() (ComparisonType, bool) {
	switch c {
	case ComparisonEquals:
		return ComparisonNotEquals, true
	case ComparisonLessThan:
		return ComparisonGreaterThanEq, true
	case ComparisonLessThanOrEq:
		return ComparisonGreaterThan, true
	case ComparisonGreaterThan:
		return ComparisonLessThanOrEq, true
	case ComparisonGreaterThanEq:
		return ComparisonLessThan, true
	}
	return c, false
}

// Commute returns the operator that holds when the two operands are swapped:
// `a OP b` is equivalent to `b Commute(OP) a`. Equality, not-equals and the
// null-safe IS [NOT] DISTINCT FROM are symmetric (unchanged); the binary
// inequalities flip direction, as Java's RelOpValue.swapBinaryComparisonOperator
// (RelOpValue.java:297-312). Unary operators (IS NULL / IS NOT NULL) and
// non-commutable operators (IN, STARTS_WITH, LIKE) return (c, false). Used by
// index/PK matching, which is commutative: a join predicate `outer.fk =
// inner.pk` constrains inner.pk exactly as `inner.pk = outer.fk` does.
func (c ComparisonType) Commute() (ComparisonType, bool) {
	switch c {
	case ComparisonEquals, ComparisonNotEquals,
		ComparisonNotDistinctFrom, ComparisonIsDistinctFrom:
		return c, true
	case ComparisonLessThan:
		return ComparisonGreaterThan, true
	case ComparisonLessThanOrEq:
		return ComparisonGreaterThanEq, true
	case ComparisonGreaterThan:
		return ComparisonLessThan, true
	case ComparisonGreaterThanEq:
		return ComparisonLessThanOrEq, true
	}
	return c, false
}

// Symbol returns the SQL-text form of the operator.
func (c ComparisonType) Symbol() string {
	switch c {
	case ComparisonEquals:
		return "="
	case ComparisonNotEquals:
		return "<>"
	case ComparisonLessThan:
		return "<"
	case ComparisonLessThanOrEq:
		return "<="
	case ComparisonGreaterThan:
		return ">"
	case ComparisonGreaterThanEq:
		return ">="
	case ComparisonIsNull:
		return "IS NULL"
	case ComparisonIsNotNull:
		return "IS NOT NULL"
	case ComparisonStartsWith:
		return "STARTS_WITH"
	case ComparisonIn:
		return "IN"
	case ComparisonIsDistinctFrom:
		return "IS DISTINCT FROM"
	case ComparisonNotDistinctFrom:
		return "IS NOT DISTINCT FROM"
	case ComparisonLike:
		return "LIKE"
	case ComparisonTextContainsAll:
		return "TEXT_CONTAINS_ALL"
	case ComparisonTextContainsAllWithin:
		return "TEXT_CONTAINS_ALL_WITHIN"
	case ComparisonTextContainsAny:
		return "TEXT_CONTAINS_ANY"
	case ComparisonTextContainsPhrase:
		return "TEXT_CONTAINS_PHRASE"
	case ComparisonTextContainsPrefix:
		return "TEXT_CONTAINS_PREFIX"
	case ComparisonTextContainsAllPrefixes:
		return "TEXT_CONTAINS_ALL_PREFIXES"
	case ComparisonTextContainsAnyPrefix:
		return "TEXT_CONTAINS_ANY_PREFIX"
	case ComparisonSort:
		return "SORT"
	case ComparisonDistanceRankEquals:
		return "DISTANCE_RANK_EQUALS"
	case ComparisonDistanceRankLessThan:
		return "DISTANCE_RANK_LESS_THAN"
	case ComparisonDistanceRankLessThanOrEq:
		return "DISTANCE_RANK_LESS_THAN_OR_EQUAL"
	default:
		return "?"
	}
}

// Comparison pairs a ComparisonType with a right-hand side `Value`.
// The LHS lives on the parent ComparisonPredicate; each Comparison
// carries its own (Type, RHS-Value) pair. Unary comparisons
// (IS [NOT] NULL) leave Operand nil — Eval ignores it.
//
// The RHS is a Value (not a raw literal) so non-constant RHS shapes
// — `a = b`, `a < b + 1`, `a = CAST(col AS INT)` — compose
// uniformly with the LHS. Constant-RHS callers wrap via
// NewLiteralComparison / LiteralValue. IN-list RHS is carried as a
// ConstantValue whose Value is a `[]any` of evaluated literals.
//
// A LIKE's Operand is its values.PatternForLikeValue, which carries the
// pattern and the escape (Java's ValueComparison(LIKE, patternValue)).
type Comparison struct {
	Type    ComparisonType
	Operand values.Value

	// --- Optional fields for Java Comparison subclass variants ---

	// ParameterName is set for parameter-bound comparisons (Java's
	// ParameterComparison). Non-empty means the RHS is resolved at
	// runtime from EvaluationContext.getBinding(ParameterName).
	ParameterName string

	// TextTokenizerName is Java's TextComparison tokenizerName: "" lets a scan
	// use any index tokenizer. TextAnalyzerName is its fallbackTokenizerName,
	// used by evaluation without a tokenizerName ("" = default).
	TextTokenizerName string
	TextAnalyzerName  string

	// TextMaxDistance is set for TEXT_CONTAINS_ALL_WITHIN comparisons
	// (Java's TextWithMaxDistanceComparison).
	TextMaxDistance int

	// TextStrictPrefix is set for TEXT_CONTAINS_ALL_PREFIXES comparisons
	// (Java's TextContainsAllPrefixesComparison).
	TextStrictPrefix bool

	// --- DistanceRank fields (Java's DistanceRankValueComparison) ---
	// Set only for ComparisonDistanceRank* types — the vector K-NN
	// "top-K by distance" comparison produced from
	// ROW_NUMBER() OVER (... ORDER BY <distance>(field, q)) {<,<=,=} K.
	// Operand carries the K (top-K) comparand; QueryVector is the search
	// vector; EfSearch / IsReturningVectors are the HNSW runtime knobs
	// threaded from the ROW_NUMBER() OPTIONS clause (nil = index default).
	QueryVector        values.Value
	EfSearch           *int
	IsReturningVectors *bool
}

// NewDistanceRankComparison builds the vector K-NN distance-rank comparison
// (Java's Comparisons.DistanceRankValueComparison). comparand is the K (top-K)
// value and queryVector is the search vector.
//
// Returns ok=false when typ is not a *scannable* distance-rank type. Java's
// DistanceRankValueComparison constructor asserts
// `type == DISTANCE_RANK_LESS_THAN || type == DISTANCE_RANK_LESS_THAN_OR_EQUAL`
// (Comparisons.java) — DISTANCE_RANK_EQUALS is mapped by
// RowNumberValue.transformComparisonMaybe but then REJECTED at construction, so
// `ROW_NUMBER() = K` is not expressible as a vector scan. We mirror that here
// (no panic): the caller treats ok=false as "not lowerable", leaving the
// row-number comparison unmatched so the query fails to plan, exactly as Java's
// assertion failure aborts planning.
func NewDistanceRankComparison(typ ComparisonType, queryVector, comparand values.Value, efSearch *int, isReturningVectors *bool) (Comparison, bool) {
	if typ != ComparisonDistanceRankLessThan && typ != ComparisonDistanceRankLessThanOrEq {
		return Comparison{}, false
	}
	return Comparison{
		Type:               typ,
		Operand:            comparand,
		QueryVector:        queryVector,
		EfSearch:           efSearch,
		IsReturningVectors: isReturningVectors,
	}, true
}

// GetCorrelatedTo returns the set of correlation identifiers referenced by
// every Value this comparison carries: its RHS operand and, for distance-rank
// comparisons, its query vector. Used by ordering-aware rules to match
// comparison bindings to explode aliases.
func (c Comparison) GetCorrelatedTo() map[values.CorrelationIdentifier]struct{} {
	out := map[values.CorrelationIdentifier]struct{}{}
	c.collectCorrelations(out)
	if len(out) == 0 {
		return nil
	}
	return out
}

func (c Comparison) collectCorrelations(out map[values.CorrelationIdentifier]struct{}) {
	values.CollectCorrelatedToOfValue(c.Operand, out)
	values.CollectCorrelatedToOfValue(c.QueryVector, out)
}

// NewLiteralComparison is the common-case constructor for a binary
// Comparison whose RHS is a plan-time literal. Wraps lit in the
// appropriate Value subtype (NullValue for nil, BooleanValue for
// bool, ConstantValue otherwise). For unary types callers should
// set Operand to nil directly: `Comparison{Type: ComparisonIsNull}`.
// A LIKE comparand is always a PatternForLikeValue, so a LIKE literal is
// wrapped as a pattern with no escape.
func NewLiteralComparison(typ ComparisonType, lit any) Comparison {
	if typ == ComparisonLike {
		return Comparison{Type: typ, Operand: values.NewPatternForLikeValue(values.LiteralValue(lit), values.LiteralValue(nil))}
	}
	return Comparison{Type: typ, Operand: values.LiteralValue(lit)}
}

// Eval compares left against c's (plan-time-evaluated) RHS per c's
// ComparisonType. The RHS is produced by c.Operand.Evaluate(nil) —
// i.e. RHS evaluation without a row context. Constant-RHS callers
// (the common case, and the only shape that can fold at plan time)
// get their literal back. Non-constant RHS — a FieldValue or an
// ArithmeticValue over row columns — evaluates to nil here and
// degrades to UNKNOWN, which is the right answer when no row is in
// scope. For row-aware evaluation use ComparisonPredicate.Eval,
// which evaluates both sides against the given eval context.
//
// NULL (nil) on either side returns UNKNOWN per SQL 3VL for binary
// comparators; unary (IS [NOT] NULL) and null-safe
// (IS [NOT] DISTINCT FROM) types resolve even on NULL. Numeric
// operands promote via cmpAny so mixed-width int/float pairs don't
// degrade to UNKNOWN.
func (c Comparison) Eval(left any) (TriBool, error) {
	var right any
	if c.Operand != nil && !c.Type.IsUnary() {
		r, err := c.Operand.Evaluate(nil)
		if err != nil {
			return TriUnknown, err
		}
		right = r
	}
	return c.EvalAgainst(left, right)
}

// ComparisonPredicate applies a Comparison to an operand `Value`.
// The operand is evaluated against a row (the eval context) via
// Value.Evaluate to produce the left-hand side; the comparison's
// literal is the right-hand side. Returns UNKNOWN when either side
// is NULL (SQL 3VL).
type ComparisonPredicate struct {
	Operand    values.Value
	Comparison Comparison
}

// NewComparisonPredicate builds a ComparisonPredicate.
func NewComparisonPredicate(operand values.Value, cmp Comparison) *ComparisonPredicate {
	return &ComparisonPredicate{Operand: operand, Comparison: cmp}
}

func (*ComparisonPredicate) Children() []QueryPredicate { return []QueryPredicate{} }

// GetCorrelatedTo returns the union of correlations from the LHS operand Value
// and everything the RHS Comparison carries.
//
// The comparison's collector includes its query vector as well as its operand;
// reading only Operand would silently drop DistanceRank correlations.
func (p *ComparisonPredicate) GetCorrelatedTo() map[values.CorrelationIdentifier]struct{} {
	return GetCorrelatedToOfPredicate(p)
}

func (p *ComparisonPredicate) Eval(evalCtx any) (TriBool, error) {
	if p.Operand == nil {
		return TriUnknown, nil
	}
	left, err := p.Operand.Evaluate(evalCtx)
	if err != nil {
		return TriUnknown, err
	}
	var right any
	if p.Comparison.Operand != nil && !p.Comparison.Type.IsUnary() {
		// Evaluate RHS against the same row context. For constant
		// RHS this reduces to the literal; for a FieldValue or
		// arithmetic over row columns this reads the current row.
		r, err := p.Comparison.Operand.Evaluate(evalCtx)
		if err != nil {
			return TriUnknown, err
		}
		right = r
	}
	if t, isTime := left.(time.Time); isTime {
		return TriUnknown, &TemporalCarrierError{Operand: values.ExplainValue(p.Operand), Value: t}
	}
	if t, isTime := right.(time.Time); isTime {
		return TriUnknown, &TemporalCarrierError{Operand: values.ExplainValue(p.Comparison.Operand), Value: t}
	}
	return p.Comparison.EvalAgainst(left, right)
}

// TemporalCarrierError is a comparison operand that evaluated to a time.Time.
// DATE and TIMESTAMP values are canonical text, so this is an internal error:
// a time.Time compared as text or skipped would answer silently wrong.
type TemporalCarrierError struct {
	Operand string
	Value   time.Time
}

func (e *TemporalCarrierError) Error() string {
	return fmt.Sprintf("internal error: comparison operand %s evaluated to the time.Time %v, not DATE/TIMESTAMP text", e.Operand, e.Value)
}

func (p *ComparisonPredicate) Explain() string {
	operandText := "<unknown>"
	if p.Operand != nil {
		// Use the tree-walking ExplainValue for readable output —
		// `age` / `(a + b)` / `CAST(1 AS STRING)` instead of the
		// bare Value.Name() which returns "field" / "arith" / "cast".
		operandText = values.ExplainValue(p.Operand)
	}
	if p.Comparison.Type.IsUnary() {
		return fmt.Sprintf("%s %s", operandText, p.Comparison.Type.Symbol())
	}
	rhs := formatComparisonRHS(p.Comparison.Operand)
	return fmt.Sprintf("%s %s %s", operandText, p.Comparison.Type.Symbol(), rhs)
}

// formatComparisonRHS renders the RHS of a binary comparison.
//
// Only LEAF constants (ConstantValue / NullValue / BooleanValue)
// unwrap to a Go-native literal and route through
// formatCompareOperand for the SQL-ish literal form (quoted
// strings, X'…' for bytes, paren-list for IN). Composite values —
// `CAST(5 AS INT)`, `1 + 2`, `CAST(name AS STRING)` — render via
// ExplainValue so the user-written shape survives in Explain even
// when IsConstantValue would say it's foldable. Folding happens at
// the simplifier level, not in the rendering layer.
//
// The nil case handles the IS [NOT] NULL / IS [NOT] DISTINCT FROM
// NULL shape where Operand is genuinely missing — callers only reach
// here from the binary-comparison branch so "NULL" is the right
// text for a nil RHS Value.
func formatComparisonRHS(v values.Value) string {
	if v == nil {
		return "NULL"
	}
	switch v.(type) {
	case *values.ConstantValue, *values.NullValue, *values.BooleanValue:
		if lit, ok := values.EvaluateConstant(v); ok {
			return formatCompareOperand(lit)
		}
	}
	return values.ExplainValue(v)
}

// formatCompareOperand renders a Go-native RHS literal in a
// form consistent with ExplainValue (strings quoted, []any rendered
// as a paren list for IN). Falls back to fmt.Sprintf("%v", …) for
// unfamiliar types so Explain never blows up on a surprise.
func formatCompareOperand(v any) string {
	switch x := v.(type) {
	case nil:
		return "NULL"
	case bool:
		if x {
			return "TRUE"
		}
		return "FALSE"
	case string:
		return "'" + x + "'"
	case []byte:
		// SQL hex-literal: `X'0102'` — matches BINARY/VARBINARY.
		// Mirrors cmpAny's []byte branch (added this PR) so Explain
		// is consistent with the comparator dispatch.
		const hex = "0123456789abcdef"
		buf := make([]byte, 0, 3+2*len(x))
		buf = append(buf, 'X', '\'')
		for _, b := range x {
			buf = append(buf, hex[b>>4], hex[b&0xf])
		}
		buf = append(buf, '\'')
		return string(buf)
	case [16]byte:
		// A UUID comparand flows as a neutral [16]byte (RFC-162); render the
		// canonical 8-4-4-4-12 form (matching tuple.UUID.String and the
		// driver-facing string) instead of the %v Go array literal, so EXPLAIN
		// of a residual UUID filter (e.g. `v <> '<uuid>'`, IS DISTINCT FROM) is
		// readable and injective.
		return fmt.Sprintf("'%x-%x-%x-%x-%x'", x[0:4], x[4:6], x[6:8], x[8:10], x[10:16])
	case []any:
		// IN-list: `(e1, e2, e3)` — same rendering style as SQL.
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = formatCompareOperand(e)
		}
		return "(" + strings.Join(parts, ", ") + ")"
	default:
		return fmt.Sprintf("%v", v)
	}
}
