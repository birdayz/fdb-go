package parser

import (
	"github.com/antlr4-go/antlr/v4"

	antlrgen "fdb.dev/internal/relational/parser/gen"
)

// IsBareNullLiteral is Java's AstNormalizer.isNullLiteral: it descends through
// single-child nodes only, so a NULL token is found through the
// expression/predicate/atom chain above it, while `(NULL)` (a three-child
// node) and `CAST(NULL AS BIGINT)` are not bare.
func IsBareNullLiteral(tree antlr.Tree) bool {
	current := tree
	for {
		if _, ok := current.(*antlrgen.NullLiteralContext); ok {
			return true
		}
		if current == nil || current.GetChildCount() != 1 {
			return false
		}
		current = current.GetChild(0)
	}
}
