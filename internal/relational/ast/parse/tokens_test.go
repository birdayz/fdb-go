package parse_test

import (
	"strings"
	"unicode"
	"unicode/utf8"
)

// normTokens splits SQL into a canonical token sequence for fidelity checks:
// whitespace and comments (including nested block comments) are dropped,
// unquoted words are upper-cased, adjacent string literals are merged, and the
// spelling variants the AST deliberately canonicalizes are folded:
//
//	AS / INTO / INNER / OUTER (optional noise words), ';'   -> dropped
//	!= -> <>,  && -> AND,  || -> OR,  ! -> NOT,  VALUE -> VALUES
//	CURRENT_DATE() -> CURRENT_DATE (and the other niladic CURRENT_* / LOCALTIME)
//
// Everything else (every identifier, literal, operator, clause keyword and
// punctuation mark) must survive Format unchanged, so a clause that lowering
// silently dropped shows up as a token mismatch.
func normTokens(sql string) []string {
	var raw []string
	for i := 0; i < len(sql); {
		r, size := utf8.DecodeRuneInString(sql[i:])
		switch {
		case unicode.IsSpace(r):
			i += size
		case strings.HasPrefix(sql[i:], "--"):
			// A line comment ends at CR, LF or EOF (the lexer's LINE_COMMENT).
			for i < len(sql) && sql[i] != '\n' && sql[i] != '\r' {
				i++
			}
		case strings.HasPrefix(sql[i:], "/*"):
			i = skipBlockComment(sql, i)
		case r == '\'':
			j := i + 1
			for j < len(sql) {
				if sql[j] == '\'' {
					if j+1 < len(sql) && sql[j+1] == '\'' {
						j += 2
						continue
					}
					break
				}
				j++
			}
			raw = append(raw, sql[i:min(j+1, len(sql))])
			i = j + 1
		case r == '"':
			j := strings.IndexByte(sql[i+1:], '"')
			if j < 0 {
				j = len(sql) - i - 1
			}
			raw = append(raw, sql[i:i+j+2])
			i += j + 2
		case r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r) || r == '$':
			j := i
			for j < len(sql) {
				c, n := utf8.DecodeRuneInString(sql[j:])
				if c != '_' && c != '$' && !unicode.IsLetter(c) && !unicode.IsDigit(c) {
					break
				}
				j += n
			}
			raw = append(raw, strings.ToUpper(sql[i:j]))
			i = j
		default:
			if op := twoCharOp(sql[i:]); op != "" {
				raw = append(raw, op)
				i += len(op)
			} else {
				raw = append(raw, sql[i:i+size])
				i += size
			}
		}
	}
	return foldTokens(raw)
}

func skipBlockComment(sql string, i int) int {
	depth := 0
	for i < len(sql) {
		switch {
		case strings.HasPrefix(sql[i:], "/*"):
			depth++
			i += 2
		case strings.HasPrefix(sql[i:], "*/"):
			depth--
			i += 2
			if depth == 0 {
				return i
			}
		default:
			i++
		}
	}
	return i
}

func twoCharOp(s string) string {
	for _, op := range []string{"<>", "!=", "<=", ">=", "<<", ">>", "&&", "||", ":=", "=>"} {
		if strings.HasPrefix(s, op) {
			return op
		}
	}
	return ""
}

func foldTokens(raw []string) []string {
	var out []string
	for i := 0; i < len(raw); i++ {
		tok := raw[i]
		// CURRENT_DATE() and CURRENT_DATE are the same niladic function.
		if strings.HasPrefix(tok, "CURRENT_") || tok == "LOCALTIME" {
			if i+2 < len(raw) && raw[i+1] == "(" && raw[i+2] == ")" {
				i += 2
			}
		}
		switch tok {
		case "AS", "INTO", "INNER", "OUTER", ";":
			continue
		case "!=":
			tok = "<>"
		case "&&":
			tok = "AND"
		case "||":
			tok = "OR"
		case "!":
			tok = "NOT"
		case "VALUE":
			tok = "VALUES"
		}
		if n := len(out); n > 0 && strings.HasPrefix(tok, "'") && strings.HasPrefix(out[n-1], "'") {
			out[n-1] = out[n-1][:len(out[n-1])-1] + tok[1:]
			continue
		}
		out = append(out, tok)
	}
	return out
}
