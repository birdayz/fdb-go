// Portions derived from FoundationDB Record Layer (LogicalOperator.java,
// QueryVisitor.java, RecordConstructorValue.java, Expressions.java,
// and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package logical

import (
	"fmt"
	"strings"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
)

// GroupKey is one GROUP BY key in structured form (RFC-180 F-3): the display
// text is a rendering for output naming and diagnostics, never re-parsed;
// qualification and segments are parse-tree truth; Value is the resolved key
// (expressions always resolve; a bare column's Value is filled by the upgrade
// passes, nil = lazy bare read).
type GroupKey struct {
	Display   string
	Bare      string // last segment of a bare column ref; "" for expression keys
	Qualifier string // leading segment(s) when qualified; "" otherwise
	Qualified bool   // parse-tree segment count > 1
	// Segs is the FULL ordered segment list of a bare column reference
	// (`r.v.z` -> [R V Z]); nil for expression keys. Qualifier joins the
	// leading segments into one string and so cannot say where one segment
	// ends and the next begins — `R.V` reads as a source alias, which is why
	// a grouping key that descends INTO a struct column could only be
	// resolved once the segments travelled with it. Resolution consumes Segs;
	// Qualifier/Display remain renderings.
	Segs  []string
	Value values.Value
}

// LogicalAggregate runs GROUP BY + aggregate functions on its child.
// GroupKeys are the grouping-column expressions; Calls holds the
// structured aggregate calls (see AggregateCall) with parallel Aliases.
type LogicalAggregate struct {
	Input     LogicalOperator
	GroupKeys []GroupKey
	// Calls is the SOLE aggregate-call representation. Builders populate it
	// from the parse tree; the translator requires it (RFC-180 F-3 retired
	// the parallel display-text slice).
	Calls                []AggregateCall
	Aliases              []string       // parallel to Calls
	AggregateOperands    []values.Value // resolved operand Values (parallel to Calls); nil slot = use text
	HasDistinctAggregate bool           // true when any aggregate uses DISTINCT (e.g. COUNT(DISTINCT x))
	// HasHaving: the query carried a HAVING clause. Presence SENTINEL only
	// (RFC-180 F-3 — the former canonical-text field was never re-parsed):
	// the translator declines when HasHaving is set but HavingPredicate is
	// nil, so an unstructured HAVING can never be silently dropped.
	HasHaving              bool
	HavingPredicate        predicates.QueryPredicate
	HavingExistsSubqueries []ExistsSubquery // EXISTS subquery plans inside HAVING
	HavingScalarSubqueries []ScalarSubquery // scalar subquery plans inside HAVING
	// OutputSlots is the visible SQL SELECT contract in SELECT-list order.
	// NativeOrdinal addresses the aggregate's physical output row
	// [GroupKeys..., Calls...]; -1 marks a computed post-aggregate item.
	// The aggregate keeps producing its native row until the legal projection
	// boundary above ORDER BY, where this contract is materialized. Public
	// labels live exclusively on that Project and are not producer identity.
	OutputSlots []AggregateOutputSlot
	// CallProvenance maps each Calls entry to the parsed aggregate column that
	// produced it, and CallProvenanceCols records how many such columns the
	// producer walked. HasCallProvenance says whether a producer recorded any —
	// distinct from the slice being nil, which is also what CONSUMED looks like.
	//
	// It exists because the operand-resolution pass used to RECONSTRUCT this
	// correspondence by case-folding the operand's rendered text. That text
	// carries identifiers AND string literals, and a fold cannot tell them
	// apart, so two aggregates differing only in a literal's case matched each
	// other and the second write clobbered the first — a silent wrong answer
	// (RFC-241). The producer already knew the correspondence; this carries it
	// instead of having it guessed.
	//
	// PARSER PROVENANCE, NOT PLAN STRUCTURE. Two obligations follow, and both
	// are load-bearing rather than tidiness:
	//   - the operand-resolution pass NILS both on every exit, so nothing
	//     downstream can read parse-time positions off a logical node;
	//   - neither may reach memo identity, or two structurally identical
	//     GroupByExpressions differing only in provenance would land in
	//     different groups. That holds by construction today: this type never
	//     enters the cascades package, it is translated into
	//     expressions.GroupByExpression first.
	CallProvenance     []AggCallProvenance
	CallProvenanceCols int
	HasCallProvenance  bool
	// OuterCorrelations is Java's outerCorrelations as
	// LogicalOperator.generateGroupBy receives them: the runtime correlations
	// of the enclosing query blocks. They are constant for every row the
	// aggregate consumes, so a post-aggregate value correlated only to them is
	// composable from the aggregate output (SemanticAnalyzer.isComposableFrom's
	// constantCorrelations arm) and pulls up unchanged (Expressions.pullUp's
	// constantAliases). Nil for a block with no enclosing sources.
	OuterCorrelations map[values.CorrelationIdentifier]struct{}
}

