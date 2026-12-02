package planner

import (
	"flag"
	"fmt"
	"io"
	"strings"
	"sync"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/relational/functions"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
	recordlayer "fdb.dev/pkg/recordlayer"
)

// The grouping check read the parse tree of a block until it read the AST. The
// check it was is kept here, as an oracle: every grouping check any test of this
// package runs is judged again by it, over the very same block, and the two must
// end in the same SQLSTATE and message (or in none). The oracle is deleted when
// the planner's lists come from the AST.

// harvestLocalColumnRefs walks an expression tree and returns the set of
// column names (dot-separated) referenced outside of aggregate function calls,
// less the references isOuter claims. Used by the Cascades aggregate builder's
// pre-check to detect ungrouped column references in outExpr projection
// entries (42803 vs 42703 distinction). Refs inside aggregate calls are
// correctly computed by the aggregate itself — walking into them would flag
// false positives. The GROUP BY coverage check passes outerColumnRefFilter, so
// a reference to an enclosing block's source — constant across the aggregated
// rows — is not compared by name against the block's own fields.
func harvestLocalColumnRefs(expr antlrgen.IExpressionContext, isOuter func(antlrgen.IFullIdContext) bool) []string {
	return harvestColumnRefsImpl(expr, isOuter)
}

// harvestBareColumnRefsOutsideSubqueries returns each column an expression
// references outside nested query blocks, as its bare LAST SEGMENT per the
// parse tree — never a dot split of the rendered name, which a delimited
// identifier containing a literal dot would corrupt. It stops at the
// nested-query-scope boundary harvestAggregates uses, where
// harvestLocalColumnRefs does not: a reference inside a subquery binds to THAT
// block, not the enclosing SELECT. (The GROUP BY validator keeps the
// non-stopping walk for a computed SELECT item: a correlated reference into the
// outer query does need the group check there.)
func harvestBareColumnRefsOutsideSubqueries(expr antlrgen.IExpressionContext) []string {
	return harvestLocalBareColumnRefsOutsideSubqueries(expr, nil)
}

// harvestLocalBareColumnRefsOutsideSubqueries is
// harvestBareColumnRefsOutsideSubqueries without the references isOuter claims
// (see harvestLocalColumnRefs). The claim is decided on the parse tree's full
// identifier, before the qualifier is dropped.
func harvestLocalBareColumnRefsOutsideSubqueries(expr antlrgen.IExpressionContext, isOuter func(antlrgen.IFullIdContext) bool) []string {
	if expr == nil {
		return nil
	}
	var bares []string
	seen := map[string]bool{}
	var visit func(n antlr.Tree)
	visit = func(n antlr.Tree) {
		if n == nil {
			return
		}
		switch n.(type) {
		case *antlrgen.QueryContext, antlrgen.IQueryExpressionBodyContext:
			return
		}
		if fc, ok := n.(*antlrgen.FunctionCallExpressionAtomContext); ok {
			if _, isAgg := fc.FunctionCall().(*antlrgen.AggregateFunctionCallContext); isAgg {
				return
			}
		}
		if c, ok := n.(*antlrgen.FullColumnNameExpressionAtomContext); ok {
			if isOuter != nil && isOuter(c.FullColumnName().FullId()) {
				return
			}
			uids := c.FullColumnName().FullId().AllUid()
			bare := functions.NormalizeIdentifier(uids[len(uids)-1].GetText())
			if !seen[bare] {
				seen[bare] = true
				bares = append(bares, bare)
			}
			return
		}
		for i := 0; i < n.GetChildCount(); i++ {
			visit(n.GetChild(i))
		}
	}
	visit(expr)
	return bares
}

