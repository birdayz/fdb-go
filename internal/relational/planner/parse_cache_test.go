package planner

// Regression tests for the parse cache (parse_cache.go): a repeated statement
// reuses its parse tree and its compiled binding program, and parameters and
// literals bound to that tree for one statement never leak into the next.

import (
	"context"
	"database/sql/driver"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/pb/demopb"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	relexec "fdb.dev/internal/relational/executor"
	"fdb.dev/internal/relational/parser"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/relational/session"
	"fdb.dev/internal/unicode15"
	"fdb.dev/pkg/recordlayer"
)

func TestParseCacheReusesTreeAndBindingProgram(t *testing.T) {
	t.Parallel()
	var c ParseCache
	const byID = "SELECT v FROM t WHERE id = ?"
	first, err := c.parseStatement(byID)
	if err != nil {
		t.Fatal(err)
	}
	if cached, ok := c.trees[byID]; !ok || cached != first {
		t.Fatalf("a parsed statement was not cached")
	}
	again, err := c.parseStatement(byID)
	if err != nil || again != first {
		t.Fatalf("a cached statement was parsed again (%v)", err)
	}
	// The statement's binding walk is compiled once and reused.
	bind := func() {
		_, release, err := normalizeQueryBindingsWith(first.root, nil, &first.programs, nil)
		if err != nil {
			t.Fatal(err)
		}
		release()
	}
	bind()
	if len(first.programs.m) != 1 {
		t.Fatalf("statement keeps %d binding programs, want 1", len(first.programs.m))
	}
	var program *bindingProgram
	for _, p := range first.programs.m {
		program = p
	}
	bind()
	for _, p := range first.programs.m {
		if p != program {
			t.Fatal("a repeated statement compiled its binding walk again")
		}
	}
}

// A statement planned through the connection (Generator.Plan) is parsed into
// the connection's parse cache, and its binding walk is compiled once into the
// cached statement's programs: a repeated statement with other arguments binds
// through the same program, and a literal-only variant is a separate entry.
func TestPlanFillsTheConnectionsParseCacheAndReusesBindingPrograms(t *testing.T) {
	t.Parallel()
	tmpl, err := buildSchemaTemplateFromDDL(ordersSchema)
	if err != nil {
		t.Fatalf("schema DDL: %v", err)
	}
	conn := &stubConn{
		sess:                     &session.Session{Schema: "s"},
		md:                       tmpl.Underlying(),
		offlineAllIndexes:        true, // plan for real without a database
		planCache:                NewPlanCache(256),
		slowQueryThresholdMicros: defaultSlowQueryThresholdMicros(),
	}
	g := newStubGenerator(conn)
	ctx := context.Background()
	plan := func(sql string, args ...any) {
		t.Helper()
		named := make([]driver.NamedValue, len(args))
		for i, a := range args {
			named[i] = driver.NamedValue{Ordinal: i + 1, Value: a}
		}
		g.SetArgs(named)
		if _, err := g.Plan(ctx, sql); err != nil {
			t.Fatalf("%s %v: %v", sql, args, err)
		}
		// The connection releases a statement's bindings when it ends.
		for _, release := range conn.releaseParams {
			release()
		}
		conn.releaseParams = nil
	}

	const byID = "SELECT amount FROM orders WHERE id = ?"
	plan(byID, int64(1))
	first, ok := conn.parses.trees[byID]
	if !ok {
		t.Fatal("a planned statement was not cached in the connection's parse cache")
	}
	if len(first.programs.m) != 1 {
		t.Fatalf("statement keeps %d binding programs after one plan, want 1", len(first.programs.m))
	}
	var program *bindingProgram
	for _, p := range first.programs.m {
		program = p
	}

	for _, id := range []int64{2, 3, 2} {
		plan(byID, id)
	}
	if again := conn.parses.trees[byID]; again != first {
		t.Fatal("a repeated statement was parsed again")
	}
	if len(first.programs.m) != 1 {
		t.Fatalf("statement keeps %d binding programs after repeats, want 1", len(first.programs.m))
	}
	for _, p := range first.programs.m {
		if p != program {
			t.Fatal("a repeated statement compiled its binding walk again")
		}
	}

	plan("SELECT amount FROM orders WHERE id = 5")
	if other := conn.parses.trees["SELECT amount FROM orders WHERE id = 5"]; other == nil || other == first {
		t.Fatal("a statement with another text shares the first statement's cache entry")
	}
	if len(conn.parses.trees) != 2 {
		t.Fatalf("parse cache holds %d statements, want 2", len(conn.parses.trees))
	}
}