// CorrelatedOnlyToOuter reports whether v is correlated, and only to
// OuterCorrelations: a value every aggregated row sees as the same constant,
// e.g. the outer `w.f` in `(SELECT COUNT(*) + w.f FROM h)`.
func (a *LogicalAggregate) CorrelatedOnlyToOuter(v values.Value) bool {
	return a != nil && CorrelatedOnlyTo(v, a.OuterCorrelations)
}

// CorrelatedOnlyTo reports whether v is correlated, and only to aliases in set.
func CorrelatedOnlyTo(v values.Value, set map[values.CorrelationIdentifier]struct{}) bool {
	if v == nil || len(set) == 0 {
		return false
	}
	corr := values.GetCorrelatedToOfValue(v)
	if len(corr) == 0 {
		return false
	}
	for c := range corr {
		if _, in := set[c]; !in {
			return false
		}
	}
	return true
}

// AggCallProvenance records which parsed aggregate column produced one
// AggregateCall, and what that column's operand rendered to BEFORE the
// producer's qualifier strip.
//
// The pre-strip text is the load-bearing part. The producer names a call's
// operand as `strip(arg)` — the strip removes a same-source qualifier, and on
// the derived-table path it is non-empty — while a consumer holding only
// `aggCols` can recompute `arg` and has no way to reproduce `strip`. Comparing
// the stripped text against a recomputed unstripped one rejects valid queries:
// `SELECT SUM(d.a + d.b) FROM (SELECT a, b FROM sales) d` renders `D.A+D.B`,
// stores `A+D.B`, and matches neither spelling.
//
// So the comparison happens on the pre-strip form, which both sides can produce
// from the same renderer. That is not a paired assertion that moves together: it
// is frozen here at production and recomputed at consumption from the live
// columns, so a change to the renderer moves both and passes (correctly — a
// re-rendering does not invalidate the correspondence), while a change to the
// COLUMNS moves one side only, which is the event being watched.
type AggCallProvenance struct {
	// AggColIdx is the index of the producing column; -1 for the synthesized
	// COUNT(*), which has no parsed column and no operand to resolve.
	AggColIdx int
	// Operand is that column's operand text as rendered BEFORE strip.
	Operand string
}

// AggregateOutputSlot preserves one visible aggregate SELECT item after the
// parser's internal key/call harvesting and reordering. SelectOrdinal is
// one-based and unique. NativeOrdinal is zero-based into
// [group keys..., aggregate calls...], or -1 for a computed expression.
type AggregateOutputSlot struct {
	SelectOrdinal int
	NativeOrdinal int
}