func harvestColumnRefsImpl(expr antlrgen.IExpressionContext, isOuter func(antlrgen.IFullIdContext) bool) []string {
	if expr == nil {
		return nil
	}
	var names []string
	seen := map[string]bool{}
	var visit func(n antlr.Tree)
	visit = func(n antlr.Tree) {
		if n == nil {
			return
		}
		// Don't recurse into aggregate function calls — the aggregate
		// resolves its own argument from the group's accumulator.
		if fc, ok := n.(*antlrgen.FunctionCallExpressionAtomContext); ok {
			if _, isAgg := fc.FunctionCall().(*antlrgen.AggregateFunctionCallContext); isAgg {
				return
			}
		}
		if c, ok := n.(*antlrgen.FullColumnNameExpressionAtomContext); ok {
			if isOuter != nil && isOuter(c.FullColumnName().FullId()) {
				return
			}
			name := functions.FullIdToName(c.FullColumnName().FullId())
			if !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
			return
		}
		for i := 0; i < n.GetChildCount(); i++ {
			visit(n.GetChild(i))
		}
	}
	visit(expr)
	return names
}

// outerColumnRefFilter answers, per column reference, whether it resolves to
// an ENCLOSING block's source. Such a reference is constant across the
// block's aggregated rows — composable from the aggregate output as it stands,
// the constantCorrelations arm of Java's SemanticAnalyzer.isComposableFrom —
// so the name-based coverage checks must not judge it: compared by bare name
// against the block's own fields, `w.f` read as ungrouped because the local h
// also declares F, and `w.g` as undefined (42703) because it does not. The
// decision is the resolver's: the reference resolves in the block's own scope
// and is classified by its correlations. A reference that does not resolve is
// not claimed, so it keeps the coverage checks' verdict.
func outerColumnRefFilter(sq *selectQuery, resolver *expr.Resolver) func(antlrgen.IFullIdContext) bool {
	isOuter := outerColumnSegsFilter(sq, resolver)
	if isOuter == nil {
		return nil
	}
	return func(id antlrgen.IFullIdContext) bool {
		return id != nil && isOuter(fullIDSegments(id))
	}
}

func legacyValidateGroupByProjection(sq *selectQuery, md *recordlayer.RecordMetaData, resolver *expr.Resolver) error {
	isOuter := outerColumnRefFilter(sq, resolver)
	outerSegs := outerColumnSegsFilter(sq, resolver)
	// RFC-141 §8 safety guard: GROUP BY on an EXISTS expression (e.g. `GROUP BY
	// id, EXISTS(...)` where the EXISTS column is the grouping key) cannot be
	// folded — the aggregate path has no SubqueryPlanner, so the existential
	// never resolves to a Value and the group key silently evaluates to a
	// constant. Reject cleanly rather than ship a constant-false grouped column.
	// Structural detection (typed ANTLR node), no text matching.
	_, keys, err := sq.groupKeys(len(sq.groupBy))
	if err != nil {
		return err
	}
	for _, k := range keys {
		if k.Expr != nil && expr.ContainsExistsAtomAST(k.Expr) {
			return api.NewError(api.ErrCodeUnsupportedQuery,
				"projected EXISTS in this query shape is not yet supported")
		}
	}

	c := newGroupByProjectionCheck(sq, md)

	if err := c.legacyValidateHavingCoverage(sq, isOuter); err != nil {
		return err
	}
	if err := c.legacyValidateOrderByCoverage(sq, isOuter); err != nil {
		return err
	}
	if len(sq.aggCols) > 0 {
		return c.legacyValidateAggColsGrouping(sq, isOuter, outerSegs)
	}

	for _, item := range sq.projItems {
		if item.expr != nil {
			continue
		}
		if err := c.checkColumn(item.col.name); err != nil {
			return err
		}
	}
	return nil
}

// legacyGroupByCoveredColumns returns the columns a GROUP BY covers (keys and the
// columns inside GROUP BY expression keys).
func legacyGroupByCoveredColumns(sq *selectQuery) map[string]bool {
	groupByColumns := make(map[string]bool)
	for _, gb := range sq.groupBy {
		if gb.expr != nil {
			for _, c := range harvestBareColumnRefsOutsideSubqueries(gb.expr) {
				groupByColumns[unicode15.ToUpperString(c)] = true
			}
			continue
		}
		groupByColumns[parseColRef(unicode15.ToUpperString(gb.display)).bare()] = true
		if gb.qualified {
			groupByColumns[unicode15.ToUpperString(gb.bare)] = true
		}
	}
	return groupByColumns
}

