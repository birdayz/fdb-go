package explaindiff_test

import (
	"testing"

	"fdb.dev/internal/relational/ast/parse"
	"fdb.dev/internal/relational/conformance/explaindiff"
	"fdb.dev/internal/relational/embedded"
	"fdb.dev/internal/relational/parser"
	"fdb.dev/internal/relational/query/expr/exprshadow"
)

// BenchmarkCollectWalker plans the whole yamsql corpus with the planner walking
// expressions with the ANTLR walker (as before the cutover) and with the AST
// walker, in one binary, the modes alternating within each count. The harness is
// off: it measures production, not the comparison. Run it serial, with several
// counts:
//
//	bazelisk test //internal/relational/conformance/explaindiff:explaindiff_test \
//	  --test_arg=-test.run=^$ --test_arg=-test.bench=BenchmarkCollectWalker \
//	  --test_arg=-test.benchtime=2x --test_arg=-test.count=5 --test_arg=-test.cpu=1 --test_output=all
func BenchmarkCollectWalker(b *testing.B) {
	exprshadow.Uninstall()
	b.Cleanup(exprshadow.Install)
	b.Cleanup(func() { embedded.SetLegacyWalkForTesting(false) })
	for _, mode := range []struct {
		name   string
		legacy bool
	}{{"antlr", true}, {"ast", false}} {
		b.Run(mode.name, func(b *testing.B) {
			embedded.SetLegacyWalkForTesting(mode.legacy)
			b.ReportAllocs()
			for b.Loop() {
				if _, _, err := explaindiff.Collect(corpusDir); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

// BenchmarkParsePerStatement is what the AST costs a statement the planner parses
// for the first time: the ANTLR parse it always did, the AST lowering (which parses
// the text again, then lowers the tree), and the token table. The population is the
// yamsql corpus's statements that both parsers accept; stmts/op divides ns/op and
// allocs/op down to a statement.
func BenchmarkParsePerStatement(b *testing.B) {
	entries, _, err := explaindiff.Collect(corpusDir)
	if err != nil {
		b.Fatal(err)
	}
	var sqls []string
	for _, e := range entries {
		if _, err := parser.Parse(e.SQL); err != nil {
			continue
		}
		if _, err := parse.ParseSQL(e.SQL); err != nil {
			continue
		}
		sqls = append(sqls, e.SQL)
	}
	if len(sqls) < 1000 {
		b.Fatalf("only %d statements parse with both parsers", len(sqls))
	}
	for _, c := range []struct {
		name string
		run  func(string) error
	}{
		{"antlr", func(s string) error { _, err := parser.Parse(s); return err }},
		{"ast-lowering", func(s string) error { _, err := parse.ParseSQL(s); return err }},
		{"tokens", func(s string) error { _, err := parse.Tokenize(s); return err }},
	} {
		b.Run(c.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				for _, s := range sqls {
					if err := c.run(s); err != nil {
						b.Fatal(err)
					}
				}
			}
			b.ReportMetric(float64(len(sqls)), "stmts/op")
		})
	}
}
