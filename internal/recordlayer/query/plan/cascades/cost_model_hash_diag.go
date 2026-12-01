// Portions derived from FoundationDB Record Layer (PlanningCostModel.java,
// CardinalitiesProperty.java, UnmatchedFieldsCountProperty.java,
// ExpressionDepthProperty.java, and others),
// Copyright 2015-2019 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"context"
	"encoding/binary"
	"fmt"
	"hash"
	"hash/fnv"
	"io"
	"log/slog"
	"math"
	"reflect"
	"sync"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
)

func expressionDepth(e expressions.RelationalExpression, match func(expressions.RelationalExpression) bool) int {
	return expressionDepthRec(e, match, 0)
}

func expressionDepthRec(e expressions.RelationalExpression, match func(expressions.RelationalExpression) bool, depth int) int {
	if e == nil {
		return -1
	}
	if match(e) {
		return depth
	}
	// Sort-invariant depth, in parity with concretePlanDepth (RFC-190 190.2): an
	// InMemorySort is transparent — it contributes no depth level — so this
	// logical-fallback path measures depth the same way the physical path does
	// (and the same way Java's sort-node-free tree would). Reachable because the
	// recursion descends into physical children (firstPhysicalChild below), which
	// can be an InMemorySort.
	inc := 1
	if _, isSort := e.(*plans.RecordQueryInMemorySortPlan); isSort {
		inc = 0
	}
	best := -1
	for _, q := range e.GetQuantifiers() {
		ref := q.GetRangesOver()
		if ref == nil {
			continue
		}
		if child := firstPhysicalChild(ref); child != nil {
			d := expressionDepthRec(child, match, depth+inc)
			if d >= 0 && (best < 0 || d < best) {
				best = d
			}
		}
	}
	return best
}

func isTypeFilterExpression(e expressions.RelationalExpression) bool {
	_, ok := e.(*plans.RecordQueryTypeFilterPlan)
	return ok
}

func isDistinctExpression(e expressions.RelationalExpression) bool {
	// Since RFC-184 W2 the memo holds distinct plans directly (no
	// physicalDistinctWrapper), so both full-row and primary-key variants are
	// bare type checks.
	switch e.(type) {
	case *plans.RecordQueryDistinctPlan,
		*plans.RecordQueryUnorderedPrimaryKeyDistinctPlan:
		return true
	default:
		return false
	}
}

func isFetchExpression(e expressions.RelationalExpression) bool {
	_, ok := e.(*plans.RecordQueryFetchFromPartialRecordPlan)
	if ok {
		return true
	}
	// A bare index scan is its own physical expression now (RFC-184 W2).
	_, ok = e.(*plans.RecordQueryIndexPlan)
	return ok
}

// deepHashCode computes a recursive hash of the expression tree,
// matching Java's planHash(CURRENT_FOR_CONTINUATION). Combines the
// node's own hash with children's hashes via FNV mixing.
//
// Unlike stablePlanHash, this LOGICAL-path hash normally folds
// HashCodeWithoutChildren — which carries minted correlation identifiers
// (q$N) — so REWRITING-phase ties between alias-only twins resolve by
// arrival order, not hash order. Schema-bearing projections opt into their
// historical schema-neutral tie-break hash: output names refine memo identity
// but do not change the work being costed or the pre-existing winner. The
// remaining alias sensitivity is tolerated deliberately: REWRITING's
// criteria (select/table-function/conjunct counts, predicate depth) are
// structural and rarely tie across genuinely different rewrites, no
// nondeterminism has been observed there (the PLANNING-phase flip that
// motivated stablePlanHash came from cost-tied PHYSICAL candidates), and a
// logical alias-blind hash needs per-expression-type stable content that
// does not exist yet. If a REWRITING-phase EXPLAIN flip ever surfaces,
// this is the site to extend.
func deepHashCode(e expressions.RelationalExpression) uint64 {
	if e == nil {
		return 0
	}
	h := tieBreakNodeHash(e)
	for _, q := range e.GetQuantifiers() {
		ref := q.GetRangesOver()
		if ref == nil {
			continue
		}
		if child := firstPhysicalChild(ref); child != nil {
			childHash := deepHashCode(child)
			// ORDER-SENSITIVE fold — see stablePlanHash: a commutative XOR
			// made swapped join operands hash equal and the tie-break blind.
			h = h*0x100000001b3 ^ (childHash*0x517cc1b727220a95 + 0x6c62272e07bb0142)
		}
	}
	return h
}

