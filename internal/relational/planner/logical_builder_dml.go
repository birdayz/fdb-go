// Portions derived from FoundationDB Record Layer (LogicalOperator.java),
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package planner

import (
	"strings"

	"fdb.dev/internal/relational/functions"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/query/logical"
)

// buildLogicalPlanForDelete returns a LogicalDelete-rooted tree for
// a DELETE statement. Input is the parse-tree context; output wraps
// a LogicalScan(table) with an optional LogicalFilter (the WHERE).
// Returns nil on a malformed parse (missing table).
func buildLogicalPlanForDelete(del antlrgen.IDeleteStatementContext) logical.LogicalOperator {
	if del == nil || del.TableName() == nil {
		return nil
	}
	path := fullIDSegments(del.TableName().FullId())
	tableName := strings.Join(path, ".")
	var scan logical.LogicalOperator = logical.NewScan(tableName, "", path...)
	if w := del.WhereExpr(); w != nil {
		scan = logical.NewFilter(scan, canonicalTextOf(w))
	}
	op := logical.NewDelete(tableName, scan)
	op.TargetPath = path
	return op
}

// buildLogicalPlanForInsert returns a LogicalInsert-rooted tree for
// an INSERT statement. Two INSERT shapes:
//
//  1. `INSERT INTO t VALUES (…)` — Source is nil (values are not
//     represented as operators today). The rendered plan is just
//     `Insert(t[(col, col, …)])`.
//  2. `INSERT INTO t SELECT …` — Source is the nested SELECT's
//     logical plan when buildLogicalPlanForSelect succeeds.
//     Complex SELECT shapes (JOIN / CTE / …) cause the Source to
//     be nil, but the Insert node itself still renders.
//
// Returns nil on a malformed parse.
func buildLogicalPlanForInsert(ins antlrgen.IInsertStatementContext) logical.LogicalOperator {
	if ins == nil || ins.TableName() == nil {
		return nil
	}
	path := fullIDSegments(ins.TableName().FullId())
	tableName := strings.Join(path, ".")

	var cols []string
	if colCtx := ins.UidListWithNestingsInParens(); colCtx != nil {
		if ul := colCtx.UidListWithNestings(); ul != nil {
			for _, uw := range ul.AllUidWithNestings() {
				if uw == nil || uw.Uid() == nil {
					continue
				}
				cols = append(cols, functions.NormalizeIdentifier(uw.Uid().GetText()))
			}
		}
	}

	// INSERT … SELECT: try to build the inner SELECT's logical plan.
	// If the SELECT shape is out of the builder's scope the inner
	// plan is nil and the Insert renders without a Source subtree
	// (same behaviour as VALUES).
	var source logical.LogicalOperator
	if simpleTable := insertSelectSimpleTable(ins); simpleTable != nil {
		if sq, err := extractFromSimpleTable(simpleTable); err == nil {
			source = buildLogicalPlanForSelect(sq)
		}
	}

	op := logical.NewInsert(tableName, cols, source)
	op.TablePath = path
	return op
}

// insertSelectSimpleTable is the single SELECT block that is the body of an
// INSERT … SELECT, nil for VALUES and for a body that is a set operation or a
// parenthesized query.
func insertSelectSimpleTable(ins antlrgen.IInsertStatementContext) *antlrgen.SimpleTableContext {
	selCtx, ok := ins.InsertStatementValue().(*antlrgen.InsertStatementValueSelectContext)
	if !ok || selCtx.QueryExpressionBody() == nil {
		return nil
	}
	termDefault, ok := selCtx.QueryExpressionBody().(*antlrgen.QueryTermDefaultContext)
	if !ok {
		return nil
	}
	simpleTable, _ := termDefault.QueryTerm().(*antlrgen.SimpleTableContext)
	return simpleTable
}

// buildLogicalPlanForUpdate returns a LogicalUpdate-rooted tree for
// an UPDATE statement. SET assignments render as (col, expr-text)
// pairs; WHERE wraps the scan in a LogicalFilter. Returns nil on a
// malformed parse.
func buildLogicalPlanForUpdate(upd antlrgen.IUpdateStatementContext) logical.LogicalOperator {
	if upd == nil || upd.TableName() == nil {
		return nil
	}
	path := fullIDSegments(upd.TableName().FullId())
	tableName := strings.Join(path, ".")
	var scan logical.LogicalOperator = logical.NewScan(tableName, "", path...)
	if w := upd.WhereExpr(); w != nil {
		scan = logical.NewFilter(scan, canonicalTextOf(w))
	}
	var sets []logical.Assignment
	for _, el := range upd.AllUpdatedElement() {
		if el == nil || el.FullColumnName() == nil || el.Expression() == nil {
			continue
		}
		// The SET column's identifier, one normalized segment per uid from
		// the parse tree, never a dot split of the rendering (a delimited
		// identifier may contain a literal dot). Every segment is kept: a
		// leading one may qualify the column by the target, and trailing ones
		// name a field of a struct column (the catalog builder resolves them).
		uids := el.FullColumnName().FullId().AllUid()
		segments := make([]string, len(uids))
		for i, u := range uids {
			segments[i] = functions.NormalizeIdentifier(u.GetText())
		}
		sets = append(sets, logical.Assignment{
			Column:   strings.Join(segments, "."),
			Segments: segments,
			Expr:     strings.TrimSpace(canonicalTextOf(el.Expression())),
		})
	}
	op := logical.NewUpdate(tableName, sets, scan)
	op.TargetPath = path
	return op
}
