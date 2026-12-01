// Portions derived from FoundationDB Record Layer (AstNormalizer.java,
// MutablePlanGenerationContext.java, PhysicalPlanEquivalence.java),
// Copyright 2015-2021 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2023 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"runtime"
	"strconv"
	"strings"
	"sync"
	"weak"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	relexec "fdb.dev/internal/relational/executor"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/expr"
	"fdb.dev/internal/unicode15"
	"fdb.dev/pkg/recordlayer"
	"fdb.dev/pkg/recordlayer/metadatapb"
	"github.com/antlr4-go/antlr/v4"
)

// Execution pools stay outside cached plans; constraints protect every
// compile-time alias or literal-dependent specialization.
type queryBindings struct {
	text        string
	equivalence string
	constants   map[string]any
	literals    []queryLiteralBinding
	pins        literalPins
	// table is the statement's bound sites by byte offset, for a walk that
	// reads them by span. It is not part of the plan-cache constraint.
	table *expr.Bindings
}

// literalPins records the runtime literals whose value planning consumed;
// a statement is planned on one goroutine.
type literalPins map[int]bool

type queryLiteralBinding struct {
	typeName string
	valueKey string
	equalTo  int
	exact    bool
}

// A plan records equalities it used, not inequalities between distinct inputs.
// Java's PhysicalPlanEquivalence tests these assumptions against the new pool.
type queryBindingConstraint struct {
	identity string
	literals []queryLiteralBinding
}

func (b queryBindings) constraint() queryBindingConstraint {
	literals := append([]queryLiteralBinding(nil), b.literals...)
	for i := range literals {
		literals[i].exact = literals[i].exact || b.pins[i]
		if !literals[i].exact {
			literals[i].valueKey = ""
		}
	}
	return queryBindingConstraint{identity: b.equivalence, literals: literals}
}

// key separates plans whose constraints differ, such as one per pinned value.
func (c queryBindingConstraint) key() string {
	var b strings.Builder
	writeLengthPrefixed(&b, c.identity)
	for _, l := range c.literals {
		writeLengthPrefixed(&b, l.typeName)
		writeLengthPrefixed(&b, l.valueKey)
		writeLengthPrefixed(&b, strconv.Itoa(l.equalTo))
	}
	return b.String()
}

func (c queryBindingConstraint) accepts(b queryBindings) bool {
	if len(c.literals) != len(b.literals) {
		return false
	}
	if len(c.literals) == 0 {
		return c.identity == b.equivalence
	}
	for i, required := range c.literals {
		actual := b.literals[i]
		if required.typeName != actual.typeName || required.exact && required.valueKey != actual.valueKey {
			return false
		}
		if required.equalTo != i && actual.valueKey != b.literals[required.equalTo].valueKey {
			return false
		}
	}
	return true
}

func normalizeQueryBindings(tree antlr.ParseTree, md *recordlayer.RecordMetaData) (queryBindings, func(), error) {
	return normalizeQueryBindingsWith(tree, md, nil, nil)
}

// bindingStep is one step of a statement's binding walk: static cache text, or
// a binding site, a parameter (bound per statement) or a runtime literal.
type bindingStep struct {
	text    string      // appended when token is nil
	token   antlr.Token // the binding site's token
	literal values.Value
	runtime bool  // a parameter's runtime flag; literals are runtime
	offset  int32 // the site's byte offset in the statement text, -1 if unknown
}

// bindingProgram is the walk of normalizeQueryBindings over one tree, which
// depends only on the tree and the top-level runtime flag: everything but the
// bound parameter values. A cached parse tree compiles it once (parse_cache.go).
type bindingProgram struct{ steps []bindingStep }

type bindingProgramKey struct {
	tree    antlr.ParseTree
	runtime bool
}