// AggregateCall is the STRUCTURED form of one aggregate in the SELECT list,
// captured from the parse tree at build time — function, operand text (for
// result-map keying), and the star/distinct/bare-column classification. The
// translator consumes this instead of re-parsing the display text in
// Aggregates: a missing entry is a typed decline, never a string split
// (RFC-180 F-1 — the text reparse mangled nested arithmetic and silently
// dropped HAVING groups).
type AggregateCall struct {
	Func     string // upper-case aggregate function name (COUNT/SUM/MIN/MAX/AVG)
	Operand  string // canonical operand text; "*" for COUNT(*)
	Star     bool   // COUNT(*) (or COUNT(<non-null const>) collapsed to it)
	Distinct bool
	// IgnoreNulls and Limit are ARRAY_AGG's options (values.ArrayAggNoLimit
	// when uncapped).
	IgnoreNulls bool
	Limit       int
	// BareColumn: the operand is a single column reference PER THE PARSE
	// TREE — a lazy FieldValue read of Operand is well-defined without
	// catalog resolution. False for computed/expression operands, which
	// require a resolved Value.
	BareColumn bool
	// Qualified: a BareColumn operand carried a table qualifier PER THE
	// PARSE TREE (FullId segment count > 1) — never a dot scan of the
	// rendered name, which a delimited identifier containing a literal dot
	// would false-positive. Always false for computed operands; consumers
	// gating on qualification fall back to a conservative canonical-text
	// scan there (a dot inside a computed rendering only ever comes from a
	// real qualified reference or a quoted literal, and the gate is
	// optimization-only).
	Qualified bool
	// Bare/Qualifier are the SEGMENTS behind Operand for a BareColumn — the
	// last segment and the leading one(s). Qualified already said whether a
	// qualifier exists; these say what it IS, which is what a consumer needs to
	// resolve the operand WITHOUT slicing the rendered text apart at its first
	// dot. Empty for computed operands and for producers that have not been
	// taught to carry them; read them only through Ref().
	Bare      string
	Qualifier string
}

// Ref is the operand's segment triple, reconciled against its canonical text.
// A COUNT(*) or computed operand captures nothing: its Operand is a rendering,
// and BareColumn is what says so.
func (c AggregateCall) Ref() ColumnRef {
	if c.Star || !c.BareColumn {
		return ColumnRef{}
	}
	return ColumnRefFor(c.Bare, c.Qualifier, c.Qualified, c.Operand)
}

// CanonicalName renders the call as `FUNC(OPERAND)`,
// `FUNC(DISTINCT OPERAND)` or `COUNT(*)` — the alias-free output-column name
// for an aggregate. The FUNC half is upper because it is written that way from
// an enum, never folded from the SQL; the OPERAND half is whatever the producer
// minted and is not touched here.
//
// Not every consumer folds case: normalizeAggOutputName and
// normalizeAggregateBindingName strip whitespace only (RFC-237), and several
// consumers compare exactly. The upper-case Func is safe because it is a
// literal, not because a fold on the far side rescues it. (Consumers that
// apply their own strings.ToUpper, like the aggTypes map, fold symmetrically
// on write and read, so that is a consistent key, not a naming decision.)
func (c AggregateCall) CanonicalName() string {
	if c.Star {
		return c.Func + "(*)"
	}
	if c.Distinct {
		return c.Func + "(DISTINCT " + c.Operand + ")"
	}
	return c.Func + "(" + c.Operand + ")"
}

func NewAggregate(input LogicalOperator, groupKeys []GroupKey, calls []AggregateCall, aliases []string, hasHaving bool) *LogicalAggregate {
	return &LogicalAggregate{
		Input:     input,
		GroupKeys: groupKeys,
		Calls:     calls,
		Aliases:   aliases,
		HasHaving: hasHaving,
	}
}

// CallsFromAggCol returns the indices of the Calls entries produced by the
// parsed aggregate column at aggColIdx. Usually one; more than one only when
// the same column feeds several calls. Empty when the provenance table is
// absent, which is a producer that resolved its own operands.
//
// Callers must have validated the table first — this trusts it.
func (a *LogicalAggregate) CallsFromAggCol(aggColIdx int) []int {
	var out []int
	for i, p := range a.CallProvenance {
		if p.AggColIdx == aggColIdx {
			out = append(out, i)
		}
	}
	return out
}

func (a *LogicalAggregate) Children() []LogicalOperator { return []LogicalOperator{a.Input} }
func (a *LogicalAggregate) Explain(indent string) string {
	aggs := make([]string, len(a.Calls))
	for i, c := range a.Calls {
		if i < len(a.Aliases) && a.Aliases[i] != "" {
			aggs[i] = fmt.Sprintf("%s AS %s", c.CanonicalName(), a.Aliases[i])
		} else {
			aggs[i] = c.CanonicalName()
		}
	}
	keyNames := make([]string, len(a.GroupKeys))
	for i, k := range a.GroupKeys {
		keyNames[i] = k.Display
	}
	line := fmt.Sprintf("%sAggregate(group=[%s], agg=[%s]", indent,
		strings.Join(keyNames, ", "), strings.Join(aggs, ", "))
	if a.HavingPredicate != nil {
		line += ", having=" + a.HavingPredicate.Explain()
	} else if a.HasHaving {
		line += ", having=<unresolved>"
	}
	line += ")"
	return fmt.Sprintf("%s\n%s", line, a.Input.Explain(indent+"  "))
}

