package expr_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/ast/parse"
	"fdb.dev/internal/relational/parser"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/expr/exprshadow"
	"fdb.dev/internal/relational/query/semantic"
	api "fdb.dev/internal/relational/relapi"
)

// The golden renderer. It walks every snippet of the corpus (walker_golden_corpus_test.go)
// with a walker it is given, and renders what each walk answered as text: the
// explain text and type of a value, the explain text of a predicate, or the
// error with its Go types and SQLSTATE; the planner calls of the walk; the pins
// of the bindings. It knows nothing of which walker answers, so the same
// rendering of the ANTLR walker and of the AST walker can be compared.

// goldenWalk is what one walk answered.
type goldenWalk struct {
	pred  predicates.QueryPredicate
	val   values.Value
	err   error
	calls []plannerCall
	// pinned is the pinned positions of a binding case, nil for a snippet.
	pinned []int
}

// goldenWalker walks one expression: ctx is its ANTLR context, e its AST expression.
type goldenWalker struct {
	// snippet walks a snippet on r, whose scope, catalog and token table are the
	// set's, with the planner calls of fail.
	snippet func(t *testing.T, set goldenSet, fail map[int]error, r *expr.Resolver, kind expr.WalkKind, ctx antlrgen.IExpressionContext, e ast.Expr) goldenWalk
	// bound walks a binding case on a resolver of its scope.
	bound func(t *testing.T, c goldenBinding, r *expr.Resolver, kind expr.WalkKind, ctx antlrgen.IExpressionContext, e ast.Expr) goldenWalk
}

func goldenParse(t *testing.T, mode goldenMode, sql string) (antlrgen.IExpressionContext, ast.Expr) {
	t.Helper()
	var ctx antlrgen.IExpressionContext
	if mode == goldenWhere {
		ctx = parseFirstWhereExpr(t, sql)
	} else {
		ctx = parseFirstSelectExpr(t, sql)
	}
	e, outcome := exprshadow.Pair(ctx)
	if outcome != exprshadow.Paired {
		t.Fatalf("%s: the call does not pair: %v", sql, outcome)
	}
	return ctx, e
}

func goldenSQL(set goldenSet, text string) string {
	if set.temporal {
		text = temporal(text)
	}
	if set.mode == goldenWhere {
		return "SELECT * FROM users u WHERE " + text
	}
	return "SELECT " + text + " FROM users u"
}

func goldenKinds(set goldenSet) []expr.WalkKind {
	if set.mode == goldenMacro {
		return []expr.WalkKind{expr.WalkKindMacroBody}
	}
	return walkKinds
}

func goldenResolver(t *testing.T, set goldenSet, sql string) *expr.Resolver {
	t.Helper()
	var a *semantic.Analyzer
	var s *semantic.Scope
	if set.scope == "none" {
		a, _ = buildFunctionScope(t)
		s = semantic.NewScope(nil)
	} else {
		a, s = goldenScopes[set.scope](t)
	}
	r := expr.New(a, s)
	if set.catalog != "" {
		r = expr.NewWithFunctionCatalog(a, s, goldenCatalogs[set.catalog](t))
	}
	if set.mode == goldenMacro {
		names, vals := macroBodyParams(t)
		r.SetMacroParameters(names, vals)
	}
	if !set.noTokens {
		r.SetTokens(mustTokens(t, sql))
	}
	return r
}

// goldenErrorLine renders an error as its Go types, its SQLSTATE and its text.
func goldenErrorLine(err error) string {
	var chain []string
	for e := err; e != nil; e = errors.Unwrap(e) {
		chain = append(chain, fmt.Sprintf("%T", e))
	}
	state := "-"
	var re *api.Error
	if errors.As(err, &re) {
		state = string(re.Code)
	}
	var shape *expr.UnsupportedExpressionShapeError
	if errors.As(err, &shape) {
		// The shape describes what the walker declined (a parse tree node, an AST node,
		// a function by the spelling of the call), which is not part of what it
		// answers; the planner it lacks is.
		name := "<shape>"
		if strings.HasSuffix(shape.Shape, "(no SubqueryPlanner)") {
			name = shape.Shape
		}
		return fmt.Sprintf("ERR types=%s sqlstate=%s unsupported-shape=%q", strings.Join(chain, ">"), state, name)
	}
	return fmt.Sprintf("ERR types=%s sqlstate=%s msg=%q", strings.Join(chain, ">"), state, err.Error())
}

func goldenWalkLine(kind expr.WalkKind, w goldenWalk) string {
	var b strings.Builder
	switch {
	case w.err != nil:
		b.WriteString(goldenErrorLine(w.err))
	case kind == expr.WalkKindPredicate:
		if w.pred == nil {
			b.WriteString("PRED <nil>")
		} else {
			b.WriteString("PRED " + w.pred.Explain())
		}
	case w.val == nil:
		b.WriteString("VALUE <nil>")
	default:
		fmt.Fprintf(&b, "VALUE %s: %s", w.val.Type().String(), values.ExplainValue(w.val))
	}
	if len(w.calls) > 0 {
		b.WriteString(" calls=[")
		for i, c := range w.calls {
			if i > 0 {
				b.WriteByte(' ')
			}
			kind := "E"
			if c.scalar {
				kind = "S"
			}
			fmt.Fprintf(&b, "%s@%d", kind, c.start)
		}
		b.WriteByte(']')
	}
	if w.pinned != nil {
		fmt.Fprintf(&b, " pinned=%v", w.pinned)
	}
	return b.String()
}

