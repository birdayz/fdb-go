// Package ast defines an immutable Go SQL abstract syntax tree for the
// Relational SQL dialect, independent of ANTLR parse-tree types.
//
// # Immutability
//
// Every node type has only unexported fields and is built through a New<Node>
// constructor that takes a <Node>Params struct. Params structs are plain,
// mutable input data: the constructor copies every slice and optional-value
// pointer it is given, and every accessor that returns a slice returns a fresh
// copy, so neither the builder nor a reader can alias a node's storage. Child
// nodes are themselves immutable and shared, never copied. Optional values that
// are not nodes (*Ident, *bool) are exposed as (value, ok). The only exported
// field structs are the pure-value leaves Position, Span, Ident and Token, which
// hold no references. A source-level guard in ast_test.go enforces this shape.
// Constructors do not validate: callers must supply every required child (the
// parse package always does).
//
// The package imports nothing from ANTLR or the parser; the lowering from parse
// trees lives in ast/parse. Format renders the token sequence a parsed tree
// came from; a tree assembled by hand must carry explicit ParenExpr nodes
// wherever grouping matters, because Format adds no parentheses of its own.
package ast

import (
	"reflect"
	"slices"
	"strings"

	"fdb.dev/internal/unicode15"
)

// Position identifies a location in SQL source: a byte Offset, a 1-based Line,
// and a 0-based Column counted in Unicode code points from the line start.
type Position struct {
	Offset int
	Line   int
	Column int
}

// Span records the half-open byte range [Start.Offset, End.Offset) in SQL source.
type Span struct {
	Start Position
	End   Position
}

// IsZero reports whether s carries no source location.
func (s Span) IsZero() bool {
	return s == Span{}
}

// Ident represents a SQL identifier while preserving whether it was quoted.
// Unquoted identifiers fold case during semantic normalization; quoted
// identifiers retain their exact source casing and delimiters.
type Ident struct {
	Name   string
	Quoted bool
}

// NewIdent constructs an Ident from its unquoted name and quoting flag.
func NewIdent(name string, quoted bool) Ident {
	return Ident{Name: name, Quoted: quoted}
}

// IsZero reports whether id is empty.
func (id Ident) IsZero() bool {
	return id.Name == "" && !id.Quoted
}

// Normalized returns the SQL-normalized identifier text per RFC-238:
// quoted identifiers keep their exact casing; unquoted identifiers fold
// to Unicode 15.0 uppercase.
func (id Ident) Normalized() string {
	if id.Quoted {
		return id.Name
	}
	return unicode15.ToUpperString(id.Name)
}

// EqualNormalized reports whether id and other match after SQL identifier normalization.
func (id Ident) EqualNormalized(other Ident) bool {
	return id.Normalized() == other.Normalized()
}

// String formats id in canonical SQL form, preserving double-quotes if quoted.
func (id Ident) String() string {
	if id.Quoted {
		return `"` + id.Name + `"`
	}
	return id.Name
}

// QualifiedName represents a dot-separated sequence of identifiers (e.g. t.col
// or schema.table). Segments remain structured so a quoted identifier containing
// a literal dot is never confused with a qualifier separator.
type QualifiedName struct {
	parts []Ident
	span  Span
}

// NewQualifiedName builds an immutable QualifiedName from the given segments.
func NewQualifiedName(span Span, parts ...Ident) QualifiedName {
	return QualifiedName{
		parts: slices.Clone(parts),
		span:  span,
	}
}

// IsZero reports whether q has no identifier segments.
func (q QualifiedName) IsZero() bool {
	return len(q.parts) == 0
}

// Parts returns a copy of the identifier segments of q.
func (q QualifiedName) Parts() []Ident { return slices.Clone(q.parts) }

// Len returns the number of identifier segments in q.
func (q QualifiedName) Len() int { return len(q.parts) }

// Part returns the i-th identifier segment of q. It panics if i is out of range.
func (q QualifiedName) Part(i int) Ident { return q.parts[i] }

// Last returns the final segment of q, or the zero Ident when q is empty.
func (q QualifiedName) Last() Ident {
	if len(q.parts) == 0 {
		return Ident{}
	}
	return q.parts[len(q.parts)-1]
}

// NormalizedParts returns the SQL-normalized text of each segment in order.
func (q QualifiedName) NormalizedParts() []string {
	if len(q.parts) == 0 {
		return nil
	}
	out := make([]string, len(q.parts))
	for i, p := range q.parts {
		out[i] = p.Normalized()
	}
	return out
}

// Pos returns the source span of q.
func (q QualifiedName) Pos() Span { return q.span }

func (q QualifiedName) formatTo(b *strings.Builder) { b.WriteString(q.String()) }

// String formats q as dot-separated SQL identifiers.
func (q QualifiedName) String() string {
	if len(q.parts) == 0 {
		return ""
	}
	var b strings.Builder
	for i, p := range q.parts {
		if i > 0 {
			b.WriteByte('.')
		}
		b.WriteString(p.String())
	}
	return b.String()
}

var spanReflectType = reflect.TypeFor[Span]()

// Equal reports whether two AST nodes are structurally equal, ignoring Span values.
func Equal(a, b Node) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return equalReflectValue(reflect.ValueOf(a), reflect.ValueOf(b))
}

func equalReflectValue(v1, v2 reflect.Value) bool {
	if !v1.IsValid() && !v2.IsValid() {
		return true
	}
	if !v1.IsValid() || !v2.IsValid() {
		return false
	}
	if v1.Type() != v2.Type() {
		return false
	}
	if v1.Type() == spanReflectType {
		return true
	}
	switch v1.Kind() {
	case reflect.Interface, reflect.Pointer:
		if v1.IsNil() && v2.IsNil() {
			return true
		}
		if v1.IsNil() || v2.IsNil() {
			return false
		}
		return equalReflectValue(v1.Elem(), v2.Elem())
	case reflect.Slice:
		if v1.Len() != v2.Len() {
			return false
		}
		for i := 0; i < v1.Len(); i++ {
			if !equalReflectValue(v1.Index(i), v2.Index(i)) {
				return false
			}
		}
		return true
	case reflect.Struct:
		for i := 0; i < v1.NumField(); i++ {
			if !equalReflectValue(v1.Field(i), v2.Field(i)) {
				return false
			}
		}
		return true
	case reflect.Bool:
		return v1.Bool() == v2.Bool()
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return v1.Int() == v2.Int()
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return v1.Uint() == v2.Uint()
	case reflect.Float32, reflect.Float64:
		return v1.Float() == v2.Float()
	case reflect.String:
		return v1.String() == v2.String()
	default:
		// Unreachable for AST node types; fail closed rather than panic on
		// unexported fields, which reflect cannot Interface().
		return false
	}
}
