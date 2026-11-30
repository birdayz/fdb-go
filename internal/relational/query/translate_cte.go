// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, FieldValue.java, NumericAggregationValue.java,
// and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package query

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/relapi"
)

func (t *cascadesTranslator) translateCTE(tc translateCtx, c *logical.LogicalCTE) expressions.RelationalExpression {
	logical.BindCTESources(c, t.cteScope)
	if c.Recursive() {
		var result expressions.RelationalExpression
		t.inCTEDefiningScope(c.CTEProducer, func() { result = t.translateRecursiveCTE(tc, c) })
		return result
	}
	return t.translateOp(tc, c.Main)
}

func (t *cascadesTranslator) cteTranslationBody(tc translateCtx, c *logical.CTEProducer) logical.LogicalOperator {
	body := c.Body()
	if len(c.ColumnAliases()) > 0 {
		origCols := extractOutputColumns(body)
		exactWidth := cteBodyWidthIsExact(body)
		if len(origCols) == 0 {
			// A nested WITH can end in a bare scan of its local CTE. Its
			// complete query still declares an exact row even though neither
			// the projection walk nor the catalog-only star walk sees it.
			if typ, err := exactLogicalResultTypeFor(body, t.md, t.forDDL); err == nil {
				if row, ok := typ.(*values.RecordType); ok {
					origCols = make([]string, len(row.Fields))
					for i, field := range row.Fields {
						origCols[i] = field.Name
					}
					exactWidth = true
				}
			}
		}
		starBodied := false
		if len(origCols) == 0 && !exactWidth {
			// A star-bodied CTE (`WITH c1(x, y, z) AS (SELECT * FROM t)`)
			// has NO final projection — the plan bottoms at the scan — so
			// extractOutputColumns sees nothing and the aliases were
			// silently dropped: `SELECT * FROM c1` came back labeled with
			// the TABLE's column names where Java labels X, Y, Z
			// (SemanticAnalyzer expands the star before the alias check;
			// cte.yamsql pins the labels). Expand the star from metadata
			// here, exactly like the executor will.
			origCols, starBodied = t.starBodyColumns(tc, body)
		}
		switch {
		case len(origCols) == len(c.ColumnAliases()):
			// The re-aliasing projection reads POSITIONALLY (baked
			// ordinals), not by name: CTE column lists are positional,
			// and duplicate body output labels (`SELECT id AS x, v AS x`)
			// would make both name-based reads bind the first slot,
			// silently duplicating its values.
			proj := logical.NewProject(body, origCols, c.ColumnAliases())
			proj.ProjectedValues = make([]values.Value, len(origCols))
			// No projection input quantifier exists in the logical layer. Carry
			// only the positional metadata; translateProject resolves it against
			// the real exact input quantifier before publishing any Value.
			proj.InputOrdinals = make([]int, len(origCols))
			for i := range origCols {
				proj.InputOrdinals[i] = i
			}
			body = proj
		case exactWidth || len(origCols) > 0 && starBodied:
			// The POINT-OF-TRUTH arity check (Java SemanticAnalyzer.
			// validateCteColumnAliases): the body is BUILT here, so its
			// output width is the real one — every shape (nested WITH,
			// lateral unnest, qualified stars, shadowed sources) validates
			// uniformly, with no parallel static width predictor to drift.
			// Silently skipping the aliases instead executed the CTE with
			// the mismatched list ignored. Rejection requires an exact
			// output width: an Aggregate root's extractOutputColumns is
			// its deduplicated internal layout,
			// which legitimately differs from the visible SELECT list
			// (`SELECT id, id … GROUP BY id` is 2 visible over 1 internal).
			t.setTranslateErr(api.NewErrorf(api.ErrCodeInvalidColumnReference,
				"cte query has %d column(s), however %d aliases defined",
				len(origCols), len(c.ColumnAliases())))
			return nil
		}
		// Unknown or inexact widths stay lenient — never reject a valid
		// query on an unmodeled shape.
	}
	return body
}

// Lazy producer work replaces the entire consumer environment. Captured
// absences and unrelated shadows are as significant as a same-name binding.
func (t *cascadesTranslator) inCTEDefiningScope(producer *logical.CTEProducer, fn func()) {
	previous := t.cteScope
	t.cteScope = previous.BodyScope(producer)
	defer func() { t.cteScope = previous }()
	fn()
}

// starBodyColumns expands the output columns of a projection-less CTE body —
// one that bottoms at a table scan through width-transparent operators — from
// the table's metadata, in declaration order. Returns (nil, false) when the
// body's bottom is not a resolvable scan (set operations, unnests, …), which
// keeps those shapes on the lenient no-rename path.
func (t *cascadesTranslator) starBodyColumns(tc translateCtx, op logical.LogicalOperator) ([]string, bool) {
	for {
		switch o := op.(type) {
		case *logical.LogicalDistinct:
			op = o.Input
		case *logical.LogicalSort:
			op = o.Input
		case *logical.LogicalLimit:
			op = o.Input
		case *logical.LogicalFilter:
			op = o.Input
		case *logical.LogicalScan:
			fields := t.legColumns(tc, o)
			if len(fields) == 0 {
				return nil, false
			}
			cols := make([]string, len(fields))
			for i, f := range fields {
				cols[i] = f.Name
			}
			return cols, true
		default:
			return nil, false
		}
	}
}