// HAVING obeys the SAME grouping rule as the SELECT list: a base column
// referenced OUTSIDE an aggregate must be covered by GROUP BY, else it is a
// 42803 grouping error. The OutsideSubqueries walk skips aggregate-call
// operands (SUM(v)'s v) AND does not descend into nested subqueries — a
// column syntactically inside a HAVING subquery (`… HAVING EXISTS(SELECT 1
// FROM u WHERE u.v = k)`) binds to THAT query block, so it must not be
// group-checked against the outer sources (else a subquery-local column
// whose bare name collides with an ungrouped outer column would wrongly
// 42803). "Covered" = the column is a GROUP BY key OR appears inside a
// GROUP BY EXPRESSION key, so `GROUP BY k+1 HAVING k+1 > 5` stays valid.
// Only genuine base columns of a KNOWN source are flagged (the tableFields
// guard) — an aggregate OUTPUT ALIAS or a derived/CTE source (tableFields
// == nil) is left to downstream resolution. Without this, `HAVING id > 2`
// with id neither grouped nor aggregated silently read the group key at
// id's colliding ordinal (wrong rows), or leaked an internal "ordinal
// resolution ... malformed plan" when id's base ordinal exceeded the
// aggregated row width. Mirrors the SELECT-list/aggCols validation above.
func (c *groupByProjectionCheck) legacyValidateHavingCoverage(sq *selectQuery, isOuter func(antlrgen.IFullIdContext) bool) error {
	if sq.havingExpr != nil {
		groupByColumns := legacyGroupByCoveredColumns(sq)
		for _, ref := range harvestLocalBareColumnRefsOutsideSubqueries(sq.havingExpr, isOuter) {
			bare := unicode15.ToUpperString(ref)
			if groupByColumns[bare] {
				continue
			}
			if c.tableFields != nil && c.tableFields[bare] {
				return api.NewErrorf(api.ErrCodeGroupingError,
					"column %q must appear in the GROUP BY clause or be used in an aggregate function", ref)
			}
		}
	}
	return nil
}

// ORDER BY over a grouped row obeys the same coverage rule as HAVING.
// Validate it before exact native-slot binding so an ungrouped source
// reference remains the user-facing 42803 error, not an internal 0AF00
// contract failure. Aggregate operands are skipped by this walk, while a
// unique bare output alias wins before source-column interpretation.
func (c *groupByProjectionCheck) legacyValidateOrderByCoverage(sq *selectQuery, isOuter func(antlrgen.IFullIdContext) bool) error {
	if len(sq.orderBy) > 0 {
		groupByColumns := legacyGroupByCoveredColumns(sq)
		for _, ob := range sq.orderBy {
			if ob.pos > 0 || ob.rawExpr == nil {
				continue
			}
			if bare, n := orderByOutputAliasBinding(ob.rawExpr, sq, nil); bare && n == 1 {
				continue
			}
			for _, ref := range harvestLocalBareColumnRefsOutsideSubqueries(ob.rawExpr, isOuter) {
				bare := unicode15.ToUpperString(ref)
				if groupByColumns[bare] {
					continue
				}
				if c.tableFields != nil && c.tableFields[bare] {
					diagnosticRef := ref
					// The structural harvester deliberately returns bare
					// segments so delimited identifiers containing dots are
					// never re-split. For a direct plain ORDER BY reference we
					// already carry its parse-derived qualifier separately;
					// restore that source spelling for the user-facing 42803
					// diagnostic without using it as binding identity.
					if ob.qualified && unicode15.EqualFold(ob.bare, ref) {
						diagnosticRef = ob.qualifier + "." + ob.bare
					}
					return api.NewErrorf(api.ErrCodeGroupingError,
						"column %q must appear in the GROUP BY clause or be used in an aggregate function", diagnosticRef)
				}
			}
		}
	}
	return nil
}