func TestParseCacheKeepsNoFailedParse(t *testing.T) {
	t.Parallel()
	var c ParseCache
	const bad = "SELEC v FROM t"
	for range 2 {
		if _, err := c.parseStatement(bad); err == nil {
			t.Fatalf("%q parsed", bad)
		}
	}
	if _, ok := c.trees[bad]; ok {
		t.Fatalf("a failed parse was cached")
	}
}

func TestParseCacheIsBounded(t *testing.T) {
	t.Parallel()
	var c ParseCache
	text := func(i int) string { return fmt.Sprintf("SELECT %d FROM t", i) }
	for i := range parseCacheEntries + 1 {
		if _, err := c.parseStatement(text(i)); err != nil {
			t.Fatalf("parse %d: %v", i, err)
		}
	}
	if len(c.trees) != parseCacheEntries || len(c.order) != parseCacheEntries {
		t.Fatalf("cache holds %d trees, %d in order, want %d", len(c.trees), len(c.order), parseCacheEntries)
	}
	if _, ok := c.trees[text(0)]; ok {
		t.Fatalf("the oldest statement was not evicted")
	}
	if _, ok := c.trees[text(parseCacheEntries)]; !ok {
		t.Fatalf("the newest statement was not cached")
	}

	long := "SELECT 1 FROM t WHERE " + strings.Repeat("1 = 1 AND ", parseCacheMaxText/10) + "1 = 1"
	if _, err := c.parseStatement(long); err != nil {
		t.Fatalf("parse long: %v", err)
	}
	if _, ok := c.trees[long]; ok {
		t.Fatalf("a statement over %d bytes was cached", parseCacheMaxText)
	}
}

// literalProofMetaData is meta-data with an index whose key holds a literal,
// so a statement over it keeps its literals exact (requiresLiteralIndexProof).
func literalProofMetaData(t *testing.T) *recordlayer.RecordMetaData {
	t.Helper()
	b := recordlayer.NewRecordMetaDataBuilder().SetRecords(demopb.File_record_layer_demo_proto)
	b.GetRecordType("Order").SetPrimaryKey(recordlayer.Field("order_id"))
	b.GetRecordType("Customer").SetPrimaryKey(recordlayer.Field("customer_id"))
	b.GetRecordType("TypedRecord").SetPrimaryKey(recordlayer.Field("id"))
	b.AddIndex("Order", recordlayer.NewIndex("Order$literal_price",
		recordlayer.Concat(recordlayer.Literal(int64(1)), recordlayer.Field("price"))))
	md, err := b.Build()
	if err != nil {
		t.Fatal(err)
	}
	if !requiresLiteralIndexProof(md) {
		t.Fatal("an index keyed by a literal does not require a literal proof")
	}
	return md
}

