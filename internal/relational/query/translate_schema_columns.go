// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// LogicalOperator.java, FieldValue.java, NumericAggregationValue.java,
// and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package query

import (
	"strings"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/unicode15"
)

// legColumns derives the OUTPUT columns of a logical sub-plan as the field set
// its row carries when consumed as a join leg (RFC-077 7.6 Option B): a leg
// that is itself a join exposes already-qualified (dotted) names that a parent
// propagates verbatim (the nested-join rule, inlined at the LogicalJoin arm —
// the retired name-model producer's exact dotted naming, kept as a direct
// derivation).
//
// Per-shape derivation (mirrors Option B's legOutputColumns):
//   - LogicalScan      → the table's bare columns from metadata (tableColumns).
//   - LogicalFilter    → its inner's columns (a filter is row-shape-preserving).
//   - LogicalLimit     → its inner's columns (limit is row-shape-preserving).
//   - LogicalJoin      → the field set of the join's anchored RC over its two
//     legs (qualified ALIAS.COL + bare-unique, dotted-propagated).
//   - LogicalProject   → the projected column names (the SELECT list).
//   - anything else (aggregate / distinct / union / cte / subquery) → nil.
//
// Returns nil whenever any required source is unavailable (no md, an unresolvable
// table, an unsupported shape) — the seed site (buildJoinResultValue) then treats
// the join as untranslatable (the retired opaque seed fallback is gone). The Field
// types are best-effort (UnknownType for derived shapes); only the NAMES are
// load-bearing for name-based resolution.
func (t *cascadesTranslator) legColumns(tc translateCtx, op logical.LogicalOperator) []values.Field {
	switch o := op.(type) {
	case *logical.LogicalSingleton:
		return []values.Field{}
	case *logical.LogicalInlineValues:
		return t.legInlineValuesColumns(o)
	case *logical.LogicalScan:
		return t.legScanColumns(tc, o)
	case *logical.LogicalFilter:
		return t.legColumns(tc, o.Input)
	case *logical.LogicalLimit:
		return t.legColumns(tc, o.Input)
	case *logical.LogicalJoin:
		return t.legJoinColumns(tc, o)
	case *logical.LogicalProject:
		return t.legProjectColumns(o)
	case *logical.LogicalUnnest:
		return legUnnestColumns(o)
	case *logical.LogicalSort:
		// Row-shape-preserving: the sort's output columns are its inner's.
		return t.legColumns(tc, o.Input)
	case *logical.LogicalDistinct:
		// Row-shape-preserving: DISTINCT does not change the column set.
		return t.legColumns(tc, o.Input)
	case *logical.LogicalUnion:
		return t.unionOutputColumns(tc, o)
	case *logical.LogicalAggregate:
		// Output columns = the GROUP BY keys followed by the aggregate output
		// column names (alias when present, else the aggregate text), mirroring
		// extractOutputColumns / the former column derivation.
		return t.aggregateOutputColumns(tc, o)
	case *logical.LogicalCTE:
		return t.legCTEColumns(tc, o)
	default:
		// Subquery / Explode / DML and other non-row-producing shapes are not
		// column-derivable here → nil. A join seed with a non-derivable leg is
		// untranslatable (the opaque-merge fallback was retired in RFC-077 7.6);
		// every production query reaches a derivable leg shape (proven no-fallback).
		return nil
	}
}

// derivedOutputColumns derives a logical sub-plan's OUTPUT columns as a
// values.Field list (RFC-077 7.6) for shapes that define a column SCHEMA but
// are not themselves a join leg's quantifier source — used for CTE/derived-table
// bodies. It mirrors legColumns for the row-shape-preserving / project / aggregate
// shapes but, for a Project, returns the projected column NAMES (the body's
// output schema) so the CTE leg's columns match what the body flows. Returns nil
// for an underivable shape.
func (t *cascadesTranslator) derivedOutputColumns(tc translateCtx, op logical.LogicalOperator) []values.Field {
	switch o := op.(type) {
	case *logical.LogicalSingleton:
		return []values.Field{}
	case *logical.LogicalProject:
		return t.derivedProjectColumns(o)
	case *logical.LogicalAggregate:
		return t.aggregateOutputColumns(tc, o)
	case *logical.LogicalDistinct:
		return t.derivedOutputColumns(tc, o.Input)
	case *logical.LogicalSort:
		return t.derivedOutputColumns(tc, o.Input)
	case *logical.LogicalLimit:
		return t.derivedOutputColumns(tc, o.Input)
	case *logical.LogicalFilter:
		return t.derivedOutputColumns(tc, o.Input)
	case *logical.LogicalUnion:
		return t.unionOutputColumns(tc, o)
	case *logical.LogicalInlineValues:
		return t.legColumns(tc, o)
	case *logical.LogicalScan:
		return t.legColumns(tc, o)
	case *logical.LogicalJoin:
		return t.legColumns(tc, o)
	case *logical.LogicalCTE:
		return t.derivedCTEColumns(tc, o)
	}
	return nil
}