func (c *groupByProjectionCheck) legacyValidateAggColsGrouping(sq *selectQuery, isOuter func(antlrgen.IFullIdContext) bool, outerSegs func(segs []string) bool) error {
	for _, ac := range sq.aggCols {
		if ac.aggFunc != "" || !ac.visible {
			continue
		}
		if ac.outExpr != nil {
			// Expression entry (e.g. `x.col1 + x.col2`). Walk the
			// expression tree for column references outside of
			// aggregate calls and verify each is in GROUP BY.
			// Expressions that are purely constant or only reference
			// aggregate results are fine.
			refs := harvestLocalColumnRefs(ac.outExpr, isOuter)
			for _, ref := range refs {
				if err := c.checkColumn(ref); err != nil {
					return err
				}
			}
			continue
		}
		col := ac.groupCol
		if col == "" {
			col = ac.outName
		}
		if c.groupByExprSet[exprIdentityText(col)] {
			continue
		}
		// An enclosing query's column from a star (`SELECT a.*, outer.*
		// … GROUP BY …`) is fixed per group and Java answers it. It is
		// the column written by name (`outer.c`), which a grouped list
		// evaluates over the aggregated row as an expression.
		// (correlatedStarColumnsToExpressions rewrote it before the
		// aggregate was built; one left here is a path that did not.)
		if outerSegs != nil && ac.groupColValue != nil && len(ac.groupColSegs) > 1 && outerSegs(ac.groupColSegs) {
			return api.NewError(api.ErrCodeUnsupportedOperation, "a correlated star in a grouped select list is not supported")
		}
		if err := c.checkColumn(col); err != nil {
			return err
		}
	}
	return nil
}

// legacyValidateQualifyOverAggregate: an aggregated block's QUALIFY is resolved, in
// Java, against the GroupBy's output (QueryVisitor.visitSimpleTable resolves it
// after setOperator(groupBy)), where only the grouping keys are columns. Any
// other column it names, an aggregate's operand included, is 42703 "Attempting
// to query non existing column X". References to an enclosing query are left
// to it.
func legacyValidateQualifyOverAggregate(sq *selectQuery, resolver *expr.Resolver) error {
	qualify := sq.qualifyAfterAggregate
	if sq.havingIsQualify {
		qualify = sq.havingExpr
	}
	if qualify == nil {
		return nil
	}
	keys := make(map[string]bool)
	for _, gb := range sq.groupBy {
		if gb.expr != nil {
			continue
		}
		keys[parseColRef(unicode15.ToUpperString(gb.display)).bare()] = true
		if gb.qualified {
			keys[unicode15.ToUpperString(gb.bare)] = true
		}
	}
	isOuter := outerColumnRefFilter(sq, resolver)
	var bad string
	var visit func(n antlr.Tree)
	visit = func(n antlr.Tree) {
		if n == nil || bad != "" {
			return
		}
		switch n.(type) {
		case *antlrgen.QueryContext, antlrgen.IQueryExpressionBodyContext:
			return
		}
		if c, ok := n.(*antlrgen.FullColumnNameExpressionAtomContext); ok {
			if isOuter != nil && isOuter(c.FullColumnName().FullId()) {
				return
			}
			uids := c.FullColumnName().FullId().AllUid()
			bare := functions.NormalizeIdentifier(uids[len(uids)-1].GetText())
			if !keys[unicode15.ToUpperString(bare)] {
				bad = bare
			}
			return
		}
		for i := 0; i < n.GetChildCount(); i++ {
			visit(n.GetChild(i))
		}
	}
	visit(qualify)
	if bad != "" {
		return api.NewErrorf(api.ErrCodeUndefinedColumn, "Attempting to query non existing column %s", bad)
	}
	return nil
}

