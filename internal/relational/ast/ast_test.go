package ast_test

import (
	goast "go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode"

	"fdb.dev/internal/relational/ast"
)

func TestIdentQuotingAndNormalization(t *testing.T) {
	t.Parallel()

	unquoted := ast.NewIdent("Orders", false)
	if unquoted.Normalized() != "ORDERS" {
		t.Fatalf("unquoted.Normalized() = %q, want ORDERS", unquoted.Normalized())
	}
	if unquoted.String() != "Orders" {
		t.Fatalf("unquoted.String() = %q, want Orders", unquoted.String())
	}

	quoted := ast.NewIdent("Orders", true)
	if quoted.Normalized() != "Orders" {
		t.Fatalf("quoted.Normalized() = %q, want Orders", quoted.Normalized())
	}
	if quoted.String() != `"Orders"` {
		t.Fatalf("quoted.String() = %q", quoted.String())
	}

	if unquoted.EqualNormalized(quoted) {
		t.Fatal("ORDERS should not equal Orders after normalization")
	}
	if !unquoted.EqualNormalized(ast.NewIdent("orders", false)) {
		t.Fatal("Orders and orders should match after normalization")
	}

	// RFC-238: a single quoted identifier containing a dot is one segment,
	// distinct from a two-segment qualified identifier.
	dottedQuoted := ast.NewQualifiedName(ast.Span{}, ast.NewIdent("a.b", true))
	twoSegs := ast.NewQualifiedName(ast.Span{}, ast.NewIdent("a", false), ast.NewIdent("b", false))
	if len(dottedQuoted.NormalizedParts()) != 1 || dottedQuoted.NormalizedParts()[0] != "a.b" {
		t.Fatalf("dottedQuoted parts = %v, want [a.b]", dottedQuoted.NormalizedParts())
	}
	if len(twoSegs.NormalizedParts()) != 2 || twoSegs.String() != "a.b" {
		t.Fatalf("twoSegs = %v (%q)", twoSegs.NormalizedParts(), twoSegs.String())
	}
	if dottedQuoted.String() != `"a.b"` {
		t.Fatalf("dottedQuoted.String() = %q", dottedQuoted.String())
	}
}

func TestFormatAndEqual(t *testing.T) {
	t.Parallel()

	spanA := ast.Span{
		Start: ast.Position{Offset: 0, Line: 1, Column: 0},
		End:   ast.Position{Offset: 10, Line: 1, Column: 10},
	}
	spanB := ast.Span{
		Start: ast.Position{Offset: 5, Line: 2, Column: 4},
		End:   ast.Position{Offset: 20, Line: 2, Column: 19},
	}

	mkSelect := func(sp ast.Span, quoted bool) *ast.SelectStmt {
		col := func(parts ...ast.Ident) *ast.ColumnRefExpr {
			return ast.NewColumnRefExpr(ast.ColumnRefExprParams{Name: ast.NewQualifiedName(sp, parts...), Span: sp})
		}
		return ast.NewSelectStmt(ast.SelectStmtParams{
			Span: sp,
			Query: ast.NewSelectQuery(ast.SelectQueryParams{
				Span:     sp,
				Distinct: true,
				Items: []ast.SelectItem{
					ast.NewSelectExpr(ast.SelectExprParams{Expr: col(ast.NewIdent("t", false), ast.NewIdent("Id", quoted)), Span: sp}),
				},
				From: []ast.TableExpr{
					ast.NewTableRef(ast.TableRefParams{
						Name:     ast.NewQualifiedName(sp, ast.NewIdent("users", false)),
						Alias:    ast.NewIdent("t", false),
						HasAlias: true,
						Span:     sp,
					}),
				},
				Where: ast.NewBinaryExpr(ast.BinaryExprParams{
					Op:    ast.OpGt,
					Left:  col(ast.NewIdent("Id", quoted)),
					Right: ast.NewLiteralExpr(ast.LiteralExprParams{Kind: ast.LitInt, NumText: "0", Span: sp}),
					Span:  sp,
				}),
			}),
		})
	}

	s1 := mkSelect(spanA, false)
	s2 := mkSelect(spanB, false)
	s3 := mkSelect(spanA, true)

	if !ast.Equal(s1, s2) {
		t.Fatal("ast.Equal should ignore Span differences")
	}
	if ast.Equal(s1, s3) {
		t.Fatal("ast.Equal should preserve Ident.Quoted distinction")
	}
	if got, want := ast.Format(s1), "SELECT DISTINCT t.Id FROM users AS t WHERE Id > 0"; got != want {
		t.Fatalf("Format(s1) = %q, want %q", got, want)
	}
	if got, want := ast.Format(s3), `SELECT DISTINCT t."Id" FROM users AS t WHERE "Id" > 0`; got != want {
		t.Fatalf("Format(s3) = %q, want %q", got, want)
	}
}