// legInlineValuesColumns derives the columns of an inline VALUES leg.
func (t *cascadesTranslator) legInlineValuesColumns(o *logical.LogicalInlineValues) []values.Field {
	exact, err := exactLogicalResultTypeFor(o, t.md, t.forDDL)
	if err != nil {
		return nil
	}
	row, ok := exact.(*values.RecordType)
	if !ok {
		return nil
	}
	return append([]values.Field(nil), row.Fields...)
}

// legScanColumns derives the columns of a scan leg: a table, or the CTE it resolves to.
func (t *cascadesTranslator) legScanColumns(tc translateCtx, o *logical.LogicalScan) []values.Field {
	producer := logical.ResolveScan(o, t.cteScope)
	if producer == nil {
		return t.tableColumns(o.Table)
	}
	if cols, ok := t.cteColumnsScope[producer]; ok {
		return cols
	}
	if row, ok := t.recursiveProducerRows[producer]; ok {
		return row.Fields
	}
	var cols []values.Field
	t.inCTEDefiningScope(producer, func() {
		body := producer.Body()
		if producer.Recursive() {
			if typ, err := LogicalResultTypeAfterUnionPromotionWithCTEs(o, t.md, nil); err == nil {
				if row, ok := typ.(*values.RecordType); ok {
					cols = row.Fields
				}
			}
			return
		}
		if starCols, star := t.derivedBodyStarOrdinalLeg(tc, body); star {
			cols = starCols
		} else {
			cols = t.derivedOutputColumns(tc, body)
		}
		if aliases := producer.ColumnAliases(); len(aliases) > 0 && len(aliases) == len(cols) {
			cols = append([]values.Field(nil), cols...)
			for i, alias := range aliases {
				cols[i].Name = alias
			}
		}
	})
	return cols
}

// legJoinColumns derives the qualified columns of a join leg over its two legs.
func (t *cascadesTranslator) legJoinColumns(tc translateCtx, o *logical.LogicalJoin) []values.Field {
	left, right := o.Left, o.Right
	if o.Kind == logical.JoinRight {
		left, right = right, left
	}
	leftCols := t.legColumns(tc, left)
	rightCols := t.legColumns(tc, right)
	if leftCols == nil || rightCols == nil {
		return nil
	}
	leftAlias := sourceAlias(left)
	rightAlias := sourceAlias(right)
	if leftAlias == "" || rightAlias == "" {
		return nil
	}
	// A join leg exposes ONLY its already-qualified (DOTTED) columns to a parent
	// — the SOURCE-ACCURATE per-table forms (O.ID, C.PRICE, …): a bare column
	// qualifies as UPPER(ALIAS).UPPER(COL); an already-dotted column (a nested
	// join leg's exposed name) propagates VERBATIM with no re-qualification —
	// the retired anchored-RC producer's exact dotted naming rule
	// (NewAnchoredJoinRecord), kept as a direct derivation. Bare names must NOT
	// propagate: a parent re-qualifies a propagated bare under
	// sourceAlias(join)=right-leg, and a name from the right leg then collides
	// with its verbatim dotted key (NewRecordConstructorValue would suffix it
	// "_2" — a spurious key the opaque merge never produces). A buried column is
	// referenced via its dotted form after PartitionSelectRule rebasing, never
	// bare. (RFC-077 7.6 — the unique-bare
	// concern is pinned by TestFDB_NestedJoinUnqualifiedProjection.)
	var fields []values.Field
	for _, leg := range []struct {
		alias string
		cols  []values.Field
	}{{leftAlias, leftCols}, {rightAlias, rightCols}} {
		prefix := unicode15.ToUpperString(leg.alias) + "."
		for _, c := range leg.cols {
			name := unicode15.ToUpperString(c.Name)
			if !strings.Contains(c.Name, ".") {
				name = prefix + name
			}
			// Phase D: the rename is name-only — the child leg's
			// FLOWED type rides through (typed at the scan base from
			// the proto descriptors).
			fields = append(fields, values.Field{Name: name, FieldType: c.FieldType, Ordinal: len(fields)})
		}
	}
	return fields
}