// goldenTally is what a rendering reached, so a floor can tell a corpus that was
// walked from one that was skipped.
type goldenTally struct {
	walks, ok, failed map[string]int // by set
	snippets          int
}

// renderSnippets walks every snippet of every set with w and renders the answers,
// one line per snippet and entry kind.
func renderSnippets(t *testing.T, w goldenWalker) (string, goldenTally) {
	t.Helper()
	tally := goldenTally{walks: map[string]int{}, ok: map[string]int{}, failed: map[string]int{}}
	var b strings.Builder
	record := func(set string, res goldenWalk) {
		tally.walks[set]++
		if res.err == nil {
			tally.ok[set]++
		} else {
			tally.failed[set]++
		}
	}
	for _, set := range goldenSets() {
		for i, text := range set.snippets {
			tally.snippets++
			sql := goldenSQL(set, text)
			var fail map[int]error
			if set.fail != nil {
				fail = set.fail[i]
			}
			if set.mode == goldenMacro {
				sql = "SELECT " + text + " FROM users"
			}
			for _, kind := range goldenKinds(set) {
				ctx, e := goldenParse(t, set.mode, sql)
				res := w.snippet(t, set, fail, goldenResolver(t, set, sql), kind, ctx, e)
				record(set.name, res)
				fmt.Fprintf(&b, "%s\t%s\t%s\t%q\t%s\n", set.name, set.mode, kind, goldenInput(text, fail), goldenWalkLine(kind, res))
			}
		}
	}
	for _, c := range goldenBindings() {
		sql := "SELECT * FROM " + c.from + " WHERE " + c.where
		for _, kind := range goldenBindingKinds(c) {
			ctx, e := goldenParse(t, goldenWhere, sql)
			a, s := goldenScopes[c.scope](t)
			r := expr.New(a, s)
			r.SetTokens(mustTokens(t, sql))
			res := w.bound(t, c, r, kind, ctx, e)
			record("bindings", res)
			fmt.Fprintf(&b, "%s\t%s\t%s\t%q\t%s\n", c.name, goldenWhere, kind, c.where, goldenWalkLine(kind, res))
		}
	}
	return b.String(), tally
}

func goldenBindingKinds(c goldenBinding) []expr.WalkKind {
	if c.kinds != nil {
		return c.kinds
	}
	return walkKinds
}

// goldenInput is the snippet, with the planner calls it is told to fail.
func goldenInput(text string, fail map[int]error) string {
	if len(fail) == 0 {
		return text
	}
	var parts []string
	for n := 1; n <= len(fail)+2; n++ {
		if err := fail[n]; err != nil {
			parts = append(parts, fmt.Sprintf("%d:%v", n, err))
		}
	}
	return text + " /* fails " + strings.Join(parts, ", ") + " */"
}

// goldenGuards are the structural guards, over the parse tree or over the AST.
type goldenGuards struct {
	exists, subquery, scalarPosition func(ctx antlrgen.IExpressionContext, e ast.Expr) bool
	anyWhere                         func(root antlrgen.IRootContext, stmt ast.Node) bool
	windowed, orderBy                func(root antlrgen.IRootContext, stmt ast.Node) error
	arrayAgg                         func(awf *antlrgen.AggregateWindowedFunctionContext, call *ast.FuncCallExpr) (bool, int, error)
}

// goldenArrayAggCalls are ARRAY_AGG calls for the options guard.
var goldenArrayAggCalls = []string{
	"ARRAY_AGG(id)", "ARRAY_AGG(id IGNORE NULLS)", "ARRAY_AGG(id RESPECT NULLS)", "ARRAY_AGG(id LIMIT 0)", "ARRAY_AGG(id LIMIT 7)",
	"ARRAY_AGG(id IGNORE NULLS LIMIT 2147483647)", "ARRAY_AGG(id LIMIT 2147483648)", "ARRAY_AGG(id LIMIT 99999999999999999999)",
	"ARRAY_AGG(id LIMIT 1.5)", "ARRAY_AGG(id LIMIT 1e2)", "ARRAY_AGG(id ORDER BY id LIMIT 3)", "ARRAY_AGG(DISTINCT id LIMIT 3)",
}

// goldenGuardTally counts the answers, per guard and per answer: a guard that is
// true, or false, everywhere proves nothing.
type goldenGuardTally struct {
	statements, exprs, unpaired      int
	exists, subquery, scalarPosition [2]int // false, true
	anyWhere                         [2]int
	windowedErrors, orderByErrors    int
	optionErrors, optionLimits       int
}

