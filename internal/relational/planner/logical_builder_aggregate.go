// Portions derived from FoundationDB Record Layer (LogicalOperator.java),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"sort"
	"strings"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/unicode15"
	"github.com/antlr4-go/antlr/v4"
)

const (
	computedAggregateOutputOrdinal = -1
	invalidAggregateOutputOrdinal  = -2
)

// aggregateColumnsInSelectOrder returns visible aggregate-query SELECT items
// ordered by their immutable SQL SELECT ordinal. aggCols itself is an internal
// work list: classification may prepend group keys and append hidden
// HAVING/ORDER BY accumulators, so its slice order is never an output contract.
func aggregateColumnsInSelectOrder(aggCols []aggSelectCol) []int {
	indices := make([]int, 0, len(aggCols))
	for i := range aggCols {
		if aggCols[i].visible {
			indices = append(indices, i)
		}
	}
	sort.SliceStable(indices, func(i, j int) bool {
		return aggCols[indices[i]].selectOrdinal < aggCols[indices[j]].selectOrdinal
	})
	return indices
}

func visibleAggregateOutputColumns(aggCols []aggSelectCol, countStar bool, countStarAlias string) []aggSelectCol {
	if !countStar {
		return aggCols
	}
	return []aggSelectCol{{
		outName:       countStarAlias,
		outputAliased: countStarAlias != "",
		selectOrdinal: 1,
		aggFunc:       "COUNT",
		aggArg:        "*",
		visible:       true,
	}}
}

// logicalAggregateCalls is the single aggregate-call construction authority
// shared by both SQL builders. A sole visible COUNT(*) is synthetic in parser
// state, but HAVING/ORDER BY may have harvested additional hidden aggCols. Keep
// native order [visible COUNT(*), hidden calls in parser order], suppressing a
// harvested duplicate COUNT(*) only; the public OutputSlots are built
// separately from visibleAggregateOutputColumns and therefore never expose a
// hidden call.
func logicalAggregateCalls(
	aggCols []aggSelectCol,
	countStar bool,
	strip func(string) string,
) ([]logical.AggregateCall, []logical.AggCallProvenance, bool) {
	calls := make([]logical.AggregateCall, 0, len(aggCols)+1)
	// provenance stays PARALLEL to calls: every append below appends to both,
	// and every `continue` skips both. Letting them drift is the same class of
	// silent misbinding RFC-241 removed, so the two appends are deliberately
	// adjacent at each site rather than factored apart.
	provenance := make([]logical.AggCallProvenance, 0, len(aggCols)+1)
	hasDistinct := false
	if countStar {
		calls = append(calls, logical.AggregateCall{Func: "COUNT", Operand: "*", Star: true})
		provenance = append(provenance, logical.AggCallProvenance{AggColIdx: -1, Operand: "*"})
	}
	for aggColIdx, ac := range aggCols {
		if ac.aggFunc == "" {
			continue
		}
		// ONE derivation, shared with the consumer that validates against it
		// (aggColOperandText). Duplicating it is what re-opens RFC-241: the
		// two sides agreeing is the whole mechanism, and an asserted agreement
		// between two copies is not enforced by anything.
		arg := aggColOperandText(ac)
		// Recorded BEFORE the strip. A consumer holding only aggCols can
		// recompute this form and cannot reproduce strip, so this is the only
		// text the two sides can compare on. See logical.AggCallProvenance.
		preStrip := arg
		arg = strip(arg)
		call := logical.AggregateCall{
			Func:       unicode15.ToUpperString(ac.aggFunc),
			Operand:    arg,
			Star:       arg == "*",
			Distinct:   ac.aggDistinct,
			BareColumn: ac.aggArg != "" && ac.aggExpr == nil,
			Qualified:  ac.aggArgQualified,
			// The SEGMENTS behind arg, reconciled downstream against the
			// rendering above (`strip` may have removed a qualifier prefix, in
			// which case the triple no longer spells what Operand carries).
			Bare:        ac.aggArgBare,
			Qualifier:   ac.aggArgQualifier,
			IgnoreNulls: ac.aggIgnoreNulls,
			Limit:       ac.aggLimit,
		}
		if countStar && call.Func == "COUNT" && call.Star && !call.Distinct {
			continue
		}
		hasDistinct = hasDistinct || call.Distinct
		calls = append(calls, call)
		provenance = append(provenance, logical.AggCallProvenance{
			AggColIdx: aggColIdx,
			Operand:   preStrip,
		})
	}
	return calls, provenance, hasDistinct
}