func extractOutputColumns(op logical.LogicalOperator) []string {
	switch o := op.(type) {
	case *logical.LogicalProject:
		// Per-slot alias preference: the OUTPUT name of an aliased
		// projection slot is the alias (`SELECT id AS x` outputs X, not
		// ID). Returning the underlying Projections handed translateCTE
		// stale source names — its re-aliasing projection then read ID
		// from a row shaped [X,Y] and failed ordinal resolution at
		// runtime.
		if len(o.Aliases) == len(o.Projections) {
			cols := make([]string, len(o.Projections))
			for i, proj := range o.Projections {
				if o.Aliases[i] != "" {
					cols[i] = o.Aliases[i]
				} else {
					cols[i] = proj
				}
			}
			return cols
		}
		return o.Projections
	case *logical.LogicalAggregate:
		var cols []string
		for _, k := range o.GroupKeys {
			cols = append(cols, k.Display)
		}
		for i, call := range o.Calls {
			if i < len(o.Aliases) && o.Aliases[i] != "" {
				cols = append(cols, o.Aliases[i])
			} else {
				cols = append(cols, call.CanonicalName())
			}
		}
		return cols
	case *logical.LogicalDistinct:
		return extractOutputColumns(o.Input)
	case *logical.LogicalSort:
		return extractOutputColumns(o.Input)
	case *logical.LogicalLimit:
		return extractOutputColumns(o.Input)
	case *logical.LogicalFilter:
		return extractOutputColumns(o.Input)
	case *logical.LogicalCTE:
		// A CTE carrier's output is its MAIN query's output — a nested-WITH
		// body (`c2(a) AS (WITH c3 … SELECT x FROM c3)`) wraps its SELECT in
		// LogicalCTE(c3, Main=SELECT). Without this arm the c2(a) column-alias
		// projection in translateCTE never applied (extractOutputColumns
		// returned nil ≠ len(aliases)) and c2's output kept the body's inner
		// spelling — a later `SELECT a FROM c2` died at runtime with an
		// ordinal-resolution error on the aliased name.
		return extractOutputColumns(o.Main)
	case *logical.LogicalUnion:
		// SQL exposes a set operation's FIRST branch's output names, so that is
		// the list a column-alias rename replaces. Without this arm a
		// union-bodied `WITH u(k,n) AS (… UNION ALL …)` found no columns to
		// rename, silently kept the branch's own labels, and the renamed
		// reference then disagreed with the row the CTE declares — a hard exact
		// type conflict at evaluation, not a cosmetic label.
		if len(o.Inputs) == 0 {
			return nil
		}
		return extractOutputColumns(o.Inputs[0])
	}
	return nil
}

// cteBodyWidthIsExact reports whether extractOutputColumns(op) is the
// body's VISIBLE output width (a projection root — possibly under
// row-preserving Sort/Limit/Filter/Distinct — lists the SELECT items
// one-to-one). Aggregate roots are NOT exact: their column list is the
// deduplicated internal grouping layout, which a SELECT list may read
// multiple times.
func cteBodyWidthIsExact(op logical.LogicalOperator) bool {
	switch o := op.(type) {
	case *logical.LogicalProject, *logical.LogicalSingleton:
		return true
	case *logical.LogicalDistinct:
		return cteBodyWidthIsExact(o.Input)
	case *logical.LogicalSort:
		return cteBodyWidthIsExact(o.Input)
	case *logical.LogicalLimit:
		return cteBodyWidthIsExact(o.Input)
	case *logical.LogicalFilter:
		return cteBodyWidthIsExact(o.Input)
	case *logical.LogicalCTE:
		return cteBodyWidthIsExact(o.Main)
	}
	return false
}

// ValidateCTEAliasArities walks the BUILT logical tree and applies the
// point-of-truth alias-arity check to EVERY LogicalCTE carrying column
// aliases — including CTEs that are never referenced (whose bodies
// translateCTE registers lazily and never descends into) and CTEs nested
// inside another CTE's body. Same exact-width rule as translateCTE's inline
// backstop; recursive CTEs are excluded (their seed/recursive arms have
// their own validation path).
func ValidateCTEAliasArities(op logical.LogicalOperator) error {
	logical.BindCTESources(op, logical.CTERegistry{})
	return validateCTEAliasAritiesInGraph(op, make(map[*logical.CTEProducer]bool))
}

func validateCTEAliasAritiesInGraph(op logical.LogicalOperator, producers map[*logical.CTEProducer]bool) error {
	if op == nil {
		return nil
	}
	if scan, ok := op.(*logical.LogicalScan); ok {
		if producer := scan.Source.Producer(); producer != nil && !producers[producer] {
			producers[producer] = true
			return validateCTEAliasAritiesInGraph(logical.NewCTEReference(producer, nil), producers)
		}
	}
	if c, ok := op.(*logical.LogicalCTE); ok {
		if len(c.ColumnAliases()) > 0 && !c.Recursive() {
			if origCols := extractOutputColumns(c.Body()); len(origCols) != len(c.ColumnAliases()) && cteBodyWidthIsExact(c.Body()) {
				return api.NewErrorf(api.ErrCodeInvalidColumnReference,
					"cte query has %d column(s), however %d aliases defined",
					len(origCols), len(c.ColumnAliases()))
			}
		}
	}
	for _, child := range op.Children() {
		if err := validateCTEAliasAritiesInGraph(child, producers); err != nil {
			return err
		}
	}
	// Attached subquery plans (EXISTS/scalar on filters, projections,
	// HAVING, ON) are not Children() — a CTE declared inside one escaped
	// the walk.
	for _, sub := range logical.AttachedPlans(op) {
		if err := validateCTEAliasAritiesInGraph(sub, producers); err != nil {
			return err
		}
	}
	return nil
}