func TestFormatTypedNilNodeIsEmpty(t *testing.T) {
	t.Parallel()

	var q *ast.SelectQuery
	var e *ast.FuncCallExpr
	for name, n := range map[string]ast.Node{"nil": nil, "typed nil query": q, "typed nil expr": e} {
		if got := ast.Format(n); got != "" {
			t.Errorf("Format(%s) = %q, want empty", name, got)
		}
	}
}

func TestFuncCallKindIsStoredAndNamed(t *testing.T) {
	t.Parallel()

	for _, k := range []ast.FuncCallKind{ast.FuncBuiltin, ast.FuncUserDefined, ast.FuncAggregate, ast.FuncWindow, ast.FuncSpecific} {
		fc := ast.NewFuncCallExpr(ast.FuncCallExprParams{Kind: k, Name: ast.NewIdent("f", false)})
		if fc.Kind() != k || k.String() == "unknown" {
			t.Errorf("kind %d: Kind() = %d, String() = %q", k, fc.Kind(), k.String())
		}
	}
	if got := ast.NewFuncCallExpr(ast.FuncCallExprParams{}).Kind(); got != 0 || got.String() != "unknown" {
		t.Errorf("unset kind = %d %q, want 0 unknown", got, got.String())
	}
}

func TestFormatSetOpsIntersectAndExcept(t *testing.T) {
	t.Parallel()

	sel := func(name string) *ast.SelectQuery {
		col := ast.NewColumnRefExpr(ast.ColumnRefExprParams{Name: ast.NewQualifiedName(ast.Span{}, ast.NewIdent(name, false))})
		return ast.NewSelectQuery(ast.SelectQueryParams{Items: []ast.SelectItem{ast.NewSelectExpr(ast.SelectExprParams{Expr: col})}})
	}
	q1, q2 := sel("a"), sel("b")

	inter := ast.NewSetQuery(ast.SetQueryParams{Op: ast.SetIntersect, Quantifier: ast.SetQuantifierDistinct, Left: q1, Right: q2})
	exc := ast.NewSetQuery(ast.SetQueryParams{Op: ast.SetExcept, Quantifier: ast.SetQuantifierAll, Left: q1, Right: q2})

	if got, want := ast.Format(inter), "SELECT a INTERSECT DISTINCT SELECT b"; got != want {
		t.Fatalf("Format(inter) = %q, want %q", got, want)
	}
	if got, want := ast.Format(exc), "SELECT a EXCEPT ALL SELECT b"; got != want {
		t.Fatalf("Format(exc) = %q, want %q", got, want)
	}
}

func TestAstPackageHasZeroANTLRImports(t *testing.T) {
	t.Parallel()

	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	fset := token.NewFileSet()
	checked := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") {
			continue
		}
		checked++
		f, err := parser.ParseFile(fset, filepath.Clean(e.Name()), nil, parser.ImportsOnly)
		if err != nil {
			t.Fatalf("ParseFile(%s): %v", e.Name(), err)
		}
		for _, imp := range f.Imports {
			p := strings.Trim(imp.Path.Value, `"`)
			if strings.Contains(p, "antlr") {
				t.Fatalf("%s imports forbidden ANTLR package %q", e.Name(), p)
			}
		}
	}
	if checked == 0 {
		t.Fatal("no Go files checked in internal/relational/ast")
	}
}

// exportedFieldFreeTypes are the pure-value leaves allowed to expose fields:
// they hold only scalars and strings, so a copy can never alias tree storage.
var exportedFieldFreeTypes = map[string]bool{"Position": true, "Span": true, "Ident": true, "Token": true}