// aggregateOutputSQLName never publishes an accumulator rendering as a name.
// An unaliased direct grouping column inherits its identifier; an expression
// remains unnamed until the result schema materializes its positional label.
func aggregateOutputSQLName(ac aggSelectCol) string {
	if ac.outputAliased {
		return ac.outName
	}
	return ac.outputInheritedName
}

func aggregateProjectionItem(ac aggSelectCol, strip func(string) string) (name, alias string, expr antlrgen.IExpressionContext) {
	switch {
	case ac.outExpr != nil && ac.aggFunc == "":
		name = canonicalTextOf(ac.outExpr)
		expr = ac.outExpr
		// A direct column reference computed above the aggregate (a
		// correlation, correlatedGroupColumnsToComputed) keeps its column
		// name, as a grouping-key read does; other computed items inherit none.
		if ac.outputAliased && ac.outName != "" {
			alias = ac.outName
		} else if ac.outputInheritedName != "" {
			alias = ac.outputInheritedName
		}
	case ac.aggFunc != "":
		name = ac.aggFunc + "(" + strip(aggColOperandText(ac)) + ")"
		if ac.outputAliased && ac.outName != "" {
			alias = ac.outName
		}
	case ac.groupCol != "":
		name = strip(ac.groupCol)
		// Authored AS remains explicit even if it equals the execution key.
		// A rebased GROUP BY alias instead inherits its original SELECT name;
		// only its physical output spelling changes, not AS provenance.
		if ac.outputAliased && ac.outName != "" {
			alias = ac.outName
		} else if ac.outputInheritedName != "" && ac.outputInheritedName != name {
			alias = ac.outputInheritedName
		}
	}
	return name, alias, expr
}