// --- Binary operators (two children) -------------------------------

// JoinKind mirrors the SQL join flavour.
type JoinKind int

const (
	JoinInner JoinKind = iota
	JoinLeft
	JoinRight
	JoinFull // FULL OUTER JOIN (Go-only extension; Java has no outer joins)
)

func (k JoinKind) String() string {
	switch k {
	case JoinLeft:
		return "LeftJoin"
	case JoinRight:
		return "RightJoin"
	case JoinFull:
		return "FullJoin"
	default:
		return "InnerJoin"
	}
}

// BoundJoinPredicate retains ON provenance before existential folding. The
// source identities describe the left-to-current frame, never later joins.
type BoundJoinPredicate struct {
	Predicate       predicates.QueryPredicate
	Exists          []ExistsSubquery
	VisibleBindings []values.CorrelationIdentifier
}

// LogicalJoin combines two children. Empty OnText means "no ON
// condition" (comma cross-join form — the outer WHERE provides the
// predicate). OnPredicate is the optional structured form (used by
// the catalog-aware walker); when non-nil, it takes precedence over
// OnText for Cascades lowering.
type LogicalJoin struct {
	BoundOn     *BoundJoinPredicate
	Left        LogicalOperator
	Right       LogicalOperator
	Kind        JoinKind
	OnText      string
	OnPredicate any // predicates.QueryPredicate when set
	// OnExistsSubqueries carries EXISTS subqueries lifted from the ON clause
	// (RFC-154 §5) BETWEEN two builder steps only: upgradeJoinOnPredicates
	// parks them here and the block's last step, foldInnerOnExistsIntoWhere,
	// moves them into the block's WHERE filter (an inner join's ON is a WHERE
	// conjunct — Java's QueryVisitor folds it there). A join reaching the
	// translator never carries one; the translator asserts that. Only ever
	// populated for INNER joins (OUTER EXISTS-in-ON is rejected — RFC-154
	// §5.2b).
	OnExistsSubqueries []ExistsSubquery
}

func NewJoin(left, right LogicalOperator, kind JoinKind, on string) *LogicalJoin {
	return &LogicalJoin{Left: left, Right: right, Kind: kind, OnText: on}
}

// NewJoinWithPredicate builds a LogicalJoin with a structured ON predicate.
func NewJoinWithPredicate(left, right LogicalOperator, kind JoinKind, pred any) *LogicalJoin {
	return &LogicalJoin{Left: left, Right: right, Kind: kind, OnPredicate: pred}
}

func (j *LogicalJoin) Children() []LogicalOperator {
	return []LogicalOperator{j.Left, j.Right}
}

func (j *LogicalJoin) Explain(indent string) string {
	header := fmt.Sprintf("%s%s", indent, j.Kind.String())
	if j.OnText != "" {
		header += "(on " + j.OnText + ")"
	}
	return fmt.Sprintf("%s\n%s\n%s", header, j.Left.Explain(indent+"  "), j.Right.Explain(indent+"  "))
}

// LogicalUnion ties together two (or more) children with UNION [ALL]
// semantics. Distinct = true applies a DISTINCT dedup across the
// union.
type LogicalUnion struct {
	Inputs   []LogicalOperator
	Distinct bool
}

func NewUnion(inputs []LogicalOperator, distinct bool) *LogicalUnion {
	return &LogicalUnion{Inputs: inputs, Distinct: distinct}
}

func (u *LogicalUnion) Children() []LogicalOperator {
	return append([]LogicalOperator(nil), u.Inputs...)
}

func (u *LogicalUnion) Explain(indent string) string {
	tag := "UnionAll"
	if u.Distinct {
		tag = "UnionDistinct"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s%s", indent, tag)
	for _, in := range u.Inputs {
		fmt.Fprintf(&b, "\n%s", in.Explain(indent+"  "))
	}
	return b.String()
}