type costModelDiagnosticWalk string

const (
	costModelDiagnosticCost     costModelDiagnosticWalk = "join_ordering_cost"
	costModelDiagnosticCounts   costModelDiagnosticWalk = "operator_counts"
	costModelDiagnosticResidual costModelDiagnosticWalk = "residual_predicates"
)

type costModelDiagnosticKey struct {
	walk     costModelDiagnosticWalk
	planType reflect.Type
}

type costModelDiagnostics struct {
	logger *slog.Logger
	warned sync.Map
}

type costModelDiagnosticContext struct {
	PlanContext
	diagnostics *costModelDiagnostics
}

func (c *costModelDiagnosticContext) costModelDiagnostics() *costModelDiagnostics {
	return c.diagnostics
}

type costModelDiagnosticsProvider interface {
	costModelDiagnostics() *costModelDiagnostics
}

// WithCostModelDiagnostics returns a PlanContext that routes cost-model
// classification warnings to logger. Warnings are deduplicated once per
// (walk, concrete plan type) within the returned context, so concurrent and
// repeated comparisons stay quiet without one diagnostic wrapper suppressing a
// separately constructed wrapper. Reusing a wrapper intentionally reuses its
// dedupe scope. A nil logger explicitly disables diagnostics, including any
// sink carried by an already-wrapped context. A nil context is treated as
// EmptyPlanContext. Apply this after any other PlanContext decorators so the
// diagnostic wrapper remains outermost; the private sink is intentionally not
// added to the public PlanContext interface.
func WithCostModelDiagnostics(ctx PlanContext, logger *slog.Logger) PlanContext {
	if ctx == nil {
		ctx = EmptyPlanContext()
	}
	var diagnostics *costModelDiagnostics
	if logger != nil {
		diagnostics = &costModelDiagnostics{logger: logger}
	}
	return &costModelDiagnosticContext{
		PlanContext: ctx,
		diagnostics: diagnostics,
	}
}

func costModelDiagnosticsFrom(ctx PlanContext) *costModelDiagnostics {
	provider, ok := ctx.(costModelDiagnosticsProvider)
	if !ok {
		return nil
	}
	return provider.costModelDiagnostics()
}

func warnUnclassifiedPlanType(
	ctx PlanContext,
	walk costModelDiagnosticWalk,
	p plans.RecordQueryPlan,
	fallback string,
) {
	diagnostics := costModelDiagnosticsFrom(ctx)
	if diagnostics == nil || diagnostics.logger == nil || p == nil {
		return
	}
	if !diagnostics.logger.Enabled(context.Background(), slog.LevelWarn) {
		return
	}
	planType := reflect.TypeOf(p)
	name := planType.String()
	key := costModelDiagnosticKey{walk: walk, planType: planType}
	if _, loaded := diagnostics.warned.LoadOrStore(key, struct{}{}); loaded {
		return
	}
	diagnostics.logger.Warn(
		"cascades cost model found an unclassified plan type",
		"walk", string(walk),
		"plan_type", name,
		"fallback", fallback,
	)
}

// planMatchKind selects which operator a depth query targets.
type planMatchKind int

const (
	matchTypeFilter planMatchKind = iota
	matchFetch
	matchDistinct
)

