package parse_test

import (
	"fmt"
	"os"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/ast/parse"
)

// inspectCorpus is every statement the AST accepts: the targeted shapes, the
// vendored yamsql corpus and the committed repository sample.
func inspectCorpus(t *testing.T) []ast.Statement {
	t.Helper()
	sqls := slices.Clone(targetedSQL)
	for _, s := range loadCorpus(t) {
		sqls = append(sqls, s.sql)
	}
	for _, chunk := range strings.Split(readRepoCorpus(t), "\n----8<----\n") {
		if chunk = strings.TrimSpace(chunk); chunk != "" {
			sqls = append(sqls, chunk)
		}
	}
	var out []ast.Statement
	for _, sql := range sqls {
		if st, err := parse.ParseSQL(sql); err == nil {
			out = append(out, st)
		}
	}
	return out
}

func readRepoCorpus(t *testing.T) string {
	t.Helper()
	data, err := os.ReadFile("testdata/repo_sql_corpus.txt")
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// nodeKey names a node by dynamic type and span. Value-typed nodes have no
// identity, so the key is also what the two walks are compared by.
func nodeKey(n positioned) string {
	sp := n.Pos()
	return fmt.Sprintf("%s@%d-%d", kindName(n), sp.Start.Offset, sp.End.Offset)
}

// isAbsent reports a zero value of a value-typed node: an unset optional
// QualifiedName or ColumnType, which the reflection walker still reports.
func isAbsent(n positioned) bool {
	v := reflect.ValueOf(n)
	return v.Kind() == reflect.Struct && v.IsZero()
}

func multiset(keys []string) string {
	sort.Strings(keys)
	return strings.Join(keys, "\n")
}

// TestInspectVisitsTheReflectionWalkersNodeSet checks, over the whole parse
// corpus, that ast.Inspect reaches exactly the nodes the reflection walker
// finds through the exported accessors (minus absent optional values), and
// that ast.Children agrees with Inspect.
func TestInspectVisitsTheReflectionWalkersNodeSet(t *testing.T) {
	t.Parallel()
	stmts := inspectCorpus(t)
	if len(stmts) < 2500 {
		t.Fatalf("only %d statements; the corpus population is too small", len(stmts))
	}
	total, kinds := 0, map[string]bool{}
	for _, st := range stmts {
		var want, got, viaChildren []string
		walk(st, func(_, n positioned) {
			if !isAbsent(n) {
				want = append(want, nodeKey(n))
			}
		})
		ast.Inspect(st, func(n ast.Node) bool {
			got = append(got, nodeKey(n))
			kinds[kindName(n)] = true
			return true
		})
		var rec func(n ast.Node)
		rec = func(n ast.Node) {
			viaChildren = append(viaChildren, nodeKey(n))
			for _, c := range ast.Children(n) {
				rec(c)
			}
		}
		rec(st)
		if !slices.Equal(got, viaChildren) {
			t.Fatalf("Children recursion differs from Inspect for %s", ast.Format(st))
		}
		total += len(got)
		if w, g := multiset(want), multiset(got); w != g {
			wantSet, gotSet := map[string]bool{}, map[string]bool{}
			for _, k := range want {
				wantSet[k] = true
			}
			for _, k := range got {
				gotSet[k] = true
			}
			var missing, extra []string
			for k := range wantSet {
				if !gotSet[k] {
					missing = append(missing, k)
				}
			}
			for k := range gotSet {
				if !wantSet[k] {
					extra = append(extra, k)
				}
			}
			t.Fatalf("node sets differ for %s\n  reflection walker only: %v\n  Inspect only: %v\n  counts: reflection %d, Inspect %d",
				ast.Format(st), missing, extra, len(want), len(got))
		}
	}
	t.Logf("%d statements, %d nodes, %d distinct node kinds visited", len(stmts), total, len(kinds))
	if total < 50000 || len(kinds) < 60 {
		t.Fatalf("only %d nodes of %d kinds; the walk is not reaching the tree", total, len(kinds))
	}
}

// TestInspectOrderIsSourceOrder checks that spans start in non-decreasing
// order along the visit, and that of two nodes starting together the one that
// contains the other comes first.
func TestInspectOrderIsSourceOrder(t *testing.T) {
	t.Parallel()
	nodes := 0
	for _, st := range inspectCorpus(t) {
		var prev ast.Node
		var stack []ast.Node
		var rec func(n ast.Node)
		rec = func(n ast.Node) {
			stack = append(stack, n)
			defer func() { stack = stack[:len(stack)-1] }()
			if sp := n.Pos(); !sp.IsZero() {
				nodes++
				if prev != nil {
					ps := prev.Pos()
					if sp.Start.Offset < ps.Start.Offset {
						t.Fatalf("%T@%v is visited after %T@%v in %s", n, sp, prev, ps, ast.Format(st))
					}
					if sp.Start.Offset == ps.Start.Offset && sp.End.Offset > ps.End.Offset && !slices.Contains(stack, prev) {
						t.Fatalf("%T@%v starts with %T@%v and contains it but comes after it, not as its parent, in %s", n, sp, prev, ps, ast.Format(st))
					}
				}
				prev = n
			}
			for _, c := range ast.Children(n) {
				if c == nil {
					t.Fatalf("%T has a nil child in %s", n, ast.Format(st))
				}
				rec(c)
			}
		}
		rec(st)
	}
	if nodes < 50000 {
		t.Fatalf("only %d nodes checked", nodes)
	}
}
