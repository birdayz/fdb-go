package expr_test

import (
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/ast/parse"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/query/expr/exprshadow"
	"fdb.dev/internal/relational/query/semantic"
)

// walkOutcome is what one walk returned.
type walkOutcome struct {
	v   values.Value
	p   predicates.QueryPredicate
	err error
}

func walkAST(r *expr.Resolver, kind expr.WalkKind, e ast.Expr, where bool) walkOutcome {
	var o walkOutcome
	switch kind {
	case expr.WalkKindPredicate:
		if where {
			o.p, o.err = r.WalkWherePredicateAST(e)
		} else {
			o.p, o.err = r.WalkPredicateAST(e)
		}
	case expr.WalkKindExpression:
		o.v, o.err = r.WalkExpressionAST(e)
	case expr.WalkKindMacroBody:
		o.v, o.err = r.WalkMacroBodyAST(e)
	default:
		o.v, o.err = r.WalkExpressionForProjectionAST(e)
	}
	return o
}

// walkKinds are the three entry points, which differ in the position they walk in.
var walkKinds = []expr.WalkKind{expr.WalkKindPredicate, expr.WalkKindExpression, expr.WalkKindProjection}

// walkOne walks the AST expression e of ctx on r, with the token table of the
// text.
func walkOne(t *testing.T, kind expr.WalkKind, ctx antlrgen.IExpressionContext, e ast.Expr, r *expr.Resolver) walkOutcome {
	t.Helper()
	sql, _ := exprshadow.TextOf(ctx)
	r.SetTokens(mustTokens(t, sql))
	res := observed(r, kind, ctx, e, func() expr.WalkResult {
		o := walkAST(r, kind, e, isWhereExpr(ctx))
		return expr.WalkResult{Value: o.v, Predicate: o.p, Err: o.err}
	})
	return walkOutcome{v: res.Value, p: res.Predicate, err: res.Err}
}

// whereWalk walks a WHERE expression of sql with each entry kind, on fresh
// resolvers, and returns the outcomes in the order of walkKinds.
func whereWalk(t *testing.T, where string, setup func(r *expr.Resolver)) []walkOutcome {
	t.Helper()
	return whereWalkIn(t, where, buildScope, setup)
}

// whereWalkIn is whereWalk over the scope build makes.
func whereWalkIn(t *testing.T, where string, build func(*testing.T) (*semantic.Analyzer, *semantic.Scope), setup func(r *expr.Resolver)) []walkOutcome {
	t.Helper()
	sql := "SELECT * FROM users u WHERE " + where
	var outs []walkOutcome
	for _, kind := range walkKinds {
		a, s := build(t)
		r := expr.New(a, s)
		if setup != nil {
			setup(r)
		}
		ctx := parseFirstWhereExpr(t, sql)
		e, outcome := exprshadow.Pair(ctx)
		if outcome != exprshadow.Paired {
			t.Fatalf("%s: the call does not pair: %v", sql, outcome)
		}
		outs = append(outs, walkOne(t, kind, ctx, e, r))
	}
	return outs
}

// Every family of the AST walker is listed, so that a lane's family floor sees it.
func TestASTWalkerFamiliesAreAllPorted(t *testing.T) {
	t.Parallel()
	want := []string{
		"literal", "param", "column", "paren", "logic", "comparison",
		"is-in-between-like", "arithmetic-bitwise", "array", "subscript", "record", "function", "cast", "aggregate",
		"user-function", "window", "vector-distance", "case", "exists-subquery",
	}
	got := expr.PortedFamilies()
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("families %v, want %v", got, want)
	}
}

// An EXISTS nested below a projection is rejected before anything else is
// walked, so the walk must stop at it before it reports an error of an
// operand; a predicate-position walk does not.
func TestASTWalkerProjectionExistsComesFirst(t *testing.T) {
	t.Parallel()
	a, s := buildScope(t)
	r := expr.New(a, s)
	ctx := parseFirstWhereExpr(t, "SELECT * FROM users WHERE nosuch = 1 AND EXISTS (SELECT 1 FROM users)")
	e, _ := exprshadow.Pair(ctx)
	_, err := r.WalkExpressionForProjectionAST(e)
	var nested *expr.NestedExistsProjectionError
	if !errors.As(err, &nested) {
		t.Fatalf("got %v, want the nested EXISTS", err)
	}
	if _, err := r.WalkExpressionAST(e); errors.As(err, &nested) {
		t.Fatalf("a predicate-position walk rejected the nested EXISTS: %v", err)
	}
}

func TestASTWalkerNilExpression(t *testing.T) {
	t.Parallel()
	a, s := buildScope(t)
	r := expr.New(a, s)
	if _, err := r.WalkPredicateAST(nil); err == nil {
		t.Error("WalkPredicateAST(nil) succeeded")
	}
	if _, err := r.WalkExpressionAST(nil); err == nil {
		t.Error("WalkExpressionAST(nil) succeeded")
	}
	if _, err := r.WalkExpressionForProjectionAST(nil); err == nil {
		t.Error("WalkExpressionForProjectionAST(nil) succeeded")
	}
}