func concretePlanMatches(p plans.RecordQueryPlan, kind planMatchKind) bool {
	switch kind {
	case matchTypeFilter:
		_, ok := p.(*plans.RecordQueryTypeFilterPlan)
		return ok
	case matchFetch:
		if _, ok := p.(*plans.RecordQueryFetchFromPartialRecordPlan); ok {
			return true
		}
		// Mirror the wrapper-walk isFetchExpression, which also treats an index
		// scan as a fetch source (a non-covering index scan fetches base records).
		_, ok := p.(*plans.RecordQueryIndexPlan)
		return ok
	case matchDistinct:
		switch p.(type) {
		case *plans.RecordQueryDistinctPlan,
			*plans.RecordQueryUnorderedPrimaryKeyDistinctPlan:
			return true
		default:
			return false
		}
	}
	return false
}

// concretePlanDepth returns the minimum depth (root = 0) at which a node matching
// kind appears in the concrete plan tree, or -1 if none. Mirrors Java's
// ExpressionDepthProperty over the concrete plan.
//
// SORT-INVARIANT (RFC-190 190.2): an in-memory sort is TRANSPARENT for
// structural depth — it does not increment the count. Java has no in-memory
// sort node at all (RemoveSortRule eliminates it before planning), so Java's
// structural depths never see one; a redundant Go RecordQueryInMemorySortPlan
// sitting on top of an otherwise-identical plan must not inflate every
// descendant's depth by +1 relative to a sort-elided sibling — that inflation
// made a depth comparison between a sorted and a sort-free plan measure from
// DIFFERENT roots, which is what produced the non-transitive 3-cycle this
// function's gate used to paper over (see cost_transitivity_test.go).
func concretePlanDepth(p plans.RecordQueryPlan, kind planMatchKind) int {
	if p == nil {
		return -1
	}
	if concretePlanMatches(p, kind) {
		return 0
	}
	if _, ok := p.(*plans.RecordQueryInMemorySortPlan); ok {
		best := -1
		for _, c := range p.GetChildren() {
			d := concretePlanDepth(c, kind)
			if d >= 0 && (best < 0 || d < best) {
				best = d
			}
		}
		return best
	}
	best := -1
	for _, c := range p.GetChildren() {
		d := concretePlanDepth(c, kind)
		if d >= 0 && (best < 0 || d+1 < best) {
			best = d + 1
		}
	}
	return best
}