// TestNodeStructsAreImmutableByConstruction scans the package source and checks
// that every struct type (other than the pure-value leaves and the *Params
// input structs) has only unexported fields and is built by a New<T>
// constructor taking a <T>Params struct.
func TestNodeStructsAreImmutableByConstruction(t *testing.T) {
	t.Parallel()

	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	structs := map[string]*goast.StructType{}
	funcs := map[string]bool{}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, e.Name(), nil, 0)
		if err != nil {
			t.Fatalf("ParseFile(%s): %v", e.Name(), err)
		}
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *goast.FuncDecl:
				if d.Recv == nil {
					funcs[d.Name.Name] = true
				}
			case *goast.GenDecl:
				for _, spec := range d.Specs {
					if ts, ok := spec.(*goast.TypeSpec); ok {
						if st, ok := ts.Type.(*goast.StructType); ok {
							structs[ts.Name.Name] = st
						}
					}
				}
			}
		}
	}

	nodes := 0
	for name, st := range structs {
		if exportedFieldFreeTypes[name] {
			continue
		}
		if strings.HasSuffix(name, "Params") {
			if _, ok := structs[strings.TrimSuffix(name, "Params")]; !ok {
				t.Errorf("%s has no matching node type", name)
			}
			continue
		}
		nodes++
		for _, field := range st.Fields.List {
			for _, id := range field.Names {
				if unicode.IsUpper(rune(id.Name[0])) {
					t.Errorf("%s exposes field %s; node fields must be unexported", name, id.Name)
				}
			}
			if len(field.Names) == 0 {
				t.Errorf("%s embeds a type; node types must not embed", name)
			}
		}
		if !funcs["New"+name] {
			t.Errorf("%s has no New%s constructor", name, name)
		}
		// QualifiedName has the variadic NewQualifiedName(span, parts...) instead,
		// and the Tokens table (not a node) NewTokens(src, tokens).
		if _, ok := structs[name+"Params"]; !ok && name != "QualifiedName" && name != "Tokens" {
			t.Errorf("%s has no %sParams input struct", name, name)
		}
	}
	if nodes < 80 {
		t.Fatalf("checked only %d node types; the source scan is not seeing the package", nodes)
	}
}

func colRef(name string) *ast.ColumnRefExpr {
	return ast.NewColumnRefExpr(ast.ColumnRefExprParams{Name: ast.NewQualifiedName(ast.Span{}, ast.NewIdent(name, false))})
}

func TestConstructorsCopyInputsAndAccessorsReturnCopies(t *testing.T) {
	t.Parallel()

	elems := []ast.Expr{colRef("a"), colRef("b")}
	arr := ast.NewArrayConstructorExpr(ast.ArrayConstructorExprParams{Elements: elems})
	want := ast.Format(arr)
	if want != "[a, b]" {
		t.Fatalf("Format = %q", want)
	}

	elems[0] = colRef("x") // builder reuse must not reach the node
	got := arr.Elements()
	got[1] = colRef("y") // neither may a reader's slice
	_ = append(got[:0], colRef("z"))
	if after := ast.Format(arr); after != want {
		t.Fatalf("node changed through aliasing: %q, want %q", after, want)
	}

	rows := [][]ast.NamedExpr{{ast.NewNamedExpr(ast.NamedExprParams{Expr: colRef("a")})}}
	ins := ast.NewInsertStmt(ast.InsertStmtParams{Table: ast.NewQualifiedName(ast.Span{}, ast.NewIdent("t", false)), Values: rows})
	before := ast.Format(ins)
	rows[0][0] = ast.NewNamedExpr(ast.NamedExprParams{Expr: colRef("q")})
	ins.Values()[0][0] = ast.NewNamedExpr(ast.NamedExprParams{Expr: colRef("r")})
	if after := ast.Format(ins); after != before {
		t.Fatalf("nested slices aliased: %q, want %q", after, before)
	}

	name := ast.NewIdent("k", false)
	arg := ast.NewFuncArg(ast.FuncArgParams{Name: &name, Value: colRef("v")})
	name = ast.NewIdent("changed", false)
	if got, ok := arg.Name(); !ok || got.Name != "k" {
		t.Fatalf("FuncArg.Name() = %v, %v; want k, true", got, ok)
	}
	if _, ok := ast.NewFuncArg(ast.FuncArgParams{Value: colRef("v")}).Name(); ok {
		t.Fatal("unnamed FuncArg reports a name")
	}

	parts := []ast.Ident{ast.NewIdent("a", false), ast.NewIdent("b", false)}
	qn := ast.NewQualifiedName(ast.Span{}, parts...)
	parts[0] = ast.NewIdent("zz", false)
	qn.Parts()[1] = ast.NewIdent("yy", false)
	if qn.String() != "a.b" || qn.Len() != 2 || qn.Last().Name != "b" || qn.Part(0).Name != "a" {
		t.Fatalf("QualifiedName changed or misreports: %s", qn)
	}
	if !slices.Equal(qn.NormalizedParts(), []string{"A", "B"}) {
		t.Fatalf("NormalizedParts = %v", qn.NormalizedParts())
	}
}

