package planner

import (
	"errors"
	"slices"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/query/lower"
	"fdb.dev/internal/relational/query/semantic"
	api "fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
	recordlayer "fdb.dev/pkg/recordlayer"
)

// aggBinding is which column of a block's aggCols each call of its aggregate was
// built from. The builder knows it and the operand binding needs it: a column's
// operand resolves into the call it fed and into no other. Reconstructing it from
// the calls' text (a fold of identifiers and string literals alike) was RFC-241's
// defect, where two aggregates that differ in a literal's case wrote each other's
// slot. It is the planner's own record, not the logical plan's: the operator
// carries no parse-time positions.
type aggBinding struct {
	op    *logical.LogicalAggregate
	calls []aggCallSource // parallel to op.Calls
	cols  int             // len(aggCols) the calls were built from
}

// aggCallSource is the column one call was built from, and what that column was
// then: the node of its argument, which no later rewrite of aggCols shares with
// another column.
type aggCallSource struct {
	col int // the index in aggCols; -1 for the synthesized COUNT(*)
	fn  string
	// distinct is whether the column was DISTINCT.
	distinct bool
	// arg is the node of the argument when it is an expression. A bare column has
	// no node: segs, its segments, hold it instead.
	arg  antlrgen.IExpressionContext
	segs []string
	// call is the aggregate call the column was taken from, which no later rewrite
	// of the column's argument changes: it tells a plain-column argument or a star
	// from another.
	call *antlrgen.AggregateWindowedFunctionContext
}

func newAggCallSource(col int, ac aggSelectCol) aggCallSource {
	return aggCallSource{col: col, fn: unicode15.ToUpperString(ac.aggFunc), distinct: ac.aggDistinct, arg: ac.aggExpr, segs: slices.Clone(ac.aggArgSegs), call: ac.aggCall}
}

func newAggBinding(op *logical.LogicalAggregate, calls []aggCallSource, cols int) *aggBinding {
	return &aggBinding{op: op, calls: calls, cols: cols}
}

// callsOf is the indices of the calls built from the column at col.
func (b *aggBinding) callsOf(col int) []int {
	var out []int
	for i, c := range b.calls {
		if c.col == col {
			out = append(out, i)
		}
	}
	return out
}

// check refuses a binding that no longer describes the aggregate and the columns in
// hand: it was recorded for another operator (the block was rebuilt, and the
// operator in hand is the rebuild's or the old one's), or the columns moved after
// it was. The refusal is identity, never text: the operator is the one recorded,
// each column still has the function, the DISTINCT-ness and the argument node it
// had, and the population is the one the calls were built from.
func (b *aggBinding) check(agg *logical.LogicalAggregate, aggCols []aggSelectCol) error {
	if b.op != agg {
		return api.NewError(api.ErrCodeInternalError,
			"the aggregate binding was recorded for another operator: the block was rebuilt after it was recorded")
	}
	if len(b.calls) != len(agg.Calls) {
		return api.NewErrorf(api.ErrCodeInternalError,
			"the aggregate binding is %d entries for %d calls", len(b.calls), len(agg.Calls))
	}
	if b.cols != len(aggCols) {
		return api.NewErrorf(api.ErrCodeInternalError,
			"aggregate columns moved between lowering and operand binding: recorded %d, have %d", b.cols, len(aggCols))
	}
	for i, c := range b.calls {
		if c.col < 0 {
			continue // synthesized COUNT(*): no parsed column, no operand
		}
		if c.col >= len(aggCols) {
			return api.NewErrorf(api.ErrCodeInternalError, "aggregate call %d names parsed column %d of %d", i, c.col, len(aggCols))
		}
		ac, call := aggCols[c.col], agg.Calls[i]
		if got := newAggCallSource(c.col, ac); got.fn != c.fn || got.distinct != c.distinct || got.arg != c.arg || got.call != c.call || !slices.Equal(got.segs, c.segs) ||
			call.Func != c.fn || call.Distinct != c.distinct {
			return api.NewErrorf(api.ErrCodeInternalError,
				"aggregate call %d (%s, distinct=%v) no longer matches parsed column %d (%s, distinct=%v)",
				i, call.Func, call.Distinct, c.col, got.fn, got.distinct)
		}
	}
	return nil
}

// errNoAggregateBinding is the planner's own defect: both builders of an aggregate
// record its binding, so an aggregate that has none was built by a producer that
// does not say which column each call came from, and its operands cannot be bound.
func errNoAggregateBinding() error {
	return api.NewError(api.ErrCodeInternalError,
		"the aggregate was built with no binding of its calls to the block's columns")
}