// stablePlanNodeHash is the #17 tie-break's per-node hash: the node's TYPE
// plus its ALIAS-BLIND stable content. It deliberately does NOT reuse
// HashCodeWithoutChildren — that is the memo-interning identity hash, where
// correlation aliases are sometimes semantic (TempTable identity) and where
// predicate content is folded via Explain text that RENDERS minted aliases
// (q$N). Minted identifiers differ on every planning of the same query, so a
// tie-break that hashes them ranks two cost-tied candidates in a different
// order each planning — a nondeterministic-EXPLAIN hazard
// caught live by the pins (the existential step-1 NLJ's operand order
// flipped across runs). Java's planHash is alias-blind at every node
// (QuantifiedObjectValue.planHash folds BASE_HASH only); predicates and
// values fold through the alias-blind SemanticHashCode here for the same
// property. Content the switch does not know folds as the type tag alone —
// COARSER stays deterministic: a residual tie keeps the first-arrived
// winner, which is stable once hash values stop varying per planning (the
// safety argument is the fallback, NOT rendering equivalence — hash-equal
// plans may still EXPLAIN differently where a discriminator is unhashed).
func stablePlanNodeHash(p plans.RecordQueryPlan) uint64 {
	h := fnv.New64a()
	fmt.Fprintf(h, "%T|", p)
	switch t := p.(type) {
	case *plans.RecordQueryScanPlan:
		for _, rt := range t.GetRecordTypes() {
			_, _ = io.WriteString(h, rt)
			_, _ = h.Write([]byte{0})
		}
		// Unconditional 0/1 framing byte (not write-only-when-set): the
		// range tags that follow also start at 1, so a conditional write
		// would make "reverse + ranges" prefix-ambiguous with "forward + an
		// equality range".
		_, _ = h.Write([]byte{boolByte(t.IsReverse())})
		stableHashComparisonRanges(h, t.GetScanComparisons())
	case *plans.RecordQueryIndexPlan:
		_, _ = io.WriteString(h, t.GetIndexName())
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte{boolByte(t.IsReverse())})
		stableHashComparisonRanges(h, t.GetScanComparisons())
	case *plans.RecordQueryCoveringIndexPlan:
		// An EXPLICIT arm, not a delegation to the inner: without it a covering
		// scan falls to the default (node head only), so a covering and a
		// non-covering scan over the same index would tie here and the winner
		// would be decided by map order — a plan change with NO golden moving.
		// The covered columns are folded because two covering scans over the
		// same range but different covered surfaces emit different rows.
		_, _ = io.WriteString(h, t.GetIndexName())
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte{boolByte(t.IsReverse())})
		stableHashComparisonRanges(h, t.GetScanComparisons())
		for _, col := range t.GetCoveringColumns() {
			_, _ = io.WriteString(h, col)
			_, _ = h.Write([]byte{0})
		}
	case *plans.RecordQueryCoveringIndexValuePlan:
		// Explicit for the same reason as the covering plan's arm; the reader
		// stands where that arm folds its covered columns.
		_, _ = io.WriteString(h, t.GetIndexName())
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte{boolByte(t.IsReverse())})
		stableHashComparisonRanges(h, t.GetScanComparisons())
		_, _ = io.WriteString(h, t.GetRecordTypeName())
		_, _ = h.Write([]byte{0})
		for _, field := range t.GetIndexEntryToRecordValue().Fields {
			_, _ = io.WriteString(h, field.Name+"="+values.ExplainValue(field.Value))
			_, _ = h.Write([]byte{0})
		}
	case *plans.RecordQueryPredicatesFilterPlan:
		for _, pr := range t.GetPredicates() {
			stableHashU64(h, predicates.ConstantAgnosticHashCode(pr))
		}
	case *plans.RecordQueryFilterPlan:
		for _, pr := range t.GetPredicates() {
			stableHashU64(h, predicates.ConstantAgnosticHashCode(pr))
		}
	case *plans.RecordQueryNestedLoopJoinPlan:
		stableHashU64(h, uint64(t.GetJoinType()))
		for _, pr := range t.GetPredicates() {
			stableHashU64(h, predicates.ConstantAgnosticHashCode(pr))
		}
		if rv := t.GetResultValue(); rv != nil {
			stableHashU64(h, tieValueHash(rv))
		}
	case *plans.RecordQueryFlatMapPlan:
		if rv := t.GetResultValue(); rv != nil {
			stableHashU64(h, tieValueHash(rv))
		}
	case *plans.RecordQueryMapPlan:
		if rv := t.GetResultValue(); rv != nil {
			stableHashU64(h, tieValueHash(rv))
		}
	case *plans.RecordQueryInMemorySortPlan:
		for _, k := range t.GetSortKeys() {
			// The key's Value hashes alias-blind. Field is only its display
			// text, which names correlations minted by a process-global
			// counter, so hashing it made the final tie-break depend on what
			// the process had planned before.
			if k.ValueExpr != nil {
				stableHashU64(h, tieValueHash(k.ValueExpr))
			} else {
				_, _ = io.WriteString(h, k.Field)
			}
			if k.Desc {
				_, _ = h.Write([]byte{1})
			}
			_, _ = h.Write([]byte{0})
		}
	}
	return h.Sum64()
}

