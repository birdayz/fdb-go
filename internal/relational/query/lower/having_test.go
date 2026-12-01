package lower

import (
	"errors"
	"testing"

	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/ast/parse"
	"fdb.dev/internal/relational/query/binder"
	"fdb.dev/internal/relational/query/expr"
)

// havingOf is the HAVING and QUALIFY of sql as the planner hands them over: a site
// each, and the nodes the binder read off the block. A clause the block lacks has
// no expression.
func havingOf(t *testing.T, sql string) (having, qualify Key) {
	t.Helper()
	stmt, err := parse.ParseSQL(sql)
	if err != nil {
		t.Fatalf("parse %q: %v", sql, err)
	}
	sel, ok := stmt.(*ast.SelectStmt)
	if !ok {
		t.Fatalf("%q is a %T, want a SELECT", sql, stmt)
	}
	q, ok := sel.Query().(*ast.SelectQuery)
	if !ok {
		t.Fatalf("%q is a %T, want a SELECT block", sql, sel.Query())
	}
	b := binder.Bind(q)
	return Key{Site: "having", Expr: b.Having}, Key{Site: "qualify", Expr: b.Qualify}
}

// predicateWalker is a Walker whose predicates are told apart by the clause they
// came from; failures[site] is the error of the walk at that site.
type predicateWalker struct {
	recorder
	sites    []any
	lastR    *expr.Resolver
	preds    map[any]predicates.QueryPredicate
	failures map[any]error
}

func newPredicateWalker() *predicateWalker {
	return &predicateWalker{
		preds: map[any]predicates.QueryPredicate{
			"having":  predicates.NewConstantPredicate(predicates.TriTrue),
			"qualify": predicates.NewConstantPredicate(predicates.TriFalse),
		},
		failures: map[any]error{},
	}
}

func (w *predicateWalker) Predicate(r *expr.Resolver, site any, e ast.Expr) (predicates.QueryPredicate, error) {
	w.lastR = r
	w.sites = append(w.sites, site)
	if err := w.failures[site]; err != nil {
		return nil, err
	}
	return w.preds[site], nil
}

var _ Walker = (*predicateWalker)(nil)

// HAVING is walked, then the QUALIFY that follows the aggregate, with the
// resolver and the site each was handed, and the two are conjoined in that order.
func TestHavingWalksHavingThenQualify(t *testing.T) {
	t.Parallel()
	having, qualify := havingOf(t, "SELECT x FROM a GROUP BY x HAVING SUM(y) > 1 QUALIFY x > 2")
	if having.Expr == nil || qualify.Expr == nil {
		t.Fatal("the block has no HAVING and QUALIFY")
	}
	r := new(expr.Resolver)
	w := newPredicateWalker()
	pred, exists, err := Having(w, r, having, qualify, true)
	if err != nil || exists != nil {
		t.Fatalf("got exists %v and error %v", exists, err)
	}
	if len(w.sites) != 2 || w.sites[0] != "having" || w.sites[1] != "qualify" || w.lastR != r {
		t.Errorf("walked %v with resolver %p, want HAVING then QUALIFY with %p", w.sites, w.lastR, r)
	}
	and, ok := pred.(*predicates.AndPredicate)
	if !ok || len(and.SubPredicates) != 2 || and.SubPredicates[0] != w.preds["having"] || and.SubPredicates[1] != w.preds["qualify"] {
		t.Errorf("the condition is %v, want HAVING and QUALIFY, in that order", pred)
	}
}

// A block with no QUALIFY after its aggregate has the HAVING's predicate itself.
func TestHavingWithoutQualifyIsTheHavingPredicate(t *testing.T) {
	t.Parallel()
	having, qualify := havingOf(t, "SELECT x FROM a GROUP BY x HAVING SUM(y) > 1")
	if qualify.Expr != nil {
		t.Fatal("the block has a QUALIFY")
	}
	w := newPredicateWalker()
	pred, exists, err := Having(w, nil, having, qualify, true)
	if err != nil || exists != nil || pred != w.preds["having"] || len(w.sites) != 1 {
		t.Errorf("got %v, exists %v, error %v after walking %v", pred, exists, err, w.sites)
	}
}