// buildAggregateOutputSlots captures the public SELECT contract while the
// parser's structural key/call identities are still available. The aggregate's
// runtime ABI remains [keys..., calls...]; every direct visible item points to
// that ABI by ordinal, never by its possibly-colliding label.
func buildAggregateOutputSlots(keys []logical.GroupKey, aggCols []aggSelectCol, strip func(string) string) []logical.AggregateOutputSlot {
	callOrdinal := make(map[int]int, len(aggCols))
	nextCall := 0
	for i, ac := range aggCols {
		if ac.aggFunc == "" {
			continue
		}
		callOrdinal[i] = len(keys) + nextCall
		nextCall++
	}

	indices := aggregateColumnsInSelectOrder(aggCols)
	slots := make([]logical.AggregateOutputSlot, 0, len(indices))
	for _, colIdx := range indices {
		ac := aggCols[colIdx]
		native := invalidAggregateOutputOrdinal
		switch {
		case ac.outExpr != nil && ac.aggFunc == "":
			native = computedAggregateOutputOrdinal
		case ac.aggFunc != "":
			native = callOrdinal[colIdx]
		case ac.groupCol != "":
			// An unqualified column reference has no qualifier to strip: its
			// quoted name may itself start with `<source>.`.
			groupName := ac.groupCol
			if len(ac.groupColSegs) != 1 {
				groupName = strip(ac.groupCol)
			}
			qualifierStripped := !unicode15.EqualFold(groupName, ac.groupCol)
			for i, key := range keys {
				same := false
				switch {
				case ac.groupColValue != nil && key.Value != nil:
					same = groupKeysPullUpEqual(ac.groupColValue, key.Value)
				case qualifierStripped:
					// The builder deliberately collapsed a same-source
					// qualifier on both the GroupKey and aggregate output, so
					// the two POST-STRIP renderings are the identity. It is
					// Display rather than Bare because a key that DESCENDS into
					// a struct keeps its segments through the strip
					// (`a.r.v.z` -> Display "R.V.Z", Bare "Z"), and Bare alone
					// would then name only the leaf — the slot went unbound and
					// the projection failed its native-ordinal contract. For a
					// flat stripped key Display and Bare are the same string,
					// so this is the previous rule at that shape.
					same = sameExprText(groupName, key.Display)
				case ac.groupColBare != "" && key.Bare != "":
					// Bare is an expression's text when the strip removed a
					// source prefix from one key but not the other
					// (`x.s = 'pq'` beside `s = 'PQ'`), so it is compared as
					// an expression: a literal's case is data.
					same = ac.groupColQualified == key.Qualified &&
						sameExprText(ac.groupColBare, key.Bare) &&
						(!ac.groupColQualified || unicode15.EqualFold(ac.groupColQualifier, key.Qualifier))
				default:
					// Expression-redirected GROUP BY items have no column
					// segments. Their parse-derived canonical rendering is
					// the remaining identity channel.
					same = sameExprText(strings.TrimSpace(strip(ac.groupCol)), strings.TrimSpace(key.Display))
				}
				if same {
					// FIRST-MATCH, AND THE REASON IT IS SAFE IS NOT THE ONE THAT
					// USED TO BE WRITTEN HERE. The old justification was that
					// duplicate grouping keys are rejected 42702 at aggregate
					// build time by the NAME-based gate, so at most one key can
					// match. That gate does not fire under a join:
					// visitSelectGroupBy computes its alias-strip prefix only
					// when `len(fs.joins) == 0`, so `GROUP BY a.r.v.z, r.v.z`
					// passes it, and this loop then binds A.R.V.Z to key 0 and
					// R.V.Z to key 1 — one match each by a name predicate that
					// cannot see they are the same column.
					//
					// What makes it safe NOW is groupByOutputConstructionPullUp,
					// which refuses two SEMANTICALLY equal grouping keys with
					// 42702 — the check Java performs at LogicalOperator.java:454
					// through the asserting Expressions.pullUp. It depends on
					// neither the alias strip, the presence of a join, nor any
					// post-aggregate reference existing.
					//
					// IT RUNS AFTER THIS LOOP, NOT BEFORE, and saying otherwise
					// would misdescribe the only thing keeping this `break`
					// honest. This builder runs inside visitSelectGroupBy
					// (plan_visitor_agg_order.go); the guard runs from
					// upgradeAggregateOperands (plan_visitor_simple_table.go), later in the
					// SAME plan build. So a
					// conflatable pair DOES reach this loop and DOES get bound to
					// slots 0 and 1 — measured — and what makes that harmless is
					// that the guard then fails the statement and the whole plan
					// is discarded. The wrong binding is built and thrown away; it
					// is never executed.
					//
					// ARMING CONDITION, stated so it is not already satisfied the
					// day it is written: this `break` must become a
					// collect-and-raise if the construction guard is REMOVED, made
					// conditional, or moved off this path — not if it is "moved
					// after slot construction", which is where it already is.
					native = i
					break
				}
			}
		}
		slots = append(slots, logical.AggregateOutputSlot{
			SelectOrdinal: ac.selectOrdinal,
			NativeOrdinal: native,
		})
	}
	return slots
}

