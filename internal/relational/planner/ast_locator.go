package planner

import (
	"slices"
	"sync"
	"unicode/utf8"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/ast"
	"fdb.dev/internal/relational/ast/parse"
	"fdb.dev/internal/relational/parser"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
)

// The locator is the planner's transitional bridge from the ANTLR parse tree it
// still walks to the AST the expression walker walks. It maps an expression
// context to the AST expression of the same text, and an AST query back to its
// ANTLR query context for the subquery handoff. It carries no semantics: a
// context and a node are the same thing when they span the same text, and a
// context with no node is an error (errNoAST). It dies when the
// planner skeleton moves onto the AST (P3F.5-P3F.8), each clause taking its
// locator uses with it.

// cpSpan is a half-open range of code points of a text, the unit ANTLR token
// indexes are measured in; AST spans are bytes.
type cpSpan struct{ start, end int }

type astKind uint8

const (
	astStatement  astKind = iota + 1 // a tree of parser.Parse
	astExpression                    // a tree of parser.ParseExpression
	astQuery                         // a tree of parser.ParseView
)

// astDoc is the AST of one text and what is read off it. It is a pure function
// of its kind and text, built on first use, immutable afterwards and shared by
// every parse tree of the text.
type astDoc struct {
	kind astKind
	text string

	once sync.Once
	root ast.Node // nil when the AST has no rendering of the text; err says why
	err  error

	tokOnce sync.Once
	tokens  *ast.Tokens

	idxOnce sync.Once
	// The outermost node of each kind per span: ast.Inspect visits parents first.
	exprs     map[cpSpan]ast.Expr
	queries   map[cpSpan]ast.QueryExpr
	stmts     map[cpSpan]ast.Statement
	tables    map[cpSpan]ast.TableExpr
	queryKeys map[ast.QueryExpr]cpSpan
}

func (d *astDoc) load() ast.Node {
	d.once.Do(func() {
		switch d.kind {
		case astStatement:
			d.root, d.err = nodeOf(parse.ParseSQL(d.text))
		case astExpression:
			d.root, d.err = nodeOf(parse.ParseExpression(d.text))
		case astQuery:
			d.root, d.err = nodeOf(parse.ParseQuery(d.text))
		}
	})
	return d.root
}

func nodeOf[T ast.Node](n T, err error) (ast.Node, error) {
	if err != nil {
		return nil, err
	}
	return n, nil
}

// tokensOf is the token table of the text, nil when it does not lex.
func (d *astDoc) tokensOf() *ast.Tokens {
	d.tokOnce.Do(func() { d.tokens, _ = parse.Tokenize(d.text) })
	return d.tokens
}

type astDocKey struct {
	kind astKind
	text string
}

// astDocs shares the documents of short texts, so that a text parsed again (by
// another connection, or a synthesized fragment planned again) is not lowered
// again.
var astDocs struct {
	sync.Mutex
	m     map[astDocKey]*astDoc
	order []astDocKey
}

const astDocEntries = 128

func docFor(kind astKind, text string) *astDoc {
	if len(text) > parseCacheMaxText {
		return &astDoc{kind: kind, text: text}
	}
	key := astDocKey{kind, text}
	astDocs.Lock()
	defer astDocs.Unlock()
	if d, ok := astDocs.m[key]; ok {
		return d
	}
	if astDocs.m == nil {
		astDocs.m = make(map[astDocKey]*astDoc)
	}
	if len(astDocs.order) >= astDocEntries {
		delete(astDocs.m, astDocs.order[0])
		astDocs.order = astDocs.order[1:]
	}
	d := &astDoc{kind: kind, text: text}
	astDocs.m[key] = d
	astDocs.order = append(astDocs.order, key)
	return d
}

