// Portions derived from FoundationDB Record Layer (
// CaseInsensitiveCharStream.java),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package parser

import (
	"sync/atomic"

	"github.com/antlr4-go/antlr/v4"

	"fdb.dev/internal/unicode15"
)

// caseInsensitiveCharStream wraps an antlr.CharStream and upper-cases every
// code point returned by LA(). The underlying stream keeps the original text
// so GetText(...) calls still return identifier text in its source casing.
//
// Mirrors Java's com.apple.foundationdb.relational.recordlayer.query.
// CaseInsensitiveCharStream. Needed because the Relational lexer grammar is
// case-sensitive and expects an upstream layer to normalise keyword casing.
type caseInsensitiveCharStream struct {
	antlr.CharStream
	attached atomic.Pointer[any]
}

// newCaseInsensitiveCharStream builds a case-folding CharStream over sql.
func newCaseInsensitiveCharStream(sql string) *caseInsensitiveCharStream {
	return &caseInsensitiveCharStream{CharStream: antlr.NewInputStream(sql)}
}

// LA returns the i-th look-ahead code point, upper-cased. Sentinel values
// (EOF == -1 and 0) pass through unchanged so lexer state machines keep
// recognising them.
func (c *caseInsensitiveCharStream) LA(i int) int {
	r := c.CharStream.LA(i)
	if r <= 0 {
		return r
	}
	return int(unicode15.ToUpper(rune(r)))
}