// aggOperandCanonicalText renders an aggregate's non-bare-column argument into
// the operand segment of that aggregate's public output-column name
// (`SUM(<here>)`). It is the SOLE mint for that segment.
//
// It exists because canonicalTextOf is the wrong tool for a NAME. That helper
// returns the raw source slice, which carries the user's spelling — quotes,
// case and whitespace — and the two repairs applied downstream then destroyed
// the one part of the spelling that is load-bearing. `SUM("qty" * "price")`
// against a table whose columns really are named `qty` and `price` labelled the
// column `SUM("QTY"*"PRICE")`: quotes around names that contain none, and the
// case of both columns folded away. The same query's GROUP BY key labelled
// `qty`, verbatim, in the same row — two naming authorities over one table
// disagreeing about what its columns are called.
//
// So the operand is rendered ONCE, here, at the parse boundary. Every token is
// upper-cased — which is exactly what the downstream fold did, and is why an
// unquoted operand's label does not move — EXCEPT a delimited identifier, which
// contributes its inner text verbatim and without its quotes, because that text
// IS the name. Whitespace is dropped, matching the space-strip this replaces.
//
// Both properties matter and only together: upper-casing alone would keep the
// quotes, and stripping the quotes alone would still fold `"qty"` to `QTY`.
//
// Adjacent tokens that would read as one token once joined get a space between
// them (ast.OperandPiecesFuse): `a IS NULL` is `A IS NULL`, not the text of a
// column named `aisnull`, and the name is how a HAVING/ORDER BY aggregate finds
// the SELECT aggregate it repeats.
func aggOperandCanonicalText(ctx antlr.Tree) string {
	if ctx == nil {
		return ""
	}
	var b strings.Builder
	write := func(s string) {
		if ast.OperandPiecesFuse(b.String(), s) {
			b.WriteByte(' ')
		}
		b.WriteString(s)
	}
	var walk func(t antlr.Tree)
	walk = func(t antlr.Tree) {
		// A literal planned as a pool reference names it, so a reused plan's
		// operand text matches fresh planning of another value.
		switch n := t.(type) {
		case antlrgen.IConstantContext, *antlrgen.PreparedStatementParameterContext:
			if bound, ok := boundValueOf(n, n.(antlr.ParserRuleContext).GetStart()); ok {
				if ref, isRef := bound.(*values.ConstantObjectValue); isRef {
					write("@" + ref.ConstantID)
					return
				}
			}
		}
		if tn, ok := t.(antlr.TerminalNode); ok {
			sym := tn.GetSymbol()
			if sym == nil || sym.GetTokenType() == antlr.TokenEOF {
				return
			}
			switch sym.GetTokenType() {
			case antlrgen.RelationalParserDOUBLE_QUOTE_ID:
				write(ast.OperandDelimitedIdent(sym.GetText()))
				return
			}
			// Only a keyword, punctuation or unquoted identifier folds — the
			// plan-cache text's rule. A literal (string, B64, hex, number) is
			// DATA: the executor keys aggregate slots by this name, so
			// `COUNT(CASE WHEN s='x' …)` and `… s='X' …` must stay distinct.
			if foldsInCacheText(sym.GetTokenType()) {
				write(unicode15.ToUpperString(sym.GetText()))
			} else {
				write(sym.GetText())
			}
			return
		}
		for i := 0; i < t.GetChildCount(); i++ {
			walk(t.GetChild(i))
		}
	}
	walk(ctx)
	return b.String()
}

// canonicalTextOf renders an antlr context as source text. When
// possible (ctx is a ParserRuleContext with resolvable token
// positions), returns the ORIGINAL source text with whitespace
// intact — `WHERE id > 5` stays as `id > 5`, not `id>5`. Falls back
// to `GetText()` (token concatenation, whitespace stripped) when
// the context doesn't expose its token range.
//
// NOT for anything that becomes a user-visible NAME — see
// aggOperandCanonicalText for why the raw slice is the wrong input to a label.
//
// Until Phase 4.0 ports real QueryPredicates this is the surface
// LogicalFilter.PredicateText etc. carry into the Explain tree.
func canonicalTextOf(ctx any) string {
	if ctx == nil {
		return ""
	}
	// Fast path: parser rule context with start/stop tokens.
	if prc, ok := ctx.(antlr.ParserRuleContext); ok {
		start := prc.GetStart()
		stop := prc.GetStop()
		if start != nil && stop != nil && start.GetInputStream() != nil {
			return start.GetInputStream().GetTextFromInterval(
				antlr.NewInterval(start.GetStart(), stop.GetStop()),
			)
		}
	}
	// Fallback: GetText() concatenates tokens (no whitespace).
	if gt, ok := ctx.(interface{ GetText() string }); ok {
		return gt.GetText()
	}
	return ""
}