// legProjectColumns derives the columns of a projection leg.
func (t *cascadesTranslator) legProjectColumns(o *logical.LogicalProject) []values.Field {
	if len(o.Projections) == 0 {
		return []values.Field{}
	}
	// A machinery projection can be positional: aggregate/output-strip
	// projections deliberately leave ProjectedValues nil and state their
	// source slots through AggregateOutputOrdinals or InputOrdinals.  Those
	// nil values do not mean that the output type is unknown.  Ask the same
	// exact whole-object authority used by derivedOutputColumns before
	// falling back to an individual projected Value.  Correlated-scalar
	// seeds consume this path after materialising a grouped/global aggregate;
	// laundering its one exact slot to UNKNOWN makes the ordinal seed decline
	// even though the projection has a complete positional contract.
	var exactFields []values.Field
	if exactType, err := exactLogicalResultTypeFor(o, t.md, t.forDDL); err == nil {
		if recordType, ok := exactType.(*values.RecordType); ok && len(recordType.Fields) == len(o.Projections) {
			exactFields = recordType.Fields
		}
	}
	fields := make([]values.Field, len(o.Projections))
	for i := range o.Projections {
		name := o.Projections[i]
		if i < len(o.Aliases) && o.Aliases[i] != "" {
			name = o.Aliases[i]
		}
		// Phase D: an exact positional output or resolved projection carries
		// its own type; only a genuinely unresolved projection stays Unknown.
		ft := values.Type(values.UnknownType)
		if len(exactFields) == len(o.Projections) {
			ft = exactFields[i].FieldType
		} else if i < len(o.ProjectedValues) && o.ProjectedValues[i] != nil {
			if vt := o.ProjectedValues[i].Type(); vt != nil {
				ft = vt
			}
		}
		fields[i] = values.Field{Name: name, FieldType: ft, Ordinal: i}
	}
	return fields
}

// legUnnestColumns derives the columns of a lateral unnest leg.
func legUnnestColumns(o *logical.LogicalUnnest) []values.Field {
	// A lateral unnest leg exposes its AS-bound element column (and, with
	// ordinality, the AT-bound ordinal). The element/ordinal types are
	// best-effort (UnknownType) — only the NAMES are load-bearing for
	// name-based resolution by a parent join's anchored RC. RFC-142.
	var cols []values.Field
	if o.Alias != "" {
		cols = append(cols, values.Field{Name: unicode15.ToUpperString(o.Alias), FieldType: values.UnknownType, Ordinal: len(cols)})
	}
	if o.AtAlias != "" {
		cols = append(cols, values.Field{Name: unicode15.ToUpperString(o.AtAlias), FieldType: values.NotNullInt, Ordinal: len(cols)})
	}
	return cols
}

