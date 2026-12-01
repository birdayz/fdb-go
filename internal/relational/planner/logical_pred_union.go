// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// SemanticAnalyzer.java, LogicalOperator.java, CountValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"errors"

	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
	recordlayer "fdb.dev/pkg/recordlayer"
	"google.golang.org/protobuf/reflect/protoreflect"
)

func (v *PlanVisitor) buildLogicalPlanForUnion(setQ *antlrgen.SetQueryContext, allowDistinct bool) (logical.LogicalOperator, error) {
	md := v.md
	if setQ == nil {
		return nil, nil
	}
	distinct := false
	if setQ.ALL() == nil {
		if !allowDistinct {
			return nil, api.NewError(api.ErrCodeUnsupportedQuery, "only UNION ALL is supported")
		}
		distinct = true
	}
	left, err := v.visitUnionBranch(setQ.GetLeft())
	if err != nil {
		return nil, err
	}

	// The grammar attaches a trailing ORDER BY / LIMIT / OFFSET to
	// the rightmost simpleTable. For a UNION, those clauses apply to
	// the combined result (SQL standard), NOT to the right branch
	// alone. Strip them from the right branch before building (so
	// column validation doesn't reject LEFT-branch column names
	// against the right table) and lift them to wrap the whole UNION.
	var lifted unionLiftedClauses
	var right logical.LogicalOperator
	right, lifted, err = v.buildUnionRightBranchStrippingOrderBy(setQ.GetRight())
	if err != nil {
		return nil, err
	}
	if left == nil || right == nil {
		return nil, nil
	}

	// Legacy fallback: if the right branch's sort wasn't stripped at
	// the selectQuery level (e.g. nested UNION), peel it off the
	// logical plan tree.
	if len(lifted.sortKeys) == 0 {
		if s, ok := right.(*logical.LogicalSort); ok {
			lifted.sortKeys = s.Keys
			right = s.Input
		} else if p, ok := right.(*logical.LogicalProject); ok {
			if s, ok := p.Input.(*logical.LogicalSort); ok {
				lifted.sortKeys = s.Keys
				p.Input = s.Input
			}
		}
	}

	inputs := []logical.LogicalOperator{left, right}
	if innerUnion, ok := left.(*logical.LogicalUnion); ok && !innerUnion.Distinct {
		inputs = append(append([]logical.LogicalOperator(nil), innerUnion.Inputs...), right)
	}
	if err := validateUnionColumnCounts(inputs); err != nil {
		return nil, err
	}
	if err := validateUnionColumnTypes(inputs, md); err != nil {
		return nil, err
	}
	if len(lifted.sortKeys) > 0 {
		liftedSort := &logical.LogicalSort{Keys: lifted.sortKeys}
		if err := validateUnionOrderByColumns(liftedSort, inputs[0], lifted.orderBy, md, &v.cteProducers); err != nil {
			return nil, err
		}
	}
	var result logical.LogicalOperator = logical.NewUnion(inputs, distinct)
	if len(lifted.sortKeys) > 0 {
		result = logical.NewSort(result, lifted.sortKeys)
	}
	if lifted.limit >= 0 || lifted.offset > 0 {
		result = logical.NewLimit(result, lifted.limit, lifted.offset)
	}
	return result, nil
}

// unionLiftedClauses holds ORDER BY / LIMIT / OFFSET stripped from a
// UNION's right branch so the caller can re-attach them to the
// combined result.
type unionLiftedClauses struct {
	sortKeys []logical.SortKey
	orderBy  []orderByClause
	limit    int64 // <0 means no limit
	offset   int64
}

func (v *PlanVisitor) visitUnionBranch(body antlrgen.IQueryExpressionBodyContext) (logical.LogicalOperator, error) {
	if prepared := v.preparedQueryBodies[body]; prepared != nil {
		return prepared, nil
	}
	if term, ok := body.(*antlrgen.QueryTermDefaultContext); ok {
		if paren, ok := term.QueryTerm().(*antlrgen.ParenthesisQueryContext); ok {
			if inner := paren.Query(); inner != nil {
				return v.buildCTEBodyQuery(inner)
			}
			return nil, nil
		}
	}
	return v.VisitQueryBody(body)
}