// index fills the span maps. AST spans are bytes and ANTLR's are code points, so
// the offsets that occur are sorted and converted in one forward pass over the
// text (a monotone cursor), and pure ASCII text, where they coincide, is not
// converted at all.
func (d *astDoc) index() {
	d.idxOnce.Do(func() {
		root := d.load()
		d.exprs, d.queries = map[cpSpan]ast.Expr{}, map[cpSpan]ast.QueryExpr{}
		d.stmts, d.queryKeys = map[cpSpan]ast.Statement{}, map[ast.QueryExpr]cpSpan{}
		d.tables = map[cpSpan]ast.TableExpr{}
		if root == nil {
			return
		}
		var nodes []ast.Node
		var offsets []int
		ast.Inspect(root, func(n ast.Node) bool {
			if sp := n.Pos(); !sp.IsZero() {
				switch n.(type) {
				case ast.Expr, ast.QueryExpr, ast.Statement, ast.TableExpr:
					nodes = append(nodes, n)
					offsets = append(offsets, sp.Start.Offset, sp.End.Offset)
				}
			}
			return true
		})
		cp := d.cpOf(offsets)
		for _, n := range nodes {
			sp := n.Pos()
			k := cpSpan{cp(sp.Start.Offset), cp(sp.End.Offset)}
			switch x := n.(type) {
			case ast.Expr:
				if _, dup := d.exprs[k]; !dup {
					d.exprs[k] = x
				}
			case ast.QueryExpr:
				if _, dup := d.queries[k]; !dup {
					d.queries[k] = x
				}
				d.queryKeys[x] = k
			case ast.Statement:
				if _, dup := d.stmts[k]; !dup {
					d.stmts[k] = x
				}
			case ast.TableExpr:
				if _, dup := d.tables[k]; !dup {
					d.tables[k] = x
				}
			}
		}
	})
}

// cpOf returns the byte offset to code point index conversion for the given
// offsets of the text.
func (d *astDoc) cpOf(offsets []int) func(int) int {
	if utf8.RuneCountInString(d.text) == len(d.text) {
		return func(off int) int { return off }
	}
	slices.Sort(offsets)
	offsets = slices.Compact(offsets)
	cps := make([]int, len(offsets))
	next, cp := 0, 0
	for byteOff := range d.text {
		for next < len(offsets) && offsets[next] <= byteOff {
			cps[next] = cp
			next++
		}
		cp++
	}
	for ; next < len(offsets); next++ {
		cps[next] = cp
	}
	return func(off int) int {
		i, _ := slices.BinarySearch(offsets, off)
		return cps[i]
	}
}

// astState is what the planner holds for one parse tree: its document, the
// tree, and the statement's bindings tables in force. It lives on the tree's
// input stream (parser.Attach), so a cached tree keeps it.
type astState struct {
	top antlr.ParserRuleContext
	doc *astDoc

	qOnce      sync.Once
	ctxQueries map[cpSpan]antlrgen.IQueryContext

	mu     sync.Mutex
	tables []*expr.Bindings // in force, innermost last
	// offsets converts token positions to the byte offsets the tables are keyed
	// by; it keeps a cursor, so it is used under mu.
	offsets siteOffsets
}

// attachStatementAST gives the tree of sql, which parseStatement has just
// parsed, its state, so that the document is looked up by the text it already
// has. The AST is built when a walk first needs it.
func attachStatementAST(root antlrgen.IRootContext, sql string) {
	if tok := root.GetStart(); tok != nil && tok.GetInputStream() != nil {
		parser.Attach(tok.GetInputStream(), &astState{top: root, doc: docFor(astStatement, sql)})
	}
}

// astStateOf returns the state of the tree ctx is in, creating it for a tree
// nobody attached one to (a fragment, or a tree parsed outside the parse cache).
// It is nil for a context without tokens or for a tree of no kind the AST
// parses.
func astStateOf(ctx antlr.ParserRuleContext) *astState {
	start := ctx.GetStart()
	if start == nil || start.GetInputStream() == nil {
		return nil
	}
	in := start.GetInputStream()
	if s, ok := parser.Attachment(in).(*astState); ok {
		return s
	}
	var top antlr.Tree = ctx
	for p := top.GetParent(); p != nil; p = top.GetParent() {
		top = p
	}
	topCtx, ok := top.(antlr.ParserRuleContext)
	if !ok {
		return nil
	}
	var kind astKind
	switch top.(type) {
	case antlrgen.IRootContext:
		kind = astStatement
	case antlrgen.IExpressionContext:
		kind = astExpression
	case antlrgen.IQueryContext:
		kind = astQuery
	default:
		return nil
	}
	// The stream keeps the original case; the lexer folds case on lookahead only.
	s := &astState{top: topCtx, doc: docFor(kind, in.GetText(0, in.Size()-1))}
	if got, ok := parser.Attach(in, s).(*astState); ok {
		return got
	}
	return s
}

// astStateOfTree is astStateOf for a tree the planner holds as antlr.Tree.
func astStateOfTree(tree antlr.Tree) *astState {
	if ctx, ok := tree.(antlr.ParserRuleContext); ok {
		return astStateOf(ctx)
	}
	return nil
}

func spanOfCtx(ctx antlr.ParserRuleContext) (cpSpan, bool) {
	start, stop := ctx.GetStart(), ctx.GetStop()
	if start == nil || stop == nil || start.GetStart() < 0 || stop.GetStop() < start.GetStart() {
		return cpSpan{}, false
	}
	return cpSpan{start.GetStart(), stop.GetStop() + 1}, true
}

