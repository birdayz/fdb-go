package semantic

import antlrgen "fdb.dev/internal/relational/parser/gen"

// FromUidContext converts a single IUidContext to an Identifier.
// Used for unqualified references (column aliases, CTE names, etc.)
// where the full-id shape is overkill.
func FromUidContext(ctx antlrgen.IUidContext, caseSensitive bool) Identifier {
	if ctx == nil {
		return Identifier{}
	}
	return New(ctx.GetText(), caseSensitive)
}