// stablePlanHash is the tie-break hash over a concrete plan tree: the
// alias-blind node head folded with the ORDERED children (FNV-style: the
// accumulator multiplies before each child mixes in — a bare `h ^= f(child)`
// is commutative, so the two operand orders of a symmetric join hashed
// IDENTICALLY and #17 returned 0 for exactly the swapped-operand pairs it
// exists to discriminate).
func stablePlanHash(p plans.RecordQueryPlan) uint64 {
	if p == nil {
		return 0
	}
	h := stablePlanNodeHash(p)
	for _, c := range p.GetChildren() {
		h = h*0x100000001b3 ^ (stablePlanHash(c)*0x517cc1b727220a95 + 0x6c62272e07bb0142)
	}
	return h
}

func boolByte(b bool) byte {
	if b {
		return 1
	}
	return 0
}

func stableHashU64(h hash.Hash64, v uint64) {
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], v)
	_, _ = h.Write(buf[:])
}

// stableHashComparisonRanges folds scan/index comparison ranges alias-blind:
// range shape (equality/inequality) + each comparison's type and operand
// value folded via values.SemanticHashCode (never Explain text — it renders
// minted correlation names).
func stableHashComparisonRanges(h hash.Hash64, ranges []*predicates.ComparisonRange) {
	for _, cr := range ranges {
		switch {
		case cr == nil || cr.IsEmpty():
			_, _ = h.Write([]byte{0})
		case cr.IsEquality():
			_, _ = h.Write([]byte{1})
			stableHashComparison(h, cr.GetEqualityComparison())
		case cr.IsInequality():
			_, _ = h.Write([]byte{2})
			for _, c := range cr.GetInequalityComparisons() {
				stableHashComparison(h, c)
			}
		}
	}
}

func stableHashComparison(h hash.Hash64, c *predicates.Comparison) {
	if c == nil {
		_, _ = h.Write([]byte{0})
		return
	}
	stableHashU64(h, uint64(c.Type))
	if c.Operand != nil {
		stableHashU64(h, tieValueHash(c.Operand))
	}
}

// javaExpressionDepth is a depth as Java's ExpressionDepthProperty states it:
// a plan without the operator has it at Integer.MAX_VALUE, deeper than any
// (ExpressionDepthProperty.java:107-113), so the depth rungs still rank a
// plan without the operator against one with it.
func javaExpressionDepth(depth int) int {
	if depth < 0 {
		return math.MaxInt
	}
	return depth
}

// costExprDepth returns the depth of a target operator, walking the concrete plan
// tree for a physical expression and the logical memo otherwise.
func costExprDepth(e expressions.RelationalExpression, kind planMatchKind) int {
	if ph, ok := e.(physicalPlanExpression); ok {
		if plan := ph.GetRecordQueryPlan(); plan != nil {
			return concretePlanDepth(plan, kind)
		}
	}
	switch kind {
	case matchTypeFilter:
		return expressionDepth(e, isTypeFilterExpression)
	case matchFetch:
		return expressionDepth(e, isFetchExpression)
	case matchDistinct:
		return expressionDepth(e, isDistinctExpression)
	}
	return -1
}

// costExprHash returns the deterministic tiebreak hash (criterion #17), over the
// concrete plan for a physical expression and the logical memo otherwise. A
// physical expression's plan is fully linked at construction, so the plan tree
// alone carries the buried data-access identity the tie-break needs.
func costExprHash(e expressions.RelationalExpression) uint64 {
	if ph, ok := e.(physicalPlanExpression); ok {
		if plan := ph.GetRecordQueryPlan(); plan != nil {
			return stablePlanHash(plan)
		}
	}
	return deepHashCode(e)
}

// tieValueHash mirrors Java's final planHash(VC0) rung (PlanningCostModel.java:332-338),
// where every SQL literal is a ConstantObjectValue hashing to its BASE_HASH alone.
func tieValueHash(v values.Value) uint64 {
	return values.SemanticHashCodeIn(values.ConstantAgnosticHash{}, v)
}