// A compiled binding walk replays the walk it was compiled from: the cache
// text, equivalence, literal bindings and constants of a fresh compile and of
// a cached program equal those of the interleaved walk it replaced
// (referenceQueryBindings), for parameters, runtime literals, NULL and
// non-runtime sites, with literals as runtime bindings (no meta-data) and
// kept exact (meta-data whose index needs a literal proof). One tree's
// programs for the two are kept apart.
func TestBindingProgramReplaysTheWalk(t *testing.T) {
	t.Parallel()
	exactMD := literalProofMetaData(t)
	differing := 0 // statements whose walk depends on the flag
	for _, sql := range []string{
		"SELECT v FROM t WHERE id = ? AND v = 3 AND v <> 'x' ORDER BY 1 LIMIT 5",
		"SELECT v FROM t WHERE id IN (1, 2, ?) OR v IS NULL OR v = NULL",
		"SELECT COALESCE(v, 7), v + 1.5 FROM t WHERE id = ? GROUP BY v",
	} {
		root, err := parser.Parse(sql)
		if err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
		release, err := bindStatementParameters(root, []driver.NamedValue{{Ordinal: 1, Value: int64(9)}})
		if err != nil {
			t.Fatalf("%s: bind: %v", sql, err)
		}
		var programs statementPrograms
		var texts []string
		for _, md := range []*recordlayer.RecordMetaData{nil, exactMD, nil} {
			runtimeTop := md == nil
			want, releaseWant, err := referenceQueryBindings(root, runtimeTop)
			if err != nil {
				t.Fatalf("%s: reference: %v", sql, err)
			}
			releaseWant()
			if want.text == "" || len(want.literals) == 0 {
				t.Fatalf("%s: the reference walk bound nothing: %q %v", sql, want.text, want.literals)
			}
			texts = append(texts, want.text)
			for run, cache := range []*statementPrograms{nil, &programs, &programs} {
				got, releaseGot, err := normalizeQueryBindingsWith(root, md, cache, nil)
				if err != nil {
					t.Fatalf("%s runtime %t run %d: %v", sql, runtimeTop, run, err)
				}
				releaseGot()
				if got.text != want.text || got.equivalence != want.equivalence ||
					fmt.Sprint(got.literals) != fmt.Sprint(want.literals) || fmt.Sprint(got.constants) != fmt.Sprint(want.constants) {
					t.Fatalf("%s runtime %t run %d:\n got %q %q %v %v\nwant %q %q %v %v", sql, runtimeTop, run,
						got.text, got.equivalence, got.literals, got.constants, want.text, want.equivalence, want.literals, want.constants)
				}
			}
		}
		if texts[0] != texts[1] {
			differing++
		}
		if len(programs.m) != 2 {
			t.Fatalf("%s: %d programs kept, want one per runtime flag", sql, len(programs.m))
		}
		release()
	}
	if differing < 2 {
		t.Fatalf("%d statements' cache text depends on the runtime flag, want 2: the exact walk is barely exercised", differing)
	}
}

// A statement keeps at most statementProgramsMax compiled walks; a walk past
// the bound is compiled each time and still replays the reference.
func TestStatementProgramsAreBounded(t *testing.T) {
	t.Parallel()
	root, err := parser.Parse("SELECT v + 1, v - 2 FROM t WHERE id = 3 AND v > 4 AND v < 5 OR v = 6 ORDER BY v LIMIT 7")
	if err != nil {
		t.Fatal(err)
	}
	var nodes []antlr.ParseTree
	var collect func(antlr.Tree)
	collect = func(n antlr.Tree) {
		if rule, ok := n.(antlr.RuleNode); ok {
			nodes = append(nodes, rule)
		}
		for i := 0; i < n.GetChildCount(); i++ {
			collect(n.GetChild(i))
		}
	}
	collect(root)
	if len(nodes) <= statementProgramsMax+1 {
		t.Fatalf("%d subtrees, want more than %d", len(nodes), statementProgramsMax+1)
	}
	nodes = nodes[:statementProgramsMax+2]
	var programs statementPrograms
	for run := range 2 {
		for i, node := range nodes {
			want, releaseWant, err := referenceQueryBindings(node, true)
			if err != nil {
				t.Fatalf("subtree %d: reference: %v", i, err)
			}
			releaseWant()
			got, releaseGot, err := normalizeQueryBindingsWith(node, nil, &programs, nil)
			if err != nil {
				t.Fatalf("subtree %d: %v", i, err)
			}
			releaseGot()
			if got.text != want.text || got.equivalence != want.equivalence || fmt.Sprint(got.literals) != fmt.Sprint(want.literals) {
				t.Fatalf("run %d subtree %d:\n got %q %q %v\nwant %q %q %v", run, i,
					got.text, got.equivalence, got.literals, want.text, want.equivalence, want.literals)
			}
		}
		if len(programs.m) != statementProgramsMax {
			t.Fatalf("run %d: %d programs kept for %d walks, want the bound %d", run, len(programs.m), len(nodes), statementProgramsMax)
		}
	}
}