// exprOf is the outermost AST expression spanning ctx, nil when there is none.
func (s *astState) exprOf(ctx antlr.ParserRuleContext) ast.Expr {
	s.doc.index()
	if k, ok := spanOfCtx(ctx); ok {
		return s.doc.exprs[k]
	}
	return nil
}

// tableOf is the outermost AST FROM source spanning ctx, nil when there is none.
func (s *astState) tableOf(ctx antlr.ParserRuleContext) ast.TableExpr {
	s.doc.index()
	if k, ok := spanOfCtx(ctx); ok {
		return s.doc.tables[k]
	}
	return nil
}

// nodeOf is the AST node of the context of a guard's input: an expression, a
// query or a DML statement.
func (s *astState) nodeOf(tree antlr.Tree) ast.Node {
	ctx, ok := tree.(antlr.ParserRuleContext)
	if !ok {
		return nil
	}
	s.doc.index()
	k, ok := spanOfCtx(ctx)
	if !ok {
		return nil
	}
	switch tree.(type) {
	case antlrgen.IExpressionContext, *antlrgen.AggregateWindowedFunctionContext:
		if e, ok := s.doc.exprs[k]; ok {
			return e
		}
	case antlrgen.IQueryContext:
		if q, ok := s.doc.queries[k]; ok {
			return q
		}
	case antlrgen.IDmlStatementContext, antlrgen.IInsertStatementContext:
		if st, ok := s.doc.stmts[k]; ok {
			return st
		}
	}
	return nil
}

// queryCtx is the ANTLR query context of an AST query of the tree, for the
// subquery planner, which still plans parse trees.
func (s *astState) queryCtx(q ast.QueryExpr) (antlrgen.IQueryContext, bool) {
	s.doc.index()
	k, ok := s.doc.queryKeys[q]
	if !ok {
		return nil, false
	}
	s.qOnce.Do(func() {
		s.ctxQueries = map[cpSpan]antlrgen.IQueryContext{}
		var visit func(antlr.Tree)
		visit = func(t antlr.Tree) {
			if qc, ok := t.(antlrgen.IQueryContext); ok {
				if k, ok := spanOfCtx(qc); ok {
					if _, dup := s.ctxQueries[k]; !dup {
						s.ctxQueries[k] = qc
					}
				}
			}
			for i := range t.GetChildCount() {
				visit(t.GetChild(i))
			}
		}
		visit(s.top)
	})
	qc, ok := s.ctxQueries[k]
	return qc, ok
}

// use puts t in force, the innermost table of the statement, until the returned
// function takes it out; releases need not come in the order of the uses.
func (s *astState) use(t *expr.Bindings) (release func()) {
	if t == nil {
		return func() {}
	}
	s.mu.Lock()
	s.tables = append(s.tables, t)
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if i := slices.Index(s.tables, t); i >= 0 {
			s.tables = slices.Delete(s.tables, i, i+1)
		}
	}
}

// table is the bindings table in force, nil when there is none.
func (s *astState) table() *expr.Bindings {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n := len(s.tables); n > 0 {
		return s.tables[n-1]
	}
	return nil
}

// useTable puts t in force for the statement tree is in; the release is a no-op
// for a nil table and for a tree with no state.
func useTable(tree antlr.Tree, t *expr.Bindings) (release func()) {
	if t == nil {
		return func() {}
	}
	if s := astStateOfTree(tree); s != nil {
		return s.use(t)
	}
	return func() {}
}

// boundValueOf returns the value bound at tok, a token of the tree the statement
// binds: the innermost table in force finds it by the token's byte offset.
func boundValueOf(tree antlr.Tree, tok antlr.Token) (values.Value, bool) {
	s := astStateOfTree(tree)
	if s == nil {
		// A tree with no state cannot be bound to anything: reported, and read as
		// unbound as before.
		expr.ReportUnlocated(expr.WalkKindBinding, tree)
		return nil, false
	}
	t := s.table()
	if t == nil {
		return nil, false
	}
	s.mu.Lock()
	off := s.offsets.of(tok)
	s.mu.Unlock()
	if off < 0 {
		return nil, false
	}
	return t.BoundValue(int(off))
}

// tableInForce is the innermost bindings table in force for the statement tree
// is in, nil when there is none.
func tableInForce(tree antlr.Tree) *expr.Bindings {
	if s := astStateOfTree(tree); s != nil {
		return s.table()
	}
	return nil
}