// classifySelectBlock classifies one SELECT block against the exact source scope
// of an ordinary SELECT: the derived sources are built first, so a star over them
// has its columns, and the star expander is made when GROUP BY, a positional
// ORDER BY or a star beside other items needs the visible width. The unparenthesized
// right leg of a UNION and the body of an INSERT … SELECT classify through it.
func (v *PlanVisitor) classifySelectBlock(simpleTable *antlrgen.SimpleTableContext) (*selectQuery, error) {
	fs, err := parseFromSource(simpleTable)
	if err != nil {
		return nil, err
	}
	fs.enclosingScope = v.enclosingScope
	v.assignDerivedSourceBindings(fs)
	if err := v.prepareDerivedSourceBodies(fs); err != nil {
		return nil, err
	}
	var expandStar starExpander
	if simpleTable.GroupByClause() != nil || hasPositionalOrderBy(simpleTable) || hasMixedSelectStar(simpleTable) {
		expandStar = starExpanderFor(fs, v.md, v.templateName, v.cteScopes, v.enclosingScope)
	}
	cls, err := classifySelectElements(simpleTable, expandStar)
	if err != nil {
		return nil, err
	}
	v.moveCorrelatedGroupColumns(cls, fs, simpleTable, expandStar)
	sq := selectQueryFromClassification(cls, fs)
	if sq.limit, sq.offset, err = parseLimitClause(simpleTable); err != nil {
		return nil, err
	}
	return sq, nil
}

func (v *PlanVisitor) buildUnionRightBranchStrippingOrderBy(body antlrgen.IQueryExpressionBodyContext) (logical.LogicalOperator, unionLiftedClauses, error) {
	qtd, ok := body.(*antlrgen.QueryTermDefaultContext)
	if !ok {
		op, err := v.visitUnionBranch(body)
		return op, unionLiftedClauses{limit: -1}, err
	}
	simpleTable, ok := qtd.QueryTerm().(*antlrgen.SimpleTableContext)
	if !ok {
		op, err := v.visitUnionBranch(body)
		return op, unionLiftedClauses{limit: -1}, err
	}
	// Positional ORDER over stars needs its visible width before clauses lift.
	sq, err := v.classifySelectBlock(simpleTable)
	if err != nil {
		return nil, unionLiftedClauses{limit: -1}, err
	}

	var lifted unionLiftedClauses
	lifted.limit = -1

	// Save and strip ORDER BY.
	if len(sq.orderBy) > 0 {
		lifted.orderBy = append([]orderByClause(nil), sq.orderBy...)
		for _, ob := range sq.orderBy {
			e := ob.colName
			if e == "" && ob.rawExpr != nil {
				e = canonicalTextOf(ob.rawExpr)
			}
			dir := logical.SortAsc
			if !ob.ascending {
				dir = logical.SortDesc
			}
			nullsFirst := ob.ascending
			if ob.nullsFirst != nil {
				nullsFirst = *ob.nullsFirst
			}
			// Carry the SELECT-list position for a POSITIONAL key: the ordinal
			// binds to the union OUTPUT slot (a Go extension — live-probed Java
			// 4.12.11.0 has NO positional ORDER BY at all, and attaches a
			// trailing ORDER BY to the RIGHT LEG ONLY, not the combined union;
			// Go deliberately implements the SQL-standard combined-result
			// semantics, see union_columns.yaml). Without Pos the key's TEXT
			// resolves against the RIGHT leg's spelling and then fails the
			// LEFT-leg name validation when the legs spell the position
			// differently (`SELECT '2024', … UNION ALL SELECT '2025', …
			// ORDER BY 1`). RFC-180.
			lifted.sortKeys = append(lifted.sortKeys, logical.SortKey{
				Expr:       e,
				Pos:        ob.pos,
				Dir:        dir,
				NullsFirst: nullsFirst,
				BareRef:    ob.bareRef,
				Bare:       ob.bare,
				Qualifier:  ob.qualifier,
				Qualified:  ob.qualified,
				Segs:       append([]string(nil), ob.segs...),
			})
		}
		sq.orderBy = nil
	}

	// Save and strip LIMIT/OFFSET. This is the rightmost simpleTable of an
	// UNPARENTHESIZED union (e.g. `… UNION ALL SELECT … ORDER BY id LIMIT n`),
	// whose trailing ORDER BY/LIMIT applies to the COMBINED result, NOT the
	// right branch alone (SQL standard). extractFromSimpleTable now populates
	// sq.limit/sq.offset, so we lift those and RESET them on the branch to
	// avoid double-applying the clause to the right branch (RFC-128). A
	// parenthesized right branch never reaches here — it is a
	// ParenthesisQueryContext, handled by the !ok path above, which keeps the
	// branch's own LIMIT inside.
	if sq.limit >= 0 || sq.offset > 0 {
		lifted.limit = sq.limit
		lifted.offset = sq.offset
		sq.limit = -1
		sq.offset = 0
	}

	if fn := findUnsupportedFunctionInSelectQuery(sq); fn != "" {
		return nil, lifted, api.NewError(api.ErrCodeUnsupportedQuery, "Unsupported operator "+fn)
	}
	op, err := v.buildLogicalPlanForSelect(sq)
	if err != nil {
		return nil, lifted, err
	}
	if err := v.rejectUnionOrderByUnknownSource(sq, lifted.orderBy); err != nil {
		return nil, lifted, err
	}
	return op, lifted, nil
}