// legCTEColumns derives the columns of a CTE-wrapped derived table leg.
func (t *cascadesTranslator) legCTEColumns(tc translateCtx, o *logical.LogicalCTE) []values.Field {
	// A CTE-wrapped derived table used as a JOIN LEG (e.g. FROM a,
	// (SELECT …) b): translateCTE registers the body under the CTE name and
	// translates Main (a pass-through Scan of the name), so the leg's output
	// columns ARE the body's output columns — renamed by ColumnAliases when
	// present (WITH b(x,y) AS …), exactly as translateCTE wraps the body in a
	// renaming Project. A recursive CTE leg is not column-derivable here → nil
	// (the leg cannot anchor; the opaque-merge fallback was retired).
	if o.Recursive() {
		return nil
	}
	if len(o.ColumnAliases()) > 0 {
		// A column-alias list RENAMES the body's output; it does not erase
		// what those columns ARE. Carry the body's own field types under the
		// new names when the widths agree — an UnknownType here makes the
		// leg inexact, which is enough for the ordinalization gate to
		// decline the whole join.
		fields := make([]values.Field, len(o.ColumnAliases()))
		for i, name := range o.ColumnAliases() {
			fields[i] = values.Field{Name: name, FieldType: values.UnknownType, Ordinal: i}
		}
		bodyFields := t.derivedOutputColumns(tc, o.Body())
		if len(bodyFields) == 0 {
			if starCols, star := t.derivedBodyStarOrdinalLeg(tc, o.Body()); star {
				bodyFields = starCols
			}
		}
		if len(bodyFields) == len(fields) {
			for i := range fields {
				if bodyFields[i].FieldType != nil {
					fields[i].FieldType = bodyFields[i].FieldType
				}
			}
		}
		return fields
	}
	// A star-admitted unnest body (the derived-table twin `FROM (SELECT *
	// FROM t, t.arr AS x) AS s`) normalizes to the bare projection of its
	// boundary labels when the registered body translates (translateScan);
	// its leg schema is those labels.
	if starCols, star := t.derivedBodyStarOrdinalLeg(tc, o.Body()); star {
		return starCols
	}
	return t.derivedOutputColumns(tc, o.Body())
}

// derivedProjectColumns derives the output columns of a projection body.
func (t *cascadesTranslator) derivedProjectColumns(o *logical.LogicalProject) []values.Field {
	if len(o.Projections) == 0 {
		return []values.Field{}
	}
	// Prefer the projection's exact whole-object authority. In particular,
	// machinery projections may carry InputOrdinals with intentionally nil
	// ProjectedValues; deriving their fields from the input row keeps a
	// derived/CTE unnest collection executable instead of laundering it back
	// to UNKNOWN at this boundary.
	var exactFields []values.Field
	if exactType, err := exactLogicalResultTypeFor(o, t.md, t.forDDL); err == nil {
		if recordType, ok := exactType.(*values.RecordType); ok && len(recordType.Fields) == len(o.Projections) {
			exactFields = recordType.Fields
		}
	}
	fields := make([]values.Field, len(o.Projections))
	for i := range o.Projections {
		name := o.Projections[i]
		if len(exactFields) == len(o.Projections) {
			// The exact type's names ARE the runtime row: the record
			// constructor's name for every slot, qualified datum key and
			// name-addressability suffix included. The rules below derive
			// a name only for a projection the exact derivation could not
			// type.
			name = exactFields[i].Name
		} else if i < len(o.Aliases) && o.Aliases[i] != "" {
			name = o.Aliases[i]
		} else if dot := strings.LastIndexByte(name, '.'); dot >= 0 {
			// A qualified-but-unaliased passthrough (`SELECT t.arr FROM t`)
			// flows under the BARE column name — the resolver emits the
			// verbatim OUTPUT attribute (col.Id.Name(), qualifier-free), so
			// the runtime slot is keyed bare. This is the legacy name-only
			// fallback; a typed or ordinal projection uses exactFields above,
			// preserving its actual runtime field names.
			name = name[dot+1:]
		}
		fieldType := values.Type(values.UnknownType)
		if len(exactFields) == len(o.Projections) {
			fieldType = exactFields[i].FieldType
		} else if i < len(o.ProjectedValues) && o.ProjectedValues[i] != nil && o.ProjectedValues[i].Type() != nil {
			// A partially built name-only projection may not yet have a complete
			// result type. Preserve exact per-slot authority where it exists;
			// unresolved slots remain UNKNOWN and are rejected at executable
			// ingress rather than guessed.
			fieldType = o.ProjectedValues[i].Type()
		}
		fields[i] = values.Field{Name: name, FieldType: fieldType, Ordinal: i}
	}
	// The runtime row this layout describes is the projection's own
	// RecordConstructorValue, whose repeated names carry the
	// name-addressability suffix (values.DedupFieldNames). A layout stated
	// verbatim — [G G] for `SELECT g, SUM(v) AS g` — is a different ordinal
	// domain from the row the executor binds ([G G_2]); the seed's baked
	// read of slot 1 then declined the ordinal and fell back to a by-name
	// read, which answered the FIRST G. Same rule, same names, one domain.
	names := make([]string, len(fields))
	for i := range fields {
		names[i] = fields[i].Name
	}
	for i, name := range values.DedupFieldNames(names) {
		fields[i].Name = name
	}
	return fields
}

