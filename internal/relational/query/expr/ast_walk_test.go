package expr_test

import (
	"errors"
	"fmt"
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

func walkLegacy(r *expr.Resolver, kind expr.WalkKind, ctx antlrgen.IExpressionContext) walkOutcome {
	var o walkOutcome
	switch kind {
	case expr.WalkKindPredicate:
		o.p, o.err = r.WalkPredicate(ctx)
	case expr.WalkKindExpression:
		o.v, o.err = r.WalkExpression(ctx)
	default:
		o.v, o.err = r.WalkExpressionForProjection(ctx)
	}
	return o
}

func walkAST(r *expr.Resolver, kind expr.WalkKind, e ast.Expr) walkOutcome {
	var o walkOutcome
	switch kind {
	case expr.WalkKindPredicate:
		o.p, o.err = r.WalkPredicateAST(e)
	case expr.WalkKindExpression:
		o.v, o.err = r.WalkExpressionAST(e)
	default:
		o.v, o.err = r.WalkExpressionForProjectionAST(e)
	}
	return o
}

// walkKinds are the three entry points, which differ in the position they walk in.
var walkKinds = []expr.WalkKind{expr.WalkKindPredicate, expr.WalkKindExpression, expr.WalkKindProjection}

// walkBoth walks ctx with the ANTLR walker on r and its AST expression e with
// the AST walker on rAST, two resolvers of the same scope in the same state,
// and requires everything to agree: the error, the value or predicate, the
// value's explain text and type, and the positional-parameter counter, which it
// reads off the ordinal the next '?' gets. It returns the ANTLR walk's outcome,
// and notPorted when the AST walker stopped at a node kind it does not walk.
func walkBoth(t *testing.T, kind expr.WalkKind, ctx antlrgen.IExpressionContext, e ast.Expr, r, rAST *expr.Resolver) (out walkOutcome, notPorted *expr.NotPortedError) {
	t.Helper()
	sql, _ := exprshadow.TextOf(ctx)
	out = walkLegacy(r, kind, ctx)
	got := walkAST(rAST, kind, e)
	if errors.As(got.err, &notPorted) {
		return out, notPorted
	}
	clause := kind.String()
	if err := exprshadow.CompareErrors(sql, clause, out.err, got.err); err != nil {
		t.Errorf("%v", err)
		return out, nil
	}
	if out.err == nil {
		if kind == expr.WalkKindPredicate {
			if err := exprshadow.ComparePredicates(sql, clause, out.p, got.p); err != nil {
				t.Errorf("%v", err)
			}
		} else {
			if err := exprshadow.CompareValues(sql, clause, []values.Value{out.v}, []values.Value{got.v}); err != nil {
				t.Errorf("%v", err)
			}
			if lt, gt := out.v.Type().String(), got.v.Type().String(); lt != gt {
				t.Errorf("%s: type %s, AST %s", sql, lt, gt)
			}
			if le, ge := values.ExplainValue(out.v), values.ExplainValue(got.v); le != ge {
				t.Errorf("%s: explain %s, AST %s", sql, le, ge)
			}
		}
	}
	sentinel := parseFirstWhereExpr(t, "SELECT * FROM users WHERE ?")
	sentinelAST, outcome := exprshadow.Pair(sentinel)
	if outcome != exprshadow.Paired {
		t.Fatalf("the sentinel does not pair: %v", outcome)
	}
	l, _ := r.WalkExpression(sentinel)
	g, _ := rAST.WalkExpressionAST(sentinelAST)
	if le, ge := values.ExplainValue(l), values.ExplainValue(g); le != ge {
		t.Errorf("%s: the counter after the walk gives %s, AST %s", sql, le, ge)
	}
	return out, nil
}

// whereBoth walks a WHERE expression of sql with each entry kind, on fresh
// resolvers, through walkBoth.
func whereBoth(t *testing.T, where string, setup func(r *expr.Resolver)) (notPorted []*expr.NotPortedError) {
	t.Helper()
	return whereBothIn(t, where, buildScope, setup)
}

// whereBothIn is whereBoth over the scope build makes.
func whereBothIn(t *testing.T, where string, build func(*testing.T) (*semantic.Analyzer, *semantic.Scope), setup func(r *expr.Resolver)) (notPorted []*expr.NotPortedError) {
	t.Helper()
	sql := "SELECT * FROM users u WHERE " + where
	for _, kind := range walkKinds {
		a, s := build(t)
		r, rAST := expr.New(a, s), expr.New(a, s)
		if setup != nil {
			setup(r)
			setup(rAST)
		}
		ctx := parseFirstWhereExpr(t, sql)
		e, outcome := exprshadow.Pair(ctx)
		if outcome != exprshadow.Paired {
			t.Fatalf("%s: the call does not pair: %v", sql, outcome)
		}
		toks, err := parse.Tokenize(sql)
		if err != nil {
			t.Fatal(err)
		}
		rAST.SetTokens(toks)
		_, np := walkBoth(t, kind, ctx, e, r, rAST)
		notPorted = append(notPorted, np)
	}
	return notPorted
}

// The families of PR3 walk to the same result as the ANTLR walker's, in every
// position, including the errors and the quirks of the ANTLR walker.
func TestASTWalkerMatchesTheANTLRWalkerOnThePortedFamilies(t *testing.T) {
	t.Parallel()
	wheres := []string{
		// literals
		"1", "-5", "1.5", "-1.5", "2L", "3000000000", "1e3", "'a'", "'it''s'", "'a' 'b'", "NULL", "TRUE", "false",
		"x'CAFE'", "X'cafe'", "b64'yv4='", "x'CAF'", "X'CAF'", "b64'a'", "B64'a=='",
		"N'abc'", "_utf8'abc'", "'abc' COLLATE utf8_bin", "B'101'",
		// parameters, in source order
		"?", "?foo", "$bar", "? = ?", "id = ? AND name = ?foo AND ? = id", "(?) = (?)", "((?))",
		// column references
		"id", "u.id", "U.NAME", "\"name\"", "\"NAME\"", "u.\"name\"", "nosuch", "u.nosuch", "x.id", "users", "u", "a.b.c", "active", "u.active",
		// parentheses, which keep a one-field record that an operand flattens
		"(id)", "((id))", "(name) = 'x'", "(id = 1)", "(1)", "((id = 1) AND (name = 'x'))", "(nosuch)", "(id = nosuch)", "(id AND active)", "(? AND id)", "(id AND ?)", "(? AND active)",
		"(active)", "(NOT active)", "((active))", "NOT (active)", "NOT ((active OR admin))", "(id) = (1)", "(id) + 1 = 2",
		// logic
		"active AND admin", "active OR admin", "active XOR admin", "NOT active", "!active", "NOT NOT active", "NOT (NOT active)",
		"active AND NOT admin OR active", "active AND admin AND active", "active OR admin OR active", "active && admin", "active || admin",
		"id AND active", "NOT id", "NOT name", "NOT 1", "NOT NULL", "NOT TRUE", "NOT ?", "NOT ? AND ?", "active AND nosuch", "nosuch AND active",
		"(active XOR admin) XOR active", "NOT (id = 1)", "NOT (id = 1 AND name = 'x')", "NOT id = 1",
		// comparisons
		"id = 1", "1 = id", "id <> 1", "id != 1", "id < 1", "id <= 1", "id > 1", "id >= 1", "name = 'x'", "name <> 'x'",
		"id IS DISTINCT FROM 1", "id IS NOT DISTINCT FROM ?", "name = ?foo", "id = nosuch", "nosuch = ?", "? = nosuch",
		"id = name", "name = 1", "id >= 1.5", "id = 5000000000", "(id = 1) = (name = 'x')", "(id = 1) = TRUE", "id = NULL", "NULL = NULL",
		"active = TRUE", "TRUE = TRUE", "1 = 1", "'a' = 'a'", "id = id", "u = u", "users = users", "(id, name) = (id, name)",
		"id = 1 AND name = 'x' OR active", "id = 1 = TRUE",
	}
	for _, where := range wheres {
		t.Run(where, func(t *testing.T) {
			t.Parallel()
			for _, np := range whereBoth(t, where, nil) {
				if np != nil {
					if !isExpectedUnported(where) {
						t.Errorf("%q: the AST walker stopped at an unported %s (%s)", where, np.Family, np.Node)
					}
				}
			}
		})
	}
}

// isExpectedUnported lists the snippets of the test above whose node kinds a
// later PR ports.
func isExpectedUnported(string) bool { return false }

// A node kind the AST walker does not walk fails with a *NotPortedError that
// names its family, in each entry kind, never with a guess.
func TestASTWalkerRefusesUnportedKindsWithTheirFamily(t *testing.T) {
	t.Parallel()
	cases := []struct{ where, family string }{
		{"id + cardinality(xs) = 2", "user-function"},
		{"id IN (1, cardinality(xs))", "user-function"},
		{"cardinality(xs) BETWEEN 1 AND 2", "user-function"},
		{"cardinality(xs) IS NULL", "user-function"},
		{"id = [cardinality(xs)]", "user-function"},
		{"[1][cardinality(xs)] = 1", "user-function"},
		{"(id, cardinality(xs)) = (1, 2)", "user-function"},
		{"cardinality(xs) = 1", "user-function"},
		{"count(cardinality(xs)) = 1", "user-function"},
		{"cast(cardinality(xs) AS STRING) = '1'", "user-function"},
		{"CASE WHEN active THEN TRUE ELSE FALSE END", "case"},
		{"EXISTS (SELECT 1 FROM users)", "exists-subquery"},
		{"id = (SELECT 1)", "exists-subquery"},
	}
	for _, c := range cases {
		t.Run(c.where, func(t *testing.T) {
			t.Parallel()
			for i, np := range whereBoth(t, c.where, nil) {
				if np == nil {
					// Only a walk that fails before the node is reached may not.
					continue
				}
				if np.Family != c.family {
					t.Errorf("%s walk of %q stopped at family %q (%s), want %q", walkKinds[i], c.where, np.Family, np.Node, c.family)
				}
			}
		})
	}
}

// An EXISTS below a projection is rejected before anything else is walked, so
// the AST walker must stop at it before it reports an error of an operand.
func TestASTWalkerProjectionExistsComesFirst(t *testing.T) {
	t.Parallel()
	a, s := buildScope(t)
	r := expr.New(a, s)
	ctx := parseFirstWhereExpr(t, "SELECT * FROM users WHERE nosuch = 1 AND EXISTS (SELECT 1 FROM users)")
	e, _ := exprshadow.Pair(ctx)
	_, err := r.WalkExpressionForProjectionAST(e)
	var np *expr.NotPortedError
	if !errors.As(err, &np) || np.Family != "exists-subquery" {
		t.Fatalf("got %v, want the unported EXISTS", err)
	}
	if _, err := r.WalkExpressionAST(e); errors.As(err, &np) {
		t.Fatalf("a predicate-position walk reached the EXISTS before the missing column: %v", err)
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
	for _, lit := range []string{"x'CAF'", "X'CAF'", "b64'a'", "B64'a=='"} {
		sql := "SELECT * FROM users WHERE " + lit
		a, s := buildScope(t)
		ctx := parseFirstWhereExpr(t, sql)
		e, _ := exprshadow.Pair(ctx)
		var want, got *expr.InvalidBinaryLiteralError
		legacy := walkLegacy(expr.New(a, s), expr.WalkKindExpression, ctx)
		if !errors.As(legacy.err, &want) || want.Text != lit {
			t.Fatalf("%s: ANTLR walker: %v", lit, legacy.err)
		}
		withTokens := expr.New(a, s)
		withTokens.SetTokens(mustTokens(t, sql))
		if _, err := withTokens.WalkExpressionAST(e); !errors.As(err, &got) || got.Text != lit || got.Reason != want.Reason {
			t.Errorf("%s: AST walker error %v, want it to quote %q with %q", lit, err, lit, want.Reason)
		}
		// Without the table the canonical spelling is quoted.
		if _, err := expr.New(a, s).WalkExpressionAST(e); !errors.As(err, &got) || got.Reason != want.Reason {
			t.Errorf("%s: no table: %v", lit, err)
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

// siteTokens returns the first token of each constant and each parameter of
// tree, in source order: the tokens the ANTLR walker's bindings are keyed by.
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

// A bound literal and a bound parameter read their binding by offset, as the
// ANTLR walker reads it by token, and a decision from a pooled constant's value
// pins it in the table the resolver holds, not in the planner's.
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
			var root antlr.Tree = ctx
			for root.GetParent() != nil {
				root = root.GetParent()
			}
			e, _ := exprshadow.Pair(ctx)
			stream := ctx.GetStart().GetInputStream()
			conv := expr.NewTokenOffsets(stream)
			legacyTable := expr.NewBindings(stream, nil, nil)
			var toks []antlr.Token
			var refs []*values.ConstantObjectValue
			for i, tok := range siteTokens(ctx) {
				v := values.Value(&values.ConstantValue{Value: int64(5), Typ: values.NullableLong})
				if c.pooled {
					ref := values.NewConstantObjectValue(values.NamedCorrelationIdentifier("q"), fmt.Sprint(i), v.Type())
					legacyTable.Bind(expr.Binding{Offset: conv.TokenOffset(tok), Value: ref, Literal: v, Position: i})
					expr.BindSpecializableParameter(tok, ref, v, func() { legacyTable.Pin(i) })
					refs = append(refs, ref)
				} else {
					legacyTable.Bind(expr.Binding{Offset: conv.TokenOffset(tok), Value: v})
					expr.BindParameter(tok, v)
				}
				toks = append(toks, tok)
			}
			expr.ObserveBound(legacyTable, root)
			defer func() {
				expr.ObserveReleased(legacyTable, root)
				for _, tok := range toks {
					expr.UnbindParameter(tok)
				}
				for _, ref := range refs {
					expr.ForgetSpecializable(ref)
				}
			}()

			r := expr.New(a, newScope())
			legacy := walkLegacy(r, expr.WalkKindPredicate, ctx)
			fork := legacyTable.Fork(nil)
			rAST := expr.New(a, newScope())
			rAST.SetBindings(fork)
			got := walkAST(rAST, expr.WalkKindPredicate, e)
			if err := exprshadow.CompareErrors(sql, "predicate", legacy.err, got.err); err != nil {
				t.Fatal(err)
			}
			if legacy.err == nil {
				if err := exprshadow.ComparePredicates(sql, "predicate", legacy.p, got.p); err != nil {
					t.Fatal(err)
				}
			}
			if want := legacyTable.Pinned(); fmt.Sprint(fork.Pinned()) != fmt.Sprint(want) || fmt.Sprint(want) != fmt.Sprint(append([]int{}, c.wantPinned...)) {
				t.Errorf("pinned: AST %v, ANTLR %v, want %v", fork.Pinned(), want, c.wantPinned)
			}
		})
	}
}
