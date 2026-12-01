package parser

import "github.com/antlr4-go/antlr/v4"

// Attachment returns the value stored on stream, the input stream of a token of
// a tree Parse, ParseView, ParseExpression or ParseFunction returned, or nil
// when none is stored or stream is not one of theirs. A tree and its text have
// one stream, so the value lives and dies with the tree.
func Attachment(stream antlr.CharStream) any {
	s, ok := stream.(*caseInsensitiveCharStream)
	if !ok {
		return nil
	}
	if p := s.attached.Load(); p != nil {
		return *p
	}
	return nil
}

// Attach stores v on stream unless a value is already there, and returns the
// value stored: v, or the one that won. It stores nothing, and returns nil,
// for a stream that is not one of a parse tree's.
func Attach(stream antlr.CharStream, v any) any {
	s, ok := stream.(*caseInsensitiveCharStream)
	if !ok {
		return nil
	}
	if s.attached.CompareAndSwap(nil, &v) {
		return v
	}
	return *s.attached.Load()
}
