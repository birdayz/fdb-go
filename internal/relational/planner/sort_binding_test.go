package planner

import "testing"

// The qualifier a build removed from a name is a leading one, of the derived table for
// every name, and of the single source's alias for an aggregate's names only.
func TestSortStrip(t *testing.T) {
	t.Parallel()
	both := sortStrip{derived: "D.", alias: "W."}
	for _, tc := range []struct {
		name      string
		p         sortStrip
		text      string
		withAlias bool
		want      string
	}{
		{"the derived qualifier", both, "d.f", false, "f"},
		{"the derived qualifier, upper case", both, "D.F", true, "F"},
		{"the alias qualifier of an aggregate's name", both, "w.f", true, "f"},
		{"the alias qualifier is not removed from a sort key", both, "w.f", false, "w.f"},
		{"no qualifier", both, "f", true, "f"},
		{"another qualifier", both, "x.f", true, "x.f"},
		{"a qualifier that is not leading", both, "f + d.f", true, "f + d.f"},
		{"the derived qualifier of an expression's text", both, "d.f + 1", false, "f + 1"},
		{"no strip", sortStrip{}, "d.f", true, "d.f"},
	} {
		if got := tc.p.strip(tc.text, tc.withAlias); got != tc.want {
			t.Errorf("%s: strip(%q, %v) = %q, want %q", tc.name, tc.text, tc.withAlias, got, tc.want)
		}
	}
}

// A key names the first slot that has its name, and otherwise the first that has its
// expression; it names the last group key of its identity that has a value.
func TestSortScopeLookup(t *testing.T) {
	t.Parallel()
	id := sortIdentityOf
	sc := &sortScope{
		slots: []sortSlot{
			{expression: id("F + 1"), has: true},
			{name: id("X"), hasName: true, expression: id("F + 1"), has: true},
			{name: id("F + 1"), hasName: true, expression: id("G"), has: true},
			{},
		},
		groups: []sortIdentity{id("F"), id("G"), id("F"), id("F")},
		hasKey: []bool{true, true, true, false},
	}
	for _, tc := range []struct {
		name string
		key  string
		slot int
		ok   bool
		expr int // the first slot of the expression, -1 when none
		last int
		grp  bool
	}{
		{"the name of a slot comes before the expression of an earlier one", "f+1", 2, true, 0, 0, false},
		{"a respelling folds", "F  +  1", 2, true, 0, 0, false},
		{"an expression", "g", 2, true, 2, 1, true},
		{"an alias is a name, not an expression", "x", 1, true, -1, 0, false},
		{"a key that names nothing", "h", 0, false, -1, 0, false},
		{"the last group key with a value", "f", 0, false, -1, 2, true},
		{"a literal's case is data", "'a'", 0, false, -1, 0, false},
	} {
		gotSlot, gotOK := sc.slotOf(id(tc.key))
		if gotSlot != tc.slot || gotOK != tc.ok {
			t.Errorf("%s: slotOf(%q) = %d, %v, want %d, %v", tc.name, tc.key, gotSlot, gotOK, tc.slot, tc.ok)
		}
		if gotExpr, ok := sc.expressionSlot(id(tc.key)); ok != (tc.expr >= 0) || (ok && gotExpr != tc.expr) {
			t.Errorf("%s: expressionSlot(%q) = %d, %v, want %d", tc.name, tc.key, gotExpr, ok, tc.expr)
		}
		gotGroup, ok := sc.groupOf(id(tc.key))
		if ok != tc.grp || (ok && gotGroup != tc.last) {
			t.Errorf("%s: groupOf(%q) = %d, %v, want %d, %v", tc.name, tc.key, gotGroup, ok, tc.last, tc.grp)
		}
	}
	if _, ok := sc.slotOf(id("'a'")); ok {
		t.Error("an empty slot was named")
	}
	if id("s = 'pq'") == id("s = 'PQ'") {
		t.Error("two string literals of different case have one identity")
	}
	if id("f > ?") != id("f  >  ?") || id("f > ?p") != id("f > ?P") {
		t.Error("a spacing or a parameter name's case is part of the identity")
	}
}