// derivedCTEColumns derives the output columns of a CTE reference.
func (t *cascadesTranslator) derivedCTEColumns(tc translateCtx, o *logical.LogicalCTE) []values.Field {
	// A derived-table / CTE reference used as a FROM source flows its
	// BODY's output columns, renamed by an explicit column-alias list
	// (`… AS d(a, b)`). An unnest over such an outer bakes its collection
	// against this layout.
	cols := t.derivedOutputColumns(tc, o.Body())
	if len(o.ColumnAliases()) == len(cols) {
		// Copy before renaming. legColumns hands back SHARED slices on two
		// arms — a pre-translated CTE's schema comes straight out of
		// cteColumnsScope, and a nested CTE body returns whatever its own
		// derivation returned — so renaming in place rewrites the schema the
		// translator will hand to the NEXT reader of that CTE. The rename is
		// this reference's alias list, not the definition's.
		//
		// ordinal_seed.go's legColumns caller already defends against the same
		// aliasing ("Copy-on-wrap: legColumns may hand back shared slices");
		// this is the arm that did not.
		renamed := make([]values.Field, len(cols))
		copy(renamed, cols)
		for i := range renamed {
			// Verbatim, and this is the SAME rule cteBoundRowType applies
			// to the same alias list. Two sites doing one job must not
			// spell it two ways: a fold here republished the CTE's columns
			// under names the row it wraps does not carry.
			renamed[i].Name = o.ColumnAliases()[i]
		}
		return renamed
	}
	// No alias list, so nothing is rewritten and the callee's slice is handed
	// straight back — which is the whole reason the arm above copies. Every
	// caller of derivedOutputColumns treats the result as READ-ONLY; a writer
	// added here must copy first, because legColumns' pre-translated-CTE arm
	// returns cteColumnsScope's own slice.
	return cols
}

// unionOutputColumns returns a UNION's output column schema for anchoring it as a
// join leg or derived table: SQL exposes the FIRST branch's names, and every
// branch is re-emitted onto that row by the translator itself (exactUnionResultRow
// / normalizeUnionLeg), by ordinal, whatever the branch's shape — projection, scan
// or aggregate. Nothing downstream re-derives a branch's names, so there is no
// branch shape this anchoring has to refuse (RFC-242). A gate used to sit here
// refusing mismatched-name aggregate branches because the executor's since-deleted
// position-remap could not re-key them; the translator's projection reads the
// branch's row by position and needs no key.
//
// Returns nil for no branches, an underivable first branch, or branches of
// differing width (the width check is the translator's, reported there as
// ErrCodeUnionIncorrectColumnCount; here it only declines the anchoring).
func (t *cascadesTranslator) unionOutputColumns(tc translateCtx, u *logical.LogicalUnion) []values.Field {
	if len(u.Inputs) == 0 {
		return nil
	}
	first := t.derivedOutputColumns(tc, u.Inputs[0])
	if first == nil {
		return nil
	}
	for _, br := range u.Inputs[1:] {
		if bc := t.derivedOutputColumns(tc, br); len(bc) != len(first) {
			return nil
		}
	}
	return first
}