func goldenBits(bits []bool) string {
	var b strings.Builder
	for _, v := range bits {
		if v {
			b.WriteByte('T')
		} else {
			b.WriteByte('F')
		}
	}
	return b.String()
}

func goldenCount(v bool, c *[2]int) {
	if v {
		c[1]++
	} else {
		c[0]++
	}
}

func goldenErrText(err error) string {
	if err == nil {
		return "ok"
	}
	return goldenErrorLine(err)
}

// goldenExprContexts is every expression context under n, parents first.
func goldenExprContexts(n antlr.Tree) []antlrgen.IExpressionContext {
	var out []antlrgen.IExpressionContext
	if ec, ok := n.(antlrgen.IExpressionContext); ok {
		out = append(out, ec)
	}
	for i := range n.GetChildCount() {
		out = append(out, goldenExprContexts(n.GetChild(i))...)
	}
	return out
}

func goldenFindArrayAgg(n antlr.Tree) *antlrgen.AggregateWindowedFunctionContext {
	if awf, ok := n.(*antlrgen.AggregateWindowedFunctionContext); ok && awf.ARRAY_AGG() != nil {
		return awf
	}
	for i := range n.GetChildCount() {
		if awf := goldenFindArrayAgg(n.GetChild(i)); awf != nil {
			return awf
		}
	}
	return nil
}

// renderGuards renders the answers of every guard over the guard statements: the
// EXISTS guards on the statement and on each of its expression contexts, in
// parse tree order, then the aggregate guards on the guard statements and the
// ARRAY_AGG options of the calls.
func renderGuards(t *testing.T, g goldenGuards) (string, goldenGuardTally) {
	t.Helper()
	var tally goldenGuardTally
	var b strings.Builder
	for _, sql := range goldenGuardStatements() {
		root, err := parser.Parse(sql)
		if err != nil {
			fmt.Fprintf(&b, "STATEMENT\t%q\tSKIPPED the ANTLR parser rejects it\n", sql)
			continue
		}
		stmt, err := parse.ParseSQL(sql)
		if err != nil {
			fmt.Fprintf(&b, "STATEMENT\t%q\tSKIPPED the AST parser rejects it\n", sql)
			continue
		}
		tally.statements++
		anyWhere := g.anyWhere(root, stmt)
		goldenCount(anyWhere, &tally.anyWhere)
		var exists, subquery, scalar []bool
		unpaired := 0
		for _, ctx := range goldenExprContexts(root) {
			tally.exprs++
			e, outcome := exprshadow.Pair(ctx)
			if outcome != exprshadow.Paired {
				tally.unpaired++
				unpaired++
				continue
			}
			exists, subquery, scalar = append(exists, g.exists(ctx, e)), append(subquery, g.subquery(ctx, e)), append(scalar, g.scalarPosition(ctx, e))
			goldenCount(exists[len(exists)-1], &tally.exists)
			goldenCount(subquery[len(subquery)-1], &tally.subquery)
			goldenCount(scalar[len(scalar)-1], &tally.scalarPosition)
		}
		fmt.Fprintf(&b, "STATEMENT\t%q\tanywhere=%v exprs=%d unpaired=%d exists=%s subquery=%s scalar-position=%s\n",
			sql, anyWhere, len(exists)+unpaired, unpaired, goldenBits(exists), goldenBits(subquery), goldenBits(scalar))
	}
	for _, sql := range goldenGuardSQL {
		root, err := parser.Parse(sql)
		if err != nil {
			t.Fatalf("parse %q: %v", sql, err)
		}
		stmt, err := parse.ParseSQL(sql)
		if err != nil {
			t.Fatalf("lower %q: %v", sql, err)
		}
		windowed, orderBy := g.windowed(root, stmt), g.orderBy(root, stmt)
		if windowed != nil {
			tally.windowedErrors++
		}
		if orderBy != nil {
			tally.orderByErrors++
		}
		fmt.Fprintf(&b, "AGGREGATE\t%q\twindowed=%s orderby=%s\n", sql, goldenErrText(windowed), goldenErrText(orderBy))
	}
	for _, call := range goldenArrayAggCalls {
		sql := "SELECT " + call + " FROM users"
		root, err := parser.Parse(sql)
		if err != nil {
			t.Fatalf("parse %q: %v", sql, err)
		}
		awf := goldenFindArrayAgg(root)
		e, err := parse.ParseExpression(call)
		if err != nil {
			t.Fatalf("%s: %v", call, err)
		}
		f, ok := e.(*ast.FuncCallExpr)
		if awf == nil || !ok {
			t.Fatalf("%s: no ARRAY_AGG call (%v, %T)", call, awf, e)
		}
		ignore, limit, optErr := g.arrayAgg(awf, f)
		if optErr != nil {
			tally.optionErrors++
		} else if limit != values.ArrayAggNoLimit {
			tally.optionLimits++
		}
		fmt.Fprintf(&b, "ARRAY_AGG\t%q\tignore-nulls=%v limit=%d %s\n", call, ignore, limit, goldenErrText(optErr))
	}
	return b.String(), tally
}