// referenceQueryBindings is the binding walk as normalizeQueryBindings ran it
// before it was compiled into a program (one interleaved walk of the tree):
// the oracle the compiled program's replay must match. Its bindings are
// released with the returned func, as the code under test's are.
func referenceQueryBindings(tree antlr.ParseTree, runtimeTop bool) (queryBindings, func(), error) {
	result := queryBindings{constants: make(map[string]any), pins: literalPins{}}
	var text, equivalence strings.Builder
	byValue := make(map[string]int)
	type replacement struct {
		token antlr.Token
		value values.Value
	}
	var replaced []replacement
	var refs []*values.ConstantObjectValue
	release := func() {
		for _, ref := range refs {
			expr.ForgetSpecializable(ref)
		}
		for _, old := range replaced {
			if old.value == nil {
				expr.UnbindParameter(old.token)
			} else {
				expr.BindParameter(old.token, old.value)
			}
		}
	}
	appendText := func(s string) {
		if text.Len() != 0 {
			text.WriteByte(' ')
		}
		text.WriteString(s)
	}
	bind := func(token antlr.Token, v values.Value, runtime bool) {
		var exact strings.Builder
		writeLengthPrefixed(&exact, v.Type().String())
		writeBindingKey(&exact, constantPayload(v))
		position := len(result.literals)
		literal := queryLiteralBinding{typeName: v.Type().String(), valueKey: exact.String(), equalTo: position}
		switch v.Type().Code() {
		case values.TypeCodeNull, values.TypeCodeBoolean, values.TypeCodeFloat, values.TypeCodeDouble:
			runtime = false
		}
		if !runtime {
			literal.exact = true
			result.literals = append(result.literals, literal)
			equivalence.WriteByte('E')
			writeLengthPrefixed(&equivalence, exact.String())
			return
		}
		if first, exists := byValue[exact.String()]; exists {
			literal.equalTo = first
		} else {
			byValue[exact.String()] = position
		}
		result.literals = append(result.literals, literal)
		result.constants[strconv.Itoa(position)] = constantPayload(v)
		id := strconv.Itoa(literal.equalTo)
		equivalence.WriteByte('R')
		writeLengthPrefixed(&equivalence, v.Type().String())
		writeLengthPrefixed(&equivalence, id)
		old, _ := expr.BoundParameter(token)
		replaced = append(replaced, replacement{token: token, value: old})
		ref := values.NewConstantObjectValue(relexec.QueryConstantsAlias, id, v.Type())
		refs = append(refs, ref)
		pins := result.pins
		expr.BindSpecializableParameter(token, ref, v, func() { pins[position] = true })
	}
	var walk func(antlr.Tree, bool) error
	walk = func(node antlr.Tree, runtime bool) error {
		switch n := node.(type) {
		case *antlrgen.LimitClauseContext, *antlrgen.InListContext:
			runtime = false
		case *antlrgen.ScalarFunctionCallContext:
			if n.ScalarFunctionName().GetStart().GetTokenType() == antlrgen.RelationalParserCOALESCE {
				runtime = false
			}
		case *antlrgen.OrderByExpressionContext:
			if _, positional := selectListPosition(n.Expression()); positional {
				runtime = false
			}
		case *antlrgen.GroupByItemContext:
			if _, positional := selectListPosition(n.Expression()); positional {
				runtime = false
			}
		case *antlrgen.PreparedStatementParameterContext:
			if value, ok := expr.BoundParameter(n.GetStart()); ok {
				bind(n.GetStart(), value, runtime)
			}
		case antlrgen.IConstantContext:
			if runtime {
				value, err := expr.ResolveLiteral(n)
				if err != nil {
					if mapped := mapPredicateWalkError(err); mapped != nil {
						return mapped
					}
					return err
				}
				if value.Type().Code() != values.TypeCodeNull {
					bind(n.GetStart(), value, true)
					appendText("?")
					return nil
				}
			}
		}
		if terminal, ok := node.(antlr.TerminalNode); ok {
			token := terminal.GetSymbol()
			if token != nil && token.GetTokenType() != antlr.TokenEOF {
				spelling := token.GetText()
				if foldsInCacheText(token.GetTokenType()) {
					spelling = unicode15.ToUpperString(spelling)
				}
				appendText(spelling)
			}
			return nil
		}
		for i := 0; i < node.GetChildCount(); i++ {
			if err := walk(node.GetChild(i), runtime); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(tree, runtimeTop); err != nil {
		release()
		return queryBindings{}, func() {}, err
	}
	result.text, result.equivalence = text.String(), equivalence.String()
	return result, release, nil
}