// expressionOutputColumns derives the OUTPUT column names, in ordinal order, of
// a translated expression's row — the plan-time layout authority baked
// consumer references resolve flat references against (Java's
// FieldValue.ofFieldName against childValue.getResultType()).
//
// Names are VERBATIM. Two arms below folded, and a review pointed out that the
// fold was INERT — the sole consumer reads len() and never the names. That is a
// reason to convert it rather than to leave it: an inert fold under a doc
// promising name resolution is a fold that becomes live the first time someone
// takes the doc at its word.
//
// Coverage:
//   - GroupByExpression: [groupKeys..., aggregates...] via
//     GroupByOutputColumnNames (the aggregateCursor's emission order).
//   - LogicalUnion/RecursiveUnion: the FIRST leg's layout (legs are
//     positionally aligned by construction).
//   - Row-shape-preserving unaries (Filter/Sort/Limit/Distinct/Unique): peel.
//
// nil for every underivable shape — the caller leaves the reference lazy, a
// LOUD OrdinalResolutionError at eval, never a guessed slot.
func expressionOutputColumns(expr expressions.RelationalExpression) []string {
	for expr != nil {
		switch e := expr.(type) {
		case *expressions.GroupByExpression:
			return e.OutputColumnNames()
		case *expressions.SelectExpression:
			// A SELECT whose result value is a RECORD CONSTRUCTOR flows one
			// output column per RC field, named by the field (the RC is the
			// row authority — executeMap/computeResultLegs emit slots
			// in RC field order). A non-RC result value (a bare QOV
			// passthrough) has no derivable flat layout here.
			if rc, isRC := e.GetResultValue().(*values.RecordConstructorValue); isRC {
				names := make([]string, len(rc.Fields))
				for i, f := range rc.Fields {
					names[i] = f.Name
				}
				return names
			}
			return nil
		case *expressions.LogicalUnionExpression:
			qs := e.GetQuantifiers()
			if len(qs) == 0 || qs[0].GetRangesOver() == nil {
				return nil
			}
			return expressionOutputColumns(qs[0].GetRangesOver().Get())
		case *expressions.RecursiveUnionExpression:
			qs := e.GetQuantifiers()
			if len(qs) == 0 || qs[0].GetRangesOver() == nil {
				return nil
			}
			return expressionOutputColumns(qs[0].GetRangesOver().Get())
		case *expressions.TempTableInsertExpression:
			// A recursive-CTE leg is wrapped in a TempTableInsert; the insert
			// flows its input's rows unchanged, so the OUTPUT layout is the
			// input's — the leg projection ALREADY NORMALIZED to the CTE's
			// output schema (translateRecursiveCTE's normalizeLegToOutputColumns).
			// Without this passthrough an ORDER BY over a renamed recursive CTE
			// (`WITH RECURSIVE a(node, up) AS (...) SELECT node FROM a ORDER BY
			// node`) could not derive the layout and its key stayed UNBAKED —
			// loud at runtime under the ordinal model.
			if e.GetInner().GetRangesOver() == nil {
				return nil
			}
			expr = e.GetInner().GetRangesOver().Get()
		case *expressions.LogicalFilterExpression:
			if e.GetInner().GetRangesOver() == nil {
				return nil
			}
			expr = e.GetInner().GetRangesOver().Get()
		case *expressions.LogicalSortExpression:
			if e.GetInner().GetRangesOver() == nil {
				return nil
			}
			expr = e.GetInner().GetRangesOver().Get()
		case *expressions.LogicalLimitExpression:
			if e.GetInner().GetRangesOver() == nil {
				return nil
			}
			expr = e.GetInner().GetRangesOver().Get()
		case *expressions.LogicalDistinctExpression:
			if e.GetInner().GetRangesOver() == nil {
				return nil
			}
			expr = e.GetInner().GetRangesOver().Get()
		case *expressions.LogicalUniqueExpression:
			if e.GetInner().GetRangesOver() == nil {
				return nil
			}
			expr = e.GetInner().GetRangesOver().Get()
		case *expressions.FullUnorderedScanExpression:
			// The scan row conforms to the record's logical column order
			// (executor.PositionalTypeForDescriptor).
			if rt, isRT := e.GetFlowedType().(*values.RecordType); isRT && len(rt.Fields) > 0 {
				names := make([]string, len(rt.Fields))
				for i, f := range rt.Fields {
					names[i] = f.Name
				}
				return names
			}
			return nil
		default:
			return nil
		}
	}
	return nil
}

// projectionRefAt is the parse-tree segment triple for one projection slot, or
// the zero (uncaptured) triple. A short or absent ProjectionRefs reads as
// uncaptured for every slot it does not cover — a producer that has not been
// taught to carry segments must keep the behaviour it had.
func projectionRefAt(p *logical.LogicalProject, i int) logical.ColumnRef {
	if p == nil || i < 0 || i >= len(p.ProjectionRefs) {
		return logical.ColumnRef{}
	}
	return p.ProjectionRefs[i]
}
