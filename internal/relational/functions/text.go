package functions

import "strings"

// StripStringLiteralQuotes removes a single pair of surrounding
// single-quotes and unescapes doubled-quote ” sequences to a single
// quote. Used by every SQL string literal that reaches our code via
// the parser (the parser leaves the literal's raw source text,
// including quotes).
func StripStringLiteralQuotes(s string) string {
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		s = s[1 : len(s)-1]
	}
	return strings.ReplaceAll(s, "''", "'")
}

// SplitColRef splits a flat "TABLE.COL" string into a (table, col) pair.
// Unqualified names produce ("", "COL").
//
// The split ignores dots inside parentheses: a derived aggregate name carries
// its own dots, and `I.SUM(I.AMOUNT)` is one qualifier and one derived column,
// not table `I.SUM(I` and column `AMOUNT)`. A wrong split surfaces as the
// result-set label of
//
//	SELECT s.id, (SELECT SUM(x."Amount") FROM sales x WHERE …) FROM sales s
//
// A qualifier is never inside parentheses, so depth 0 is the only place a
// split can be meant. This does not make the flat string a safe channel — a
// delimited identifier may still contain a literal dot, which is why the
// parse-tree triple (ColumnRef) exists and why callers that have it use it.
//
// Only a matched pair nests. A single-pass depth counter treats an unmatched
// paren as structure in whichever direction it scans: right-to-left, `D.A)B`
// (`"a)b"` is a legal column name) loses its qualifier; left-to-right, `A(B.C`
// does. Matching the pairs first makes both strays inert.
//
// A quote is not structure at all; see the body.
//
// `A(B.C` splitting to `A(B` / `C` is a choice, not a correctness claim:
// quotes are stripped by the time a name arrives here, so a delimited
// `"f(a.b"` is indistinguishable from a qualified reference. The same limit
// applies to a dot inside a delimited identifier — `"a.b"` reads as `a.b`.
func SplitColRef(s string) (table, col string) {
	// A quote is not a delimiter here. An apostrophe in one of these flat names
	// is far more often identifier content than a string-literal boundary, and
	// nothing local tells the two apart:
	//
	//	Q'.Z'   -- derived alias `Q'`, column alias `Z'`
	//
	// Pairing those apostrophes would make `'.Z'` a literal span and hide the
	// qualifier dot, so `Rows.Columns()` over joined derived tables would report
	// `["Q'.Z'", "R'.Z'"]` where `["Z'", "Z'"]` is right.
	//
	// Literal-bearing names do occur in production (`CAST('0.0' AS BIGINT)`,
	// `COALESCE(NAME,'unknown')`), but an instrumented run over the planning
	// corpus shows no production name whose split depends on a literal span.
	// The cost is two shapes, both pinned as stated limits in colref_split_test.go:
	//
	//	I.COUNT(CASE WHEN S=')' THEN X.Y END) -- a literal with a MATCHED paren
	//	X.Y || '.'                            -- a literal with a dot at depth 0
	//
	// A literal dot enclosed by parens (`I.COUNT(CASE WHEN S='.' THEN 1 END)`,
	// `CAST('0.0' AS BIGINT)`) is fine, and so is an unmatched paren inside a
	// literal (`X.Y || ')'`), which is inert like any other stray.
	//
	// Pass 1: MATCHED paren pairs. nest[i] is true for a paren that has a
	// partner; a stray one stays false and is inert below.
	nest := make([]bool, len(s))
	var open []int
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '(':
			open = append(open, i)
		case ')':
			if n := len(open); n > 0 {
				nest[open[n-1]], nest[i] = true, true
				open = open[:n-1]
			}
		}
	}
	// Pass 2: the last dot at depth 0 is the split.
	depth, split := 0, -1
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] == '(' && nest[i]:
			depth++
		case s[i] == ')' && nest[i]:
			depth--
		case s[i] == '.' && depth == 0:
			split = i
		}
	}
	if split < 0 {
		return "", s
	}
	return s[:split], s[split+1:]
}
