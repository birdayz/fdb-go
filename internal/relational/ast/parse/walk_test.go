package parse_test

import (
	"reflect"

	"fdb.dev/internal/relational/ast"
)

// positioned is satisfied by every AST node and by the small value types
// (CaseWhen, FuncArg, ...) that carry a source span but are not Nodes.
type positioned interface{ Pos() ast.Span }

var positionedType = reflect.TypeFor[positioned]()

// children returns every positioned value reachable from n through its
// exported zero-argument accessors, in method order.
func children(n positioned) []positioned {
	v := reflect.ValueOf(n)
	var out []positioned
	for i := 0; i < v.NumMethod(); i++ {
		if v.Type().Method(i).Type.NumIn() != 1 { // receiver only
			continue
		}
		for _, res := range v.Method(i).Call(nil) {
			collect(res, &out)
		}
	}
	return out
}

func collect(v reflect.Value, out *[]positioned) {
	switch v.Kind() {
	case reflect.Interface, reflect.Pointer:
		if v.IsNil() {
			return
		}
		if v.Type().Implements(positionedType) || v.Elem().Type().Implements(positionedType) {
			if p, ok := v.Interface().(positioned); ok {
				*out = append(*out, p)
				return
			}
		}
		collect(v.Elem(), out)
	case reflect.Slice:
		for i := 0; i < v.Len(); i++ {
			collect(v.Index(i), out)
		}
	case reflect.Struct:
		if p, ok := v.Interface().(positioned); ok {
			*out = append(*out, p)
		}
	}
}

// walk visits n and all its descendants depth-first.
func walk(n positioned, visit func(parent, node positioned)) {
	var rec func(parent, node positioned)
	rec = func(parent, node positioned) {
		visit(parent, node)
		for _, c := range children(node) {
			rec(node, c)
		}
	}
	rec(nil, n)
}

func kindName(n positioned) string {
	t := reflect.TypeOf(n)
	if t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	return t.Name()
}