// The 22F03 message quotes the literal as written, which the AST holds only as
// its body: the token table supplies the spelling.
func TestASTWalkerBytesLiteralErrorQuotesTheSource(t *testing.T) {
	t.Parallel()
	for _, c := range []struct{ lit, canonical string }{
		{"x'CAF'", "x'CAF'"},
		{"X'CAF'", "x'CAF'"},
		{"b64'a'", "b64'a'"},
		{"B64'a=='", "b64'a=='"},
	} {
		sql := "SELECT * FROM users WHERE " + c.lit
		a, s := buildScope(t)
		ctx := parseFirstWhereExpr(t, sql)
		e, _ := exprshadow.Pair(ctx)
		var got *expr.InvalidBinaryLiteralError
		withTokens := expr.New(a, s)
		withTokens.SetTokens(mustTokens(t, sql))
		if _, err := withTokens.WalkExpressionAST(e); !errors.As(err, &got) || got.Text != c.lit {
			t.Errorf("%s: error %v, want it to quote %q", c.lit, err, c.lit)
		}
		// Without the table the canonical spelling is quoted.
		if _, err := expr.New(a, s).WalkExpressionAST(e); !errors.As(err, &got) || got.Text != c.canonical {
			t.Errorf("%s: no table: %v, want it to quote %q", c.lit, err, c.canonical)
		}
	}
}

func mustTokens(t *testing.T, sql string) *ast.Tokens {
	t.Helper()
	toks, err := parse.Tokenize(sql)
	if err != nil {
		t.Fatal(err)
	}
	return toks
}

// siteOffsets returns the byte offset of the first byte of each literal and each
// parameter under e, in source order: the offsets a statement's bindings are
// keyed by.
func siteOffsets(e ast.Node) []int {
	var out []int
	ast.Inspect(e, func(n ast.Node) bool {
		switch n.(type) {
		case *ast.LiteralExpr, *ast.ParamExpr:
			out = append(out, n.Pos().Start.Offset)
			return false
		}
		return true
	})
	return out
}

// siteTokens returns the first token of each constant and each parameter of
// tree, in source order.
func siteTokens(tree antlr.Tree) []antlr.Token {
	var out []antlr.Token
	var visit func(antlr.Tree)
	visit = func(n antlr.Tree) {
		switch x := n.(type) {
		case *antlrgen.PreparedStatementParameterContext:
			out = append(out, x.GetStart())
			return
		case antlrgen.IConstantContext:
			out = append(out, x.GetStart())
			return
		}
		for i := range n.GetChildCount() {
			visit(n.GetChild(i))
		}
	}
	visit(tree)
	return out
}

// A bound literal and a bound parameter read their binding by offset, and a
// decision from a pooled constant's value pins it in the table the resolver
// holds.
func TestASTWalkerReadsBindingsAndPinsThroughTheTable(t *testing.T) {
	t.Parallel()
	tbl := &semantic.StaticTable{
		TableName: semantic.ParseQualifiedName("T", false),
		TableColumns: []semantic.Column{
			{Id: semantic.NewUnquoted("i"), Type: "INT"},
			{Id: semantic.NewUnquoted("d"), Type: "DOUBLE"},
		},
	}
	a := semantic.NewAnalyzer(semantic.NewInMemoryCatalog(tbl), false)
	newScope := func() *semantic.Scope {
		s := semantic.NewScope(nil)
		if err := s.AddSource(semantic.ScopeSource{Table: tbl, Alias: semantic.NewUnquoted("t")}); err != nil {
			t.Fatal(err)
		}
		return s
	}
	for _, c := range []struct {
		name, where string
		pooled      bool
		wantPinned  []int
	}{
		{"literal bound to a pool reference of another numeric type pins", "d = 5", true, []int{0}},
		{"same type does not pin", "i = 5", true, nil},
		{"parameter bound to a plain value", "i = ?", false, nil},
		{"two sites, the second pinned", "i = 1 AND d = 2", true, []int{1}},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			sql := "SELECT * FROM t WHERE " + c.where
			ctx := parseFirstWhereExpr(t, sql)
			e, _ := exprshadow.Pair(ctx)
			table := expr.NewBindings(nil, nil, nil)
			for i, off := range siteOffsets(e) {
				v := values.Value(&values.ConstantValue{Value: int64(5), Typ: values.NullableLong})
				if c.pooled {
					ref := values.NewConstantObjectValue(values.NamedCorrelationIdentifier("q"), fmt.Sprint(i), v.Type())
					table.Bind(expr.Binding{Offset: off, Value: ref, Literal: v, Position: i})
				} else {
					table.Bind(expr.Binding{Offset: off, Value: v})
				}
			}
			rAST := expr.New(a, newScope())
			rAST.SetBindings(table)
			got := walkAST(rAST, expr.WalkKindPredicate, e, isWhereExpr(ctx))
			if got.err != nil {
				t.Fatal(got.err)
			}
			if fmt.Sprint(table.Pinned()) != fmt.Sprint(append([]int{}, c.wantPinned...)) {
				t.Errorf("pinned %v, want %v", table.Pinned(), c.wantPinned)
			}
		})
	}
}