// legacyJudgeGrouping is checkGrouping as it was over the parse tree.
func legacyJudgeGrouping(sq *selectQuery, md *recordlayer.RecordMetaData, resolver *expr.Resolver) error {
	if err := legacyValidateQualifyOverAggregate(sq, resolver); err != nil {
		return err
	}
	if len(sq.groupBy) > 0 && !sq.countStar {
		return legacyValidateGroupByProjection(sq, md, resolver)
	}
	return nil
}

// groupingSample is a grouping check of the oracle's run, kept to check the
// oracle itself with.
type groupingSample struct {
	sq       *selectQuery
	md       *recordlayer.RecordMetaData
	resolver *expr.Resolver
}

// groupingOracle records what the grouping checks of the test binary ended in,
// and where the oracle and the check parted.
type groupingOracle struct {
	mu         sync.Mutex
	calls      int
	unlocated  int
	verdicts   map[string]int
	shapes     map[string]int
	samples    map[string]groupingSample
	mismatches []string
}

var oracle = &groupingOracle{verdicts: map[string]int{}, shapes: map[string]int{}, samples: map[string]groupingSample{}}

// installGroupingOracle holds every grouping check of the binary to the oracle.
func installGroupingOracle() {
	obs := oracle.observe
	groupingObserver.Store(&obs)
}

// check is "" when the legacy check ends as got does, and what differs otherwise.
func (o *groupingOracle) check(s groupingSample, got error) string {
	wantCode, wantMessage := outcomeOf(legacyJudgeGrouping(s.sq, s.md, s.resolver))
	gotCode, gotMessage := outcomeOf(got)
	if wantCode == gotCode && wantMessage == gotMessage {
		return ""
	}
	return fmt.Sprintf("legacy %s %q, check %s %q: %s", wantCode, wantMessage, gotCode, gotMessage, describeGrouping(s.sq))
}

func (o *groupingOracle) observe(sq *selectQuery, md *recordlayer.RecordMetaData, resolver *expr.Resolver, got error) {
	s := groupingSample{sq, md, resolver}
	// A tree the AST is not the AST of is the planner's own defect, which no
	// legacy verdict is the answer to; the planner's fixtures of it are counted.
	unlocated := internalWalkError(got) != nil
	diff := ""
	// A block with no GROUP BY whose aggregates are all of its HAVING or ORDER BY is judged
	// as its GROUP BY twin with no key is; the legacy check never judged it, and the
	// twin pairs (star_ungrouped_twin_test.go) hold it to the twin.
	if !unlocated && !sq.isUngroupedAggregate() {
		diff = o.check(s, got)
	}
	code, _ := outcomeOf(got)
	o.mu.Lock()
	defer o.mu.Unlock()
	o.calls++
	if unlocated {
		o.unlocated++
		return
	}
	o.verdicts[code]++
	for name, present := range groupingShapes(sq, resolver) {
		if present {
			o.shapes[name]++
		}
	}
	if _, kept := o.samples[code]; !kept && len(sq.groupBy) > 0 && sq.havingExpr != nil {
		o.samples[code] = s
	}
	if diff != "" {
		o.mismatches = append(o.mismatches, diff)
	}
}

// groupingShapes are the clauses a checked block has, which the oracle's floors
// count.
func groupingShapes(sq *selectQuery, resolver *expr.Resolver) map[string]bool {
	shapes := map[string]bool{
		"HAVING":                sq.havingExpr != nil && !sq.havingIsQualify,
		"QUALIFY":               sq.havingIsQualify || sq.qualifyAfterAggregate != nil,
		"an enclosing block":    outerColumnSegsFilter(sq, resolver) != nil,
		"a select list column":  false,
		"a computed list item":  false,
		"an expression key":     false,
		"a qualified key":       false,
		"an ORDER BY of a name": false,
		"no GROUP BY, an aggregate of HAVING or ORDER BY": sq.isUngroupedAggregate(),
	}
	for _, ob := range sq.orderBy {
		if ob.pos == 0 && ob.rawExpr != nil {
			shapes["an ORDER BY of a name"] = true
		}
	}
	for _, ac := range sq.aggCols {
		switch {
		case ac.aggFunc != "":
		case ac.outExpr != nil:
			shapes["a computed list item"] = true
		default:
			shapes["a select list column"] = true
		}
	}
	for _, gb := range sq.groupBy {
		shapes["an expression key"] = shapes["an expression key"] || gb.expr != nil
		shapes["a qualified key"] = shapes["a qualified key"] || gb.qualified
	}
	return shapes
}