// An EXISTS at the HAVING's own level is handed back once the HAVING has resolved,
// and the QUALIFY is not walked; a HAVING that fails to resolve is that error, not
// the EXISTS; and a scalar subquery's or an IN's EXISTS is no EXISTS of the HAVING's.
func TestHavingRejectsAnExistsOnceItResolves(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, sql string
		fail      bool
		reject    bool
		wantEx    bool
		wantWalks int
	}{
		{"an EXISTS", "SELECT x FROM a GROUP BY x HAVING EXISTS (SELECT 1 FROM b) QUALIFY x > 2", false, true, true, 1},
		{"a conjunct that is an EXISTS", "SELECT x FROM a GROUP BY x HAVING x > 1 AND EXISTS (SELECT 1 FROM b)", false, true, true, 1},
		{"a NOT EXISTS", "SELECT x FROM a GROUP BY x HAVING NOT EXISTS (SELECT 1 FROM b)", false, true, true, 1},
		{"an EXISTS that does not resolve", "SELECT x FROM a GROUP BY x HAVING EXISTS (SELECT 1 FROM b) QUALIFY x > 2", true, true, false, 1},
		{"an EXISTS of a QUALIFY read as HAVING", "SELECT x FROM a GROUP BY x QUALIFY EXISTS (SELECT 1 FROM b)", false, false, false, 1},
		{"an EXISTS in a scalar subquery", "SELECT x FROM a GROUP BY x HAVING SUM(y) > (SELECT MAX(z) FROM b WHERE EXISTS (SELECT 1 FROM c))", false, true, false, 1},
		{"no EXISTS", "SELECT x FROM a GROUP BY x HAVING x > 1 QUALIFY x > 2", false, true, false, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			having, qualify := havingOf(t, tc.sql)
			if having.Expr == nil {
				// a lone QUALIFY is the planner's HAVING
				having, qualify = qualify, Key{}
			}
			walkFailed := errors.New("the walk failed")
			w := newPredicateWalker()
			if tc.fail {
				w.failures["having"] = walkFailed
			}
			pred, exists, err := Having(w, nil, having, qualify, tc.reject)
			if tc.fail {
				if !errors.Is(err, walkFailed) || pred != nil || exists != nil {
					t.Errorf("got %v, exists %v, error %v, want the walk's error alone", pred, exists, err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if (exists != nil) != tc.wantEx || (exists != nil && exists != having.Expr) {
				t.Errorf("exists is %v, want the HAVING's own: %v", exists, tc.wantEx)
			}
			if exists != nil && pred != nil {
				t.Errorf("a predicate %v came back with the EXISTS", pred)
			}
			if len(w.sites) != tc.wantWalks {
				t.Errorf("walked %v, want %d walks", w.sites, tc.wantWalks)
			}
		})
	}
}

// The QUALIFY's failure is the error returned, with no predicate; the first error
// ends the walk.
func TestHavingStopsAtTheFirstError(t *testing.T) {
	t.Parallel()
	having, qualify := havingOf(t, "SELECT x FROM a GROUP BY x HAVING x > 1 QUALIFY x > 2")
	first, second := errors.New("the HAVING failed"), errors.New("the QUALIFY failed")
	for _, tc := range []struct {
		name  string
		fails map[any]error
		want  error
		walks int
	}{
		{"the HAVING fails", map[any]error{"having": first, "qualify": second}, first, 1},
		{"the QUALIFY fails", map[any]error{"qualify": second}, second, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			w := newPredicateWalker()
			w.failures = tc.fails
			pred, exists, err := Having(w, nil, having, qualify, true)
			if !errors.Is(err, tc.want) || pred != nil || exists != nil || len(w.sites) != tc.walks {
				t.Errorf("got %v, exists %v, error %v after %d walks, want %v after %d", pred, exists, err, len(w.sites), tc.want, tc.walks)
			}
		})
	}
}
