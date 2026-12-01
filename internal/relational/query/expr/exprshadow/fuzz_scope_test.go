package exprshadow

import (
	"github.com/antlr4-go/antlr/v4"

	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/semantic"
)

// scopeOf is the scope an expression of a parsed statement is walked in: the
// tables of the FROM clause of each SELECT block around it, innermost last, as
// the planner nests them for a correlated subquery. A table the schema does not
// declare adds no source, so a column of it fails to resolve on both walkers.
// An expression outside any SELECT block (DML, a function body) reads the first
// table its statement names.
func (s *fuzzSchema) scopeOf(ctx antlr.Tree) *semantic.Scope {
	var blocks []*antlrgen.SimpleTableContext
	var top antlr.Tree = ctx
	for p := ctx.GetParent(); p != nil; p = p.GetParent() {
		top = p
		if st, ok := p.(*antlrgen.SimpleTableContext); ok {
			blocks = append([]*antlrgen.SimpleTableContext{st}, blocks...)
		}
	}
	var scope *semantic.Scope
	for _, st := range blocks {
		scope = semantic.NewScope(scope)
		var atoms []*antlrgen.AtomTableItemContext
		if from := st.FromClause(); from != nil {
			collectAtoms(from, &atoms)
		}
		for _, a := range atoms {
			s.addAtom(scope, a)
		}
	}
	if scope == nil {
		scope = semantic.NewScope(nil)
		if name := firstTableName(top); name != nil {
			if tbl, err := s.resolveTable(name.FullId()); err == nil {
				id := tbl.Name().LeafIdentifier()
				_ = scope.AddSource(semantic.ScopeSource{Table: tbl, Alias: id, CorrelationName: id.Name()})
			}
		}
	}
	return scope
}

// resolveTable looks up the table a FROM item names.
func (s *fuzzSchema) resolveTable(id antlrgen.IFullIdContext) (semantic.Table, error) {
	var raws []string
	for _, u := range id.AllUid() {
		raws = append(raws, u.GetText())
	}
	return s.analyzer.ResolveTable(semantic.FromSegments(raws, false))
}

func (s *fuzzSchema) addAtom(scope *semantic.Scope, a *antlrgen.AtomTableItemContext) {
	name := a.TableName()
	if name == nil {
		return
	}
	tbl, err := s.resolveTable(name.FullId())
	if err != nil {
		return
	}
	alias := tbl.Name().LeafIdentifier()
	if a.GetAlias() != nil {
		alias = semantic.FromUidContext(a.GetAlias(), false)
	}
	_ = scope.AddSource(semantic.ScopeSource{Table: tbl, Alias: alias, CorrelationName: alias.Name()})
}

// collectAtoms gathers the table references of a FROM clause, joins included,
// without entering a subquery or an expression.
func collectAtoms(n antlr.Tree, out *[]*antlrgen.AtomTableItemContext) {
	switch n.(type) {
	case antlrgen.IQueryContext, antlrgen.IExpressionContext:
		return
	case *antlrgen.AtomTableItemContext:
		*out = append(*out, n.(*antlrgen.AtomTableItemContext))
		return
	}
	for i := range n.GetChildCount() {
		collectAtoms(n.GetChild(i), out)
	}
}

func firstTableName(n antlr.Tree) *antlrgen.TableNameContext {
	if t, ok := n.(*antlrgen.TableNameContext); ok {
		return t
	}
	for i := range n.GetChildCount() {
		if t := firstTableName(n.GetChild(i)); t != nil {
			return t
		}
	}
	return nil
}
