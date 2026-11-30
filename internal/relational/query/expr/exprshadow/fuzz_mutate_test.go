package exprshadow

import (
	"math/rand/v2"
	"strings"

	"fdb.dev/internal/relational/ast/parse"
)

// A byte-level mutation of a statement is almost never a statement, so the
// fuzz differential mutates tokens: each mutation seed picks a few edits of
// the statement's own token sequence, from pools of operators, literals and
// whole expression shapes the walker has families for. Seed 0 is the identity.

var (
	fuzzOperators = []string{
		"=", "<>", "!=", "<", ">", "<=", ">=", "+", "-", "*", "/", "%", "||", "&", "|", "^", "<<", ">>", "AND", "OR", "XOR", "NOT",
		"IS", "IS NOT", "LIKE", "NOT LIKE", "IN", "NOT IN", "BETWEEN", "ESCAPE", "DISTINCT", "ALL", "ANY",
	}
	fuzzLiterals = []string{
		"0", "1", "-1", "2147483648", "9223372036854775807", "1.5", "-0.0", "1e3", "1.5L", "'a'", "''", "'%a_'", "NULL", "TRUE", "FALSE",
		"?", "?", "?P", "x'ab'", "X''", "b'1'", "DATE '2020-01-01'", "TIMESTAMP '2020-01-01 00:00:00'", "3.4028236e38", "1e-50",
	}
	fuzzShapes = []string{
		"(SELECT 1)", "EXISTS (SELECT 1)", "NOT EXISTS (SELECT 1 FROM t)", "(SELECT 1 FROM t WHERE x = 1)", "1 IN (SELECT 1)",
		"CASE WHEN 1 = 1 THEN 1 ELSE 2 END", "CASE 1 WHEN 1 THEN 'a' END", "CAST(1 AS BIGINT)", "CAST(NULL AS STRING)", "COALESCE(NULL, 1)",
		"ARRAY[1, 2]", "[1, NULL]", "ROW(1, 'a')", "(1, 2)", "STRUCT(1)", "ARRAY_AGG(1)", "COUNT(*)", "COUNT(DISTINCT 1)", "MAX(1)",
		"abs(-1)", "upper('a')", "cardinality([1])", "euclidean_distance(x, x)", "ROW_NUMBER() OVER (ORDER BY 1)",
		"SUM(1) OVER (PARTITION BY 1)", "(1)", "((1))", "x[0]", "x.y", "t.x", "t.*", "*", "?", "NOT NULL", "NULL IS NULL", "1 BETWEEN 0 AND 2",
		"'a' LIKE 'a%'", "1 IN (1, 2, NULL)", "[1] = [1]", "CURRENT_DATE", "CURRENT_TIMESTAMP",
	}
)

// mutateStatement applies the edits mut selects to sql. A text that does not
// lex is returned as it is.
func mutateStatement(sql string, mut uint32) string {
	if mut == 0 {
		return sql
	}
	rng := rand.New(rand.NewPCG(uint64(mut), uint64(len(sql))))
	for range 1 + rng.IntN(3) {
		toks, err := parse.Tokenize(sql)
		if err != nil || toks.Len() == 0 {
			return sql
		}
		i := rng.IntN(toks.Len())
		span := toks.At(i).Span
		start, end := span.Start.Offset, span.End.Offset
		pick := func(pool []string) string { return pool[rng.IntN(len(pool))] }
		var out string
		switch rng.IntN(8) {
		case 0:
			out = sql[:start] + pick(fuzzOperators) + sql[end:]
		case 1:
			out = sql[:start] + pick(fuzzLiterals) + sql[end:]
		case 2:
			out = sql[:start] + pick(fuzzShapes) + sql[end:]
		case 3:
			out = sql[:start] + sql[end:]
		case 4:
			out = sql[:end] + " " + sql[start:end] + sql[end:]
		case 5:
			out = sql[:start] + pick(fuzzShapes) + " " + sql[start:]
		case 6:
			// Wrap a run of tokens in parentheses, or in a NOT or a negation.
			j := min(toks.Len()-1, i+rng.IntN(6))
			stop := toks.At(j).Span.End.Offset
			open := []string{"(", "NOT (", "-(", "(SELECT "}[rng.IntN(4)]
			out = sql[:start] + open + sql[start:stop] + ")" + sql[stop:]
		default:
			// Swap two adjacent tokens.
			if i+1 >= toks.Len() {
				continue
			}
			next := toks.At(i + 1).Span
			out = sql[:start] + sql[next.Start.Offset:next.End.Offset] + sql[end:next.Start.Offset] + sql[start:end] + sql[next.End.Offset:]
		}
		if strings.TrimSpace(out) != "" {
			sql = out
		}
	}
	return sql
}
