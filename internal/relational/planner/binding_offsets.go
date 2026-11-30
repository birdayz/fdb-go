package planner

import (
	"math"

	"fdb.dev/internal/relational/query/expr"
	"github.com/antlr4-go/antlr/v4"
)

// siteOffsets turns the tokens of one statement's tree into the byte offsets
// expr.Bindings is keyed by. It reads the text of the first token's stream
// once and scans it forward: tokens arrive in tree order.
type siteOffsets struct{ conv *expr.TokenOffsets }

// of returns tok's byte offset, or -1 when it has none or does not fit.
func (o *siteOffsets) of(tok antlr.Token) int32 {
	if tok == nil || tok.GetInputStream() == nil {
		return -1
	}
	if o.conv == nil {
		o.conv = expr.NewTokenOffsets(tok.GetInputStream())
	}
	off := o.conv.TokenOffset(tok)
	if off < 0 || off > math.MaxInt32 {
		return -1
	}
	return int32(off)
}

// sharesStream reports whether table indexes the text tok was read from.
func sharesStream(table *expr.Bindings, tok antlr.Token) bool {
	return table != nil && tok != nil && table.Stream() == tok.GetInputStream()
}