// rejectUnionOrderByUnknownSource reports an ORDER BY key of an unparenthesized
// UNION whose qualifier names no source of the right leg. The grammar attaches the
// clause to the last SELECT, so Java resolves it in that leg's scope, after the
// leg's select list; the lifted key is otherwise matched on its bare name alone.
func (v *PlanVisitor) rejectUnionOrderByUnknownSource(sq *selectQuery, authored []orderByClause) error {
	resolver := buildSelectScope(sq, v.md, v.templateName, singleSourceQueryBlockCTEScopes(sq, v.cteScopes, v.cteOnScopes))
	if resolver == nil {
		return nil
	}
	for _, ob := range authored {
		if !ob.qualified || ob.bare == "" {
			continue
		}
		_, err := resolver.ResolveIdentifierPath(colRefIdentifiers(ob.bare, ob.qualifier, ob.qualified, ob.segs))
		var srcNotFound *semantic.SourceNotFoundError
		if errors.As(err, &srcNotFound) {
			return unknownSourceError(srcNotFound)
		}
	}
	return nil
}

// validateUnionColumnCounts checks that all UNION branches project the
// same number of columns. Matches Java's SemanticAnalyzer.validateUnionTypes
// column-count check (ErrorCode.UNION_INCORRECT_COLUMN_COUNT / 42F64).
func validateUnionColumnCounts(inputs []logical.LogicalOperator) error {
	if len(inputs) < 2 {
		return nil
	}
	firstCount := countProjectionColumns(inputs[0])
	if firstCount < 0 {
		return nil
	}
	for i := 1; i < len(inputs); i++ {
		c := countProjectionColumns(inputs[i])
		if c < 0 {
			continue
		}
		if c != firstCount {
			return api.NewErrorf(api.ErrCodeUnionIncorrectColumnCount,
				"UNION legs do not have the same number of columns")
		}
	}
	return nil
}

func countProjectionColumns(op logical.LogicalOperator) int {
	if op == nil {
		return -1
	}
	if proj, ok := op.(*logical.LogicalProject); ok {
		return len(proj.Projections)
	}
	for _, ch := range op.Children() {
		if n := countProjectionColumns(ch); n >= 0 {
			return n
		}
	}
	if scan, ok := op.(*logical.LogicalScan); ok {
		_ = scan
		return -1
	}
	return -1
}