// compileBindingProgram records the binding walk of tree. Consecutive text
// joins with the single spaces the cache text puts between tokens.
func compileBindingProgram(tree antlr.ParseTree, runtimeTop bool) (*bindingProgram, error) {
	p := &bindingProgram{}
	var pending []string
	flush := func() {
		if len(pending) > 0 {
			p.steps = append(p.steps, bindingStep{text: strings.Join(pending, " ")})
			pending = pending[:0]
		}
	}
	site := func(s bindingStep) {
		flush()
		p.steps = append(p.steps, s)
	}
	var offsets siteOffsets
	var walk func(antlr.Tree, bool) error
	walk = func(node antlr.Tree, runtime bool) error {
		switch n := node.(type) {
		case *antlrgen.LimitClauseContext, *antlrgen.InListContext:
			// LIMIT is an integer in the physical operator; IN's literal
			// expansion fixes its cardinality, deduplication and tuple bounds.
			runtime = false
		case *antlrgen.ScalarFunctionCallContext:
			if n.ScalarFunctionName().GetStart().GetTokenType() == antlrgen.RelationalParserCOALESCE {
				// COALESCE participates in error-pruning rewrites; preserve the
				// literal-dependent choice and constrain its cached specialization.
				runtime = false
			}
		case *antlrgen.OrderByExpressionContext:
			if _, positional := selectListPosition(n.Expression()); positional {
				runtime = false
			}
		case *antlrgen.GroupByItemContext:
			if _, positional := selectListPosition(n.Expression()); positional {
				runtime = false
			}
		case *antlrgen.PreparedStatementParameterContext:
			site(bindingStep{token: n.GetStart(), runtime: runtime, offset: offsets.of(n.GetStart())})
		case antlrgen.IConstantContext:
			if runtime {
				value, err := expr.ResolveLiteral(n)
				if err != nil {
					if mapped := mapPredicateWalkError(err); mapped != nil {
						return mapped
					}
					return err
				}
				if value.Type().Code() != values.TypeCodeNull {
					site(bindingStep{token: n.GetStart(), literal: value, runtime: true, offset: offsets.of(n.GetStart())})
					pending = append(pending, "?")
					return nil
				}
			}
		}
		if terminal, ok := node.(antlr.TerminalNode); ok {
			token := terminal.GetSymbol()
			if token != nil && token.GetTokenType() != antlr.TokenEOF {
				spelling := token.GetText()
				if foldsInCacheText(token.GetTokenType()) {
					spelling = unicode15.ToUpperString(spelling)
				}
				pending = append(pending, spelling)
			}
			return nil
		}
		for i := 0; i < node.GetChildCount(); i++ {
			if err := walk(node.GetChild(i), runtime); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(tree, runtimeTop); err != nil {
		return nil, err
	}
	flush()
	return p, nil
}

// normalizeQueryBindings with the statement's compiled walks: programs, when
// not nil, keeps tree's program (statementPrograms bounds it). params, when not
// nil, is the statement's parameter table (bindStatementTable), which the
// result's table sits over.
func normalizeQueryBindingsWith(tree antlr.ParseTree, md *recordlayer.RecordMetaData, programs *statementPrograms, params *expr.Bindings) (queryBindings, func(), error) {
	runtimeTop := !requiresLiteralIndexProof(md)
	program := programs.get(tree, runtimeTop)
	if program == nil {
		var err error
		if program, err = compileBindingProgram(tree, runtimeTop); err != nil {
			return queryBindings{}, func() {}, err
		}
		programs.put(tree, runtimeTop, program)
	}
	result := queryBindings{constants: make(map[string]any), pins: literalPins{}}
	// The pin callback outlives this call, in the table; it holds the map and not result.
	pins := result.pins
	var text, equivalence strings.Builder
	byValue := make(map[string]int)
	type replacement struct {
		token antlr.Token
		value values.Value
	}
	var replaced []replacement
	var refs []*values.ConstantObjectValue
	// table gets this walk's sites: its pool references, and the parameters
	// that stay plain when no parameter table holds them.
	var table *expr.Bindings
	ownTable := func(token antlr.Token) *expr.Bindings {
		if table == nil {
			parent := params
			if !sharesStream(parent, token) {
				parent = nil
			}
			table = expr.NewBindings(token.GetInputStream(), parent, func(position int) { pins[position] = true })
		}
		return table
	}
	unuse := func() {}
	release := func() {
		unuse()
		expr.ObserveReleased(table, tree)
		for _, ref := range refs {
			expr.ForgetSpecializable(ref)
		}
		for _, old := range replaced {
			if old.value == nil {
				expr.UnbindParameter(old.token)
			} else {
				expr.BindParameter(old.token, old.value)
			}
		}
	}
	appendText := func(s string) {
		if text.Len() != 0 {
			text.WriteByte(' ')
		}
		text.WriteString(s)
	}
	bind := func(token antlr.Token, offset int32, v values.Value, runtime, isParam bool) {
		var exact strings.Builder
		writeLengthPrefixed(&exact, v.Type().String())
		writeBindingKey(&exact, constantPayload(v))
		position := len(result.literals)
		literal := queryLiteralBinding{typeName: v.Type().String(), valueKey: exact.String(), equalTo: position}
		// Simplification folds TRUE/FALSE/NULL (Java's EvaluatesToValue constraints);
		// float key proofs read signed zero and NaN.
		switch v.Type().Code() {
		case values.TypeCodeNull, values.TypeCodeBoolean, values.TypeCodeFloat, values.TypeCodeDouble:
			runtime = false
		}
		if !runtime {
			literal.exact = true
			result.literals = append(result.literals, literal)
			equivalence.WriteByte('E')
			writeLengthPrefixed(&equivalence, exact.String())
			if isParam && params == nil {
				ownTable(token).Bind(expr.Binding{Offset: int(offset), Value: v})
			}
			return
		}
		if first, exists := byValue[exact.String()]; exists {
			literal.equalTo = first
		} else {
			byValue[exact.String()] = position
		}
		result.literals = append(result.literals, literal)
		result.constants[strconv.Itoa(position)] = constantPayload(v)
		id := strconv.Itoa(literal.equalTo)
		equivalence.WriteByte('R')
		writeLengthPrefixed(&equivalence, v.Type().String())
		writeLengthPrefixed(&equivalence, id)
		old, _ := expr.BoundParameter(token)
		replaced = append(replaced, replacement{token: token, value: old})
		ref := values.NewConstantObjectValue(relexec.QueryConstantsAlias, id, v.Type())
		refs = append(refs, ref)
		t := ownTable(token)
		t.Bind(expr.Binding{Offset: int(offset), Value: ref, Literal: v, Position: position})
		expr.BindSpecializableParameter(token, ref, v, func() { t.Pin(position) })
	}
	for _, s := range program.steps {
		switch {
		case s.token == nil:
			appendText(s.text)
		case s.literal != nil:
			bind(s.token, s.offset, s.literal, true, false)
		default:
			if value, ok := expr.BoundParameter(s.token); ok {
				bind(s.token, s.offset, value, s.runtime, true)
			}
		}
	}
	result.text, result.equivalence = text.String(), equivalence.String()
	if p, ok := tree.(antlr.ParserRuleContext); ok && sharesStream(params, p.GetStart()) {
		result.table = params
	}
	if table != nil {
		result.table = table
		expr.ObserveBound(table, tree)
		unuse = useTable(tree, table)
	}
	return result, release, nil
}

// These index proofs consume concrete literals. Their plans use exact binding
// constraints rather than allowing an unproven replacement on a cache hit.
func requiresLiteralIndexProof(md *recordlayer.RecordMetaData) bool {
	if md == nil {
		return false
	}
	key := weak.Make(md)
	if known, ok := literalIndexProofs.Load(key); ok {
		return known.(bool)
	}
	result := scanLiteralIndexProof(md)
	if _, loaded := literalIndexProofs.LoadOrStore(key, result); !loaded {
		runtime.AddCleanup(md, func(k weak.Pointer[recordlayer.RecordMetaData]) { literalIndexProofs.Delete(k) }, key)
	}
	return result
}

// Metadata is immutable per version, so its index scan is memoized per object.
var literalIndexProofs sync.Map // weak.Pointer[recordlayer.RecordMetaData] -> bool

func scanLiteralIndexProof(md *recordlayer.RecordMetaData) bool {
	for _, index := range md.GetAllIndexes() {
		if index.HasFilteringPredicate() || keyHasLiteral(index.RootExpression) {
			return true
		}
	}
	return false
}

func keyHasLiteral(key recordlayer.KeyExpression) bool {
	switch key := key.(type) {
	case nil, *recordlayer.FieldKeyExpression, *recordlayer.RecordTypeKeyExpression,
		*recordlayer.EmptyKeyExpression, *recordlayer.VersionKeyExpression:
		return false
	case *recordlayer.CompositeKeyExpression:
		for _, child := range key.SubKeyExpressions() {
			if keyHasLiteral(child) {
				return true
			}
		}
		return false
	case *recordlayer.NestingKeyExpression:
		return keyHasLiteral(key.Child())
	default:
		return keyProtoHasLiteral(key.ToKeyExpression())
	}
}

func keyProtoHasLiteral(key *metadatapb.KeyExpression) bool {
	if key == nil {
		return false
	}
	if key.Value != nil {
		return true
	}
	for _, child := range key.GetThen().GetChild() {
		if keyProtoHasLiteral(child) {
			return true
		}
	}
	for _, child := range key.GetList().GetChild() {
		if keyProtoHasLiteral(child) {
			return true
		}
	}
	return keyProtoHasLiteral(key.GetNesting().GetChild()) ||
		keyProtoHasLiteral(key.GetGrouping().GetWholeKey()) ||
		keyProtoHasLiteral(key.GetSplit().GetJoined()) ||
		keyProtoHasLiteral(key.GetFunction().GetArguments()) ||
		keyProtoHasLiteral(key.GetKeyWithValue().GetInnerKey()) ||
		keyProtoHasLiteral(key.GetDimensions().GetWholeKey())
}