func describeGrouping(sq *selectQuery) string {
	var parts []string
	for _, gb := range sq.groupBy {
		parts = append(parts, gb.display)
	}
	out := "GROUP BY " + strings.Join(parts, ", ")
	if sq.havingExpr != nil {
		out += " HAVING/QUALIFY " + sq.havingExpr.GetText()
	}
	for _, ob := range sq.orderBy {
		if ob.rawExpr != nil {
			out += " ORDER BY " + ob.rawExpr.GetText()
		}
	}
	return out
}

// groupingOracleUnlocatedFixtures is the number of checks of a tree whose AST is
// another text's that the suite makes on purpose (TestAStatementWithoutASTDoesNotPlan).
const groupingOracleUnlocatedFixtures = 1

// groupingOracleFloors are the populations the whole binary's run must reach: a
// count of zero would be an oracle that judged nothing.
var groupingOracleFloors = struct {
	calls    int
	verdicts map[string]int
	shapes   map[string]int
}{
	calls:    8000,
	verdicts: map[string]int{"": 6500, "42803": 800, "42703": 300, "0AF00": 25},
	shapes: map[string]int{
		"HAVING": 1200, "QUALIFY": 450, "a computed list item": 1500, "a qualified key": 900, "a select list column": 1900,
		"an ORDER BY of a name": 1400, "an enclosing block": 800, "an expression key": 500,
		"no GROUP BY, an aggregate of HAVING or ORDER BY": 1100,
	},
}

// assertGroupingOracle reports where the oracle and the check parted, and, when
// the whole suite ran, whether the oracle judged every kind of block.
func assertGroupingOracle(w io.Writer) bool {
	oracle.mu.Lock()
	defer oracle.mu.Unlock()
	failed := false
	for _, m := range oracle.mismatches[:min(len(oracle.mismatches), 10)] {
		fmt.Fprintf(w, "grouping oracle: %s\n", m)
		failed = true
	}
	if f := flag.Lookup("test.run"); f != nil && f.Value.String() != "" {
		fmt.Fprintf(w, "grouping oracle: population floors NOT checked (-test.run=%q narrowed the corpus); %d checks, %d mismatches\n",
			f.Value.String(), oracle.calls, len(oracle.mismatches))
		return failed
	}
	if oracle.unlocated > groupingOracleUnlocatedFixtures {
		fmt.Fprintf(w, "grouping oracle: %d checks of a tree with no AST, want at most %d\n", oracle.unlocated, groupingOracleUnlocatedFixtures)
		failed = true
	}
	fl := groupingOracleFloors
	if oracle.calls < fl.calls {
		fmt.Fprintf(w, "grouping oracle: %d checks, want at least %d\n", oracle.calls, fl.calls)
		failed = true
	}
	for code, want := range fl.verdicts {
		if got := oracle.verdicts[code]; got < want {
			fmt.Fprintf(w, "grouping oracle: %d checks ended in %q, want at least %d\n", got, code, want)
			failed = true
		}
	}
	for shape, want := range fl.shapes {
		if got := oracle.shapes[shape]; got < want {
			fmt.Fprintf(w, "grouping oracle: %d checks of a block with %s, want at least %d\n", got, shape, want)
			failed = true
		}
	}
	fmt.Fprintf(w, "grouping oracle: %d checks, verdicts %v, shapes %v, %d mismatches\n", oracle.calls, oracle.verdicts, oracle.shapes, len(oracle.mismatches))
	return failed
}