func validateUnionOrderByColumns(sort *logical.LogicalSort, leftBranch logical.LogicalOperator, authored []orderByClause, md *recordlayer.RecordMetaData, ctes *logical.CTERegistry) error {
	// Output labels are a property of the branch, not of an optional project.
	// The same contract covers scans, joins, CTEs and explicit projections.
	labels, err := query.ExactLogicalOutputLabels(leftBranch, md, ctes)
	if err != nil {
		return err
	}
	leftOrdinals := make(map[string]int, len(labels))
	matches := make(map[string]int, len(labels))
	for i, label := range labels {
		if label == "" {
			continue
		}
		key := label
		matches[key]++
		if _, exists := leftOrdinals[key]; !exists {
			leftOrdinals[key] = i
		}
	}

	for i := range sort.Keys {
		k := &sort.Keys[i]
		if k.Expr == "" {
			continue
		}
		// A POSITIONAL key binds to the union OUTPUT slot by ordinal — its
		// Expr carries the RIGHT leg's rendering of that slot (where the
		// parser resolved it), which legitimately differs from the left
		// leg's spelling. In-range is guaranteed upstream
		// (resolveSelectListPosition errors out-of-range) plus the union's
		// equal-column-count validation. RFC-180.
		if k.Pos > 0 {
			continue
		}
		bareName := k.Expr
		if k.Bare != "" {
			// Structured bare segment — never a last-dot split of the
			// rendering (a delimited identifier may contain a literal dot).
			bareName = k.Bare
		}
		count := matches[bareName]
		ordinal := leftOrdinals[bareName]
		if count == 0 {
			// Record metadata can publish raw protobuf field names rather
			// than SQL-normalized labels. Retain that relaxed lookup only
			// after exact identity fails: quoted x and X are distinct slots.
			for label, n := range matches {
				if unicode15.EqualFold(label, bareName) {
					count += n
					ordinal = leftOrdinals[label]
				}
			}
		}
		if count > 1 {
			return api.NewErrorf(api.ErrCodeAmbiguousColumn, "Ambiguous reference %s", bareName)
		}
		if count == 0 {
			return api.NewErrorf(api.ErrCodeUndefinedColumn,
				"column %q not found in UNION result columns", k.Expr)
		}
		// Pos is the existing exact union-output ordinal carrier. The key is
		// no longer a name consumer after this validation point.
		k.Pos = ordinal + 1
	}
	return validateNamedSortColumns(&selectQuery{selectClassification: selectClassification{orderBy: authored}})
}

func validateUnionColumnTypes(inputs []logical.LogicalOperator, md *recordlayer.RecordMetaData) error {
	if md == nil || len(inputs) < 2 {
		return nil
	}
	firstTypes := resolveProjectionTypes(inputs[0], md)
	if firstTypes == nil {
		return nil
	}
	for i := 1; i < len(inputs); i++ {
		otherTypes := resolveProjectionTypes(inputs[i], md)
		if otherTypes == nil {
			continue
		}
		n := len(firstTypes)
		if len(otherTypes) < n {
			n = len(otherTypes)
		}
		for j := 0; j < n; j++ {
			if firstTypes[j] == 0 || otherTypes[j] == 0 {
				continue
			}
			lCat := unionTypeCategory(firstTypes[j])
			rCat := unionTypeCategory(otherTypes[j])
			if lCat == 0 || rCat == 0 {
				continue
			}
			if lCat != rCat {
				return api.NewErrorf(api.ErrCodeUnionIncompatibleColumns,
					"Incompatible column types in UNION legs")
			}
		}
	}
	return nil
}

func unionTypeCategory(k protoreflect.Kind) int {
	switch k {
	case protoreflect.BoolKind:
		return 1
	case protoreflect.Int32Kind, protoreflect.Sint32Kind, protoreflect.Sfixed32Kind,
		protoreflect.Uint32Kind, protoreflect.Fixed32Kind,
		protoreflect.Int64Kind, protoreflect.Sint64Kind, protoreflect.Sfixed64Kind,
		protoreflect.Uint64Kind, protoreflect.Fixed64Kind,
		protoreflect.FloatKind, protoreflect.DoubleKind:
		return 2
	case protoreflect.StringKind:
		return 3
	case protoreflect.BytesKind:
		return 4
	case protoreflect.EnumKind:
		return 5
	case protoreflect.MessageKind, protoreflect.GroupKind:
		return 6
	}
	return 0
}

func findScanTable(op logical.LogicalOperator) string {
	for cur := op; cur != nil; {
		if scan, ok := cur.(*logical.LogicalScan); ok {
			return scan.Table
		}
		ch := cur.Children()
		if len(ch) != 1 {
			return ""
		}
		cur = ch[0]
	}
	return ""
}