func TestColumnTypeWithersReturnCopies(t *testing.T) {
	t.Parallel()

	base := ast.NewColumnType(ast.ColumnTypeParams{Kind: ast.TypeInteger})
	arr := base.WithArray(true)
	if base.Array() || !arr.Array() {
		t.Fatalf("WithArray mutated the receiver: base=%v copy=%v", base.Array(), arr.Array())
	}
	sp := ast.Span{Start: ast.Position{Offset: 1, Line: 1, Column: 1}, End: ast.Position{Offset: 2, Line: 1, Column: 2}}
	if !base.Pos().IsZero() || arr.WithSpan(sp).Pos() != sp {
		t.Fatal("WithSpan did not copy")
	}
	if got := ast.Format(arr); got != "INTEGER ARRAY" {
		t.Fatalf("Format = %q", got)
	}
}

func TestEqualDetectsStructuralDifferences(t *testing.T) {
	t.Parallel()

	lit := func(text string) *ast.LiteralExpr {
		return ast.NewLiteralExpr(ast.LiteralExprParams{Kind: ast.LitInt, NumText: text})
	}
	bin := func(op ast.BinaryOp, l, r ast.Expr) *ast.BinaryExpr {
		return ast.NewBinaryExpr(ast.BinaryExprParams{Op: op, Left: l, Right: r})
	}
	base := bin(ast.OpAdd, lit("1"), lit("2"))
	for name, other := range map[string]ast.Node{
		"operator":   bin(ast.OpSub, lit("1"), lit("2")),
		"left":       bin(ast.OpAdd, lit("9"), lit("2")),
		"right":      bin(ast.OpAdd, lit("1"), colRef("c")),
		"node kind":  lit("1"),
		"extra list": ast.NewArrayConstructorExpr(ast.ArrayConstructorExprParams{Elements: []ast.Expr{lit("1"), lit("2")}}),
	} {
		if ast.Equal(base, other) {
			t.Errorf("Equal(base, %s variant) = true", name)
		}
	}
	if !ast.Equal(base, bin(ast.OpAdd, lit("1"), lit("2"))) {
		t.Error("structurally identical trees are not Equal")
	}
	if ast.Equal(base, nil) || ast.Equal(nil, base) || !ast.Equal(nil, nil) {
		t.Error("nil handling in Equal is wrong")
	}
	two := ast.NewArrayConstructorExpr(ast.ArrayConstructorExprParams{Elements: []ast.Expr{lit("1")}})
	three := ast.NewArrayConstructorExpr(ast.ArrayConstructorExprParams{Elements: []ast.Expr{lit("1"), lit("2")}})
	if ast.Equal(two, three) {
		t.Error("slices of different length compare Equal")
	}
}

func TestFormatBinaryOperators(t *testing.T) {
	t.Parallel()

	want := map[ast.BinaryOp]string{
		ast.OpAdd: "+", ast.OpSub: "-", ast.OpMul: "*", ast.OpDiv: "/", ast.OpMod: "%",
		ast.OpIntDiv: "DIV", ast.OpModWord: "MOD", ast.OpEq: "=", ast.OpNeq: "<>",
		ast.OpLt: "<", ast.OpLte: "<=", ast.OpGt: ">", ast.OpGte: ">=",
		ast.OpIsDistinctFrom: "IS DISTINCT FROM", ast.OpIsNotDistinctFrom: "IS NOT DISTINCT FROM",
		ast.OpAnd: "AND", ast.OpOr: "OR", ast.OpXor: "XOR", ast.OpBitAnd: "&", ast.OpBitOr: "|",
		ast.OpBitXor: "^", ast.OpShiftLeft: "<<", ast.OpShiftRight: ">>",
	}
	for op, sym := range want {
		got := ast.Format(ast.NewBinaryExpr(ast.BinaryExprParams{Op: op, Left: colRef("a"), Right: colRef("b")}))
		if exp := "a " + sym + " b"; got != exp {
			t.Errorf("op %d: Format = %q, want %q", op, got, exp)
		}
	}
}