// bindAggregate binds the operands of op's aggregate and the values of its group
// keys, and checks that the columns the block groups are grouped.
func bindAggregate(op logical.LogicalOperator, sq *selectQuery, md *recordlayer.RecordMetaData, templateName string, cteScopes map[string]semantic.ScopeSource) error {
	agg := findAggregate(op)
	if agg == nil {
		return nil
	}
	if sq.aggBind == nil {
		return errNoAggregateBinding()
	}
	if err := sq.aggBind.check(agg, sq.aggCols); err != nil {
		return err
	}
	resolver := buildProjectionResolverWithCTEScopes(sq, md, templateName, cteScopes)
	if resolver == nil {
		return nil
	}
	operands, err := resolveAggregateCallOperands(resolver, agg, sq)
	if err != nil {
		return err
	}
	agg.AggregateOperands = operands

	// Resolve GROUP BY key Values. Two sources:
	//   - COMPUTED keys (`GROUP BY x.col1 + x.col2`) carry a parse expr in
	//     sq.groupByExprs[i] → resolve through the key's walk.
	//   - SIMPLE column keys (`GROUP BY V`) do NOT populate groupByExprs, so they
	//     fall through to the translator's bare FieldValue{V} fallback. For a bare
	//     key that binds to a lateral-unnest SHADOWING source (`FROM t, t.arr AS V,
	//     u` where a LATER FROM item u also has a column V), that bare FieldValue
	//     reads the merged row's bare `V` key — which mergeRows overwrites
	//     last-leg-wins with u.V — so grouping happens on the LATER table's column,
	//     not the shadowing unnest element (P2a, silent-wrong
	//     grouping). Route the simple key through ResolveColumnShadowingQualified —
	//     the SAME helper the projection (buildSelectShell) and ORDER-BY
	//     (qualifyShadowedSortKeys) paths use — so a key that binds to the unnest
	//     resolves to the QUALIFIED `V.V` (which mergeRows preserves verbatim),
	//     grouping on the unnest element. An explicitly-qualified `u.V` key binds to
	//     u's real source (not Shadowing) → ok=false → left for the bare fallback,
	//     so the control (group by the later column) is unaffected. RFC-142.
	if err := resolveAggregateGroupKeyValues(resolver, agg, sq); err != nil {
		return err
	}
	if err := groupByOutputConstructionPullUp(agg); err != nil {
		return err
	}
	return validateGroupColumnCoverage(sq, agg)
}

// resolveAggregateCallOperands resolves each aggregate column's operand Value
// into the calls it produced.
func resolveAggregateCallOperands(resolver *expr.Resolver, agg *logical.LogicalAggregate, sq *selectQuery) ([]values.Value, error) {
	operands := make([]values.Value, len(agg.Calls))
	if sq.aggBind == nil {
		return nil, errNoAggregateBinding()
	}
	walker, cols, err := sq.aggColumns()
	if err != nil {
		return nil, err
	}
	err = lower.AggregateOperands(walker, resolver, cols, func(aggColIdx int, operand lower.OperandWalk, orderBy []lower.OperandWalk) error {
		ac := sq.aggCols[aggColIdx]
		// A PLAIN-column aggregate arg (`MIN(pid)`, `MIN(c2.pid)`) carries
		// aggArg only — the parser's resolveArg captures no aggExpr for a bare
		// FullColumnName. It must STILL resolve here: the translator's
		// bare-column lazy read keeps a qualified arg as ONE opaque dotted
		// FieldValue{"C2.PID"}, which key-misses the scan row's bare "PID" at
		// accumulation and silently aggregates NULL (a sub-planned scalar
		// subquery's rows carry bare keys only). COUNT(*) has neither and skips.
		if ac.aggFunc == "" || (ac.aggExpr == nil && ac.aggArg == "") {
			return nil
		}
		// A HAVING that repeats a SELECT-list aggregate
		// (`SELECT SUM(x) … HAVING SUM(x) > k`) can create a SECOND slot with
		// the same call shape, so a column may feed several calls; leaving any
		// of them unresolved makes the translator fall back to the lazy
		// bare-column read, whose flat dotted operand refs the ordinal frontier
		// cannot resolve.
		//
		// Which calls this column produced is a fact the builder RECORDED
		// (aggBinding), not one to be reconstructed from a rendering: that text
		// carries identifiers and string literals alike, and a fold matched
		// `…'us'…` against `…'US'…`, so both columns wrote both slots and the
		// second clobbered the first (RFC-241).
		idxs := sq.aggBind.callsOf(aggColIdx)
		if len(idxs) == 0 {
			return nil
		}
		v, ok, err := aggColOperandValue(resolver, ac, operand)
		if err != nil {
			return err
		}
		if !ok {
			return nil
		}
		for _, idx := range idxs {
			operands[idx] = v
		}
		if len(ac.aggOrderBy) > 0 {
			return aggOrderByError(orderBy)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return operands, nil
}

// aggColOperandValue resolves one aggregate column's operand; ok is false when
// the column is left to the translator's text path. walk is the walk of its
// argument expression, nil for a column with none.
func aggColOperandValue(resolver *expr.Resolver, ac aggSelectCol, walk lower.OperandWalk) (v values.Value, ok bool, _ error) {
	if walk != nil {
		walked, err := walk()
		if err != nil {
			if mapped := mapPredicateWalkError(err); mapped != nil {
				return nil, false, mapped
			}
			return nil, false, nil
		}
		v = walked
	} else {
		// Plain-column arg: resolve through the semantic scope
		// (ResolveIdentifier — the same resolution a WHERE reference gets),
		// so a qualified `c2.pid` binds against its FROM source instead of
		// surviving as opaque dotted text. Unresolvable → fall through to
		// the text path (fail-soft).
		bareArg := ac.aggArgBare
		if bareArg == "" {
			bareArg = ac.aggArg
		}
		qv, rerr := resolver.ResolveIdentifierPath(
			colRefIdentifiers(bareArg, ac.aggArgQualifier, ac.aggArgQualified, ac.aggArgSegs),
		)
		if rerr != nil || qv == nil {
			var unresArg *expr.UnresolvableOrdinalError
			if errors.As(rerr, &unresArg) {
				return nil, false, unresArg
			}
			return nil, false, nil
		}
		v = qv
	}
	return v, true, nil
}

// aggOrderByError resolves an aggregate's ORDER BY keys and reports the
// diagnostic for the clause (ARRAY_AGG ORDER BY is unsupported).
func aggOrderByError(orderBy []lower.OperandWalk) error {
	for _, walk := range orderBy {
		if _, err := walk(); err != nil {
			if mapped := mapPredicateWalkError(err); mapped != nil {
				return mapped
			}
			return err
		}
	}
	return api.NewError(api.ErrCodeUnsupportedQuery, "an ORDER BY clause is not supported for ARRAY_AGG()")
}
