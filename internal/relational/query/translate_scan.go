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

	"google.golang.org/protobuf/reflect/protoreflect"

	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
	"fdb.dev/pkg/recordlayer"
)

// tableColumns returns a real table's columns (name + proto-derived type) from
// metadata, or nil when md is absent or the table can't be resolved. Field names
// are upper-cased to match the rest of the cascades layer's column naming. Used to
// source join-leg columns for the source-anchored join result value (RFC-077 7.6);
// it does NOT type the scan leaf.
func (t *cascadesTranslator) tableColumns(table string) []values.Field {
	if t.md == nil {
		return nil
	}
	rt := t.resolveRecordType(table)
	if rt == nil || rt.Descriptor == nil {
		return nil
	}
	protoFields := rt.Descriptor.Fields()
	fields := make([]values.Field, 0, protoFields.Len()+1)
	for i := 0; i < protoFields.Len(); i++ {
		fd := protoFields.Get(i)
		fields = append(fields, values.Field{
			Name:      values.FieldNameForProtoField(fd),
			FieldType: FieldTypeForFD(fd),
			Ordinal:   i,
		})
	}
	// The __ROW_VERSION pseudo-field extends every planner-facing base-table
	// layout when the metadata stores row versions and the descriptor does
	// not declare a REAL field of that name (Java:
	// RecordMetaData.getPlannerType → Type.Record.addPseudoFields,
	// RecordMetaData.java:732-739). The runtime row carries the matching
	// trailing slot (executor.FromStoredRecord), so a plan-time ordinal bound
	// here reads the version bytes at run time.
	if t.md.IsStoreRecordVersions() &&
		protoFields.ByName(protoreflect.Name(values.PseudoFieldRowVersion)) == nil {
		fields = append(fields, values.Field{
			Name:      values.PseudoFieldRowVersion,
			FieldType: values.NullableVersion,
			Ordinal:   protoFields.Len(),
		})
	}
	return fields
}

// storageName is the stored protobuf record-type name of a SQL table, Java's
// Type.Record.getStorageName (RFC-238 §7c): the plan tree names record types
// by it at the scan leaf and the DML targets. A table the metadata does not
// hold keeps its SQL name, and the caller's own resolution reports it.
func (t *cascadesTranslator) storageName(table string) string {
	if t.md == nil {
		return table
	}
	if rt := t.resolveRecordType(table); rt != nil {
		return rt.Name
	}
	return table
}

// resolveRecordType resolves a table name to its record type CASE-INSENSITIVELY.
// The SQL path upper-cases table names in the logical plan (Scan(ORDER)), but the
// metadata keys record types under their proto names (mixed case, e.g. "Order"),
// so a direct GetRecordType("ORDER") misses. The relational layer is
// case-insensitive (Java's SemanticAnalyzer resolves identifiers case-folded), so
// fall back to a case-insensitive scan when the exact lookup misses. Without this
// every real-table join seed fell back to the opaque merge — the columns were
// unreachable (RFC-077 7.6).
//
// The fallback picks the lexicographically-smallest matching proto name so the
// result is DETERMINISTIC even in the (metadata-invalid) case of two record types
// that differ only by case — map iteration order is not stable. In well-formed
// metadata proto names are unique, so at most one name matches and the order is moot.
func (t *cascadesTranslator) resolveRecordType(table string) *recordlayer.RecordType {
	if rt := t.md.GetRecordType(table); rt != nil {
		return rt
	}
	var bestName string
	var best *recordlayer.RecordType
	for name, rt := range t.md.RecordTypes() {
		if unicode15.EqualFold(name, table) && (best == nil || name < bestName) {
			bestName, best = name, rt
		}
	}
	return best
}

func (t *cascadesTranslator) translateScan(tc translateCtx, s *logical.LogicalScan) expressions.RelationalExpression {
	producer := logical.ResolveScan(s, t.cteScope)
	if producer != nil {
		if expr, ok := t.cteExprScope[producer]; ok {
			return expr
		}
		if ref := t.producerRefs[producer]; ref != nil {
			return ref.Get()
		}
		var result expressions.RelationalExpression
		t.inCTEDefiningScope(producer, func() {
			if producer.Recursive() {
				result = t.translateRecursiveCTE(tc, logical.NewCTEReference(producer, s))
				return
			}
			body := t.cteTranslationBody(tc, producer)
			if body == nil {
				return
			}
			// Star opaque ordinal leg: an ADMITTED projection-less
			// unnest body (`WITH S AS (SELECT * FROM t, t.arr AS x)`) NORMALIZES
			// to the explicit bare projection of its boundary labels — exactly
			// what the user would write by hand — so it translates as the
			// verified BARE-PROJECTED derived-boundary class. The wrapper's
			// block Select carries the boundary's labels; without
			// it the body's SelectExpression MERGES into a gated parent select
			// and the dissolved qualified reads fall into the name-model $m
			// partition machinery, which mis-serves them over the positional
			// row (loud ordinal -1 on duplicate labels; the unique-label cases
			// only resolved through the qualifier-strip fallback). The SAME
			// predicate gates the parent's opaque-leg admission
			// (ordinalEligible/clusterArity) and the boundary schema
			// (legColumns), so every consumer sees the projected row.
			toTranslate := body
			if starCols, star := t.derivedBodyStarOrdinalLeg(tc, body); star {
				names := make([]string, len(starCols))
				for i, c := range starCols {
					names[i] = c.Name
				}
				// NO ProjectionRefs, and that is STRUCTURAL rather than an
				// un-migrated producer. Every PARSED projection channel carries
				// the parse-tree segment triple now (CQ-52), so nothing
				// downstream has to recover a qualifier by slicing a rendered
				// name. These labels have no parse tree behind them at all —
				// they are the body's OUTPUT COLUMNS, minted here — so there is
				// no segment count to capture, and capturing one would mean
				// inventing it. An invented triple is trusted exactly like a
				// real one, which is why the honest value is the zero one.
				//
				// The labels are BARE by construction (the outer scan's columns,
				// then the link's AS/AT aliases), so nothing downstream splits
				// them today. A quoted identifier carrying a dot is legal SQL,
				// and for that case the question — should a star-projected body
				// column be leg-addressable at all? — is a BEHAVIOUR decision
				// about this normalization's output contract. It is stated, and
				// consciously left open, at the leg-window re-split arm in
				// bakeFlatRefsAgainstColumns, which is what would answer it by
				// accident if it were converted without the decision.
				proj := logical.NewProject(body, names, nil)
				// This is a positional boundary over the body's REAL translated
				// input. Do not synthesize a same-spelled QOV here: when an element
				// alias shadows a bottom column of the same exact type, the
				// synthetic whole-row correlation can be indistinguishable from the
				// scalar leg correlation (SUB), and the projection is rebound to an
				// undeclared leg object. InputOrdinals resolves against the actual
				// input quantifier after the body has translated, preserving the
				// shadow-deduped row without inventing another owner.
				inputOrdinals, mapped := t.starBodyBoundaryInputOrdinals(tc, body, starCols)
				if !mapped {
					t.setTranslateErr(api.NewError(api.ErrCodeUnsupportedQuery,
						"star-body boundary columns do not map to the admitted ordinal row"))
					return
				}
				proj.InputOrdinals = inputOrdinals
				toTranslate = proj
			}
			result = t.translateOp(tc, toTranslate)
		})
		if result != nil && t.producerRefs[producer] == nil {
			if t.producerRefs == nil {
				t.producerRefs = make(map[*logical.CTEProducer]*expressions.Reference)
			}
			t.producerRefs[producer] = expressions.InitialOf(result)
		}
		return result
	}
	// Type the scan leaf with the table's canonical record type.
	// tableColumns sources fields from the proto descriptor in
	// declaration order with UPPER-cased names — the SAME order and case the
	// runtime PositionalRow carries (protoToPositional), so FieldValue.
	// resolveOrdinal's plan-time ordinal matches the runtime slot by
	// construction. Two scans of one table build structurally-equal
	// RecordTypes (tableColumns is deterministic; RecordType.Equals is
	// structural), so memo dedup on flowedType (FullUnorderedScanExpression.
	// EqualsWithoutChildren) holds without a pointer cache. An unresolvable
	// table (no metadata) degrades to UnknownType → name resolution, as before.
	cols := t.tableColumns(s.Table)
	if len(cols) == 0 {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUndefinedTable,
			"scan %q has no exact catalog row type", s.Table))
		return nil
	}
	// The scan carries the table's STORED protobuf name, as Java's
	// LogicalOperator.generateTableAccess builds its scan from
	// getAllTableStorageNames (RFC-238 §7c). buildMatchCandidates registers every
	// match candidate under the stored name and FullUnorderedScanExpression.
	// EqualsWithoutChildren compares the record-type lists as strings, so a table
	// whose name escapes (`MY$TABLE` stored as `MY__1TABLE`) matches its
	// candidates only through the stored spelling.
	scan, err := expressions.NewFullUnorderedScanExpression(
		[]string{t.storageName(s.Table)}, values.NewRecordType("", false, cols))
	if err != nil {
		t.setTranslateErr(api.NewErrorf(api.ErrCodeUnsupportedQuery,
			"scan %q has no exact result row: %v", s.Table, err))
		return nil
	}
	return scan
}

func sourceAlias(op logical.LogicalOperator) string {
	for cur := op; cur != nil; {
		switch o := cur.(type) {
		case *logical.LogicalInlineValues:
			return unicode15.ToUpperString(o.Alias)
		case *logical.LogicalScan:
			if o.Alias != "" {
				return unicode15.ToUpperString(o.Alias)
			}
			return unicode15.ToUpperString(o.Table)
		case *logical.LogicalUnnest:
			if o.Alias != "" {
				return unicode15.ToUpperString(o.Alias)
			}
			if o.AtAlias != "" {
				return unicode15.ToUpperString(o.AtAlias)
			}
			return unicode15.ToUpperString(strings.Join(o.Segments, "."))
		case *logical.LogicalJoin:
			return sourceAlias(o.Right)
		case *logical.LogicalCTE:
			if o.PreserveMainSource {
				return sourceAlias(o.Main)
			}
			// CTE-wrapped derived tables: the CTE name IS the
			// derived-table alias. Return it directly so the NLJ
			// executor qualifies merged-row keys under the alias
			// the user specified (e.g. "sq1"), not the underlying
			// table name buried inside the CTE body.
			return unicode15.ToUpperString(o.Name())
		default:
			ch := cur.Children()
			if len(ch) == 1 {
				cur = ch[0]
				continue
			}
			return ""
		}
	}
	return ""
}

// mintedBindingLeg returns the first FROM-leg source in the given subtrees
// carrying a parser-minted duplicate-alias binding (Scan/CTE/Unnest .Binding
// — set ONLY when a later duplicate leg was renamed; "" everywhere else), or
// "" when none. The name-model join machinery keys its anchored RC and merged
// rows by DISPLAY alias, which cannot represent a minted binding (two
// same-named legs collide last-wins; the resolver's binding-qualified
// references read NULL off the display-keyed row). Callers use this to
// decline LOUDLY at every name-model construction a minted-binding query can
// narrow into — never silent wrong rows. It does
// NOT descend into existential/scalar subquery plans: those translate their
// own FROM and guard themselves. It DOES descend through CTE/derived bodies
// (Children()): deliberate — a dup buried in a body that reaches a name-model
// parent is the same silent-NULL hazard, and the failure direction of the
// over-approximation is a loud decline, never wrong rows (unlike the
// FindOuterScanTable convention, which must NOT cross body scopes because it
// NAMES a table for the caller's own scope).
func mintedBindingLeg(ops ...logical.LogicalOperator) string {
	for _, op := range ops {
		if op == nil {
			continue
		}
		switch o := op.(type) {
		case *logical.LogicalInlineValues:
			if o.Binding != "" {
				return unicode15.ToUpperString(o.Binding)
			}
		case *logical.LogicalScan:
			if o.Binding != "" {
				return unicode15.ToUpperString(o.Binding)
			}
		case *logical.LogicalUnnest:
			if o.Binding != "" {
				return unicode15.ToUpperString(o.Binding)
			}
		case *logical.LogicalCTE:
			if o.Binding != "" {
				return unicode15.ToUpperString(o.Binding)
			}
		}
		if b := mintedBindingLeg(op.Children()...); b != "" {
			return b
		}
	}
	return ""
}

// sourceBinding is the leg's BINDING correlation name: sourceAlias unless the
// parser minted a duplicate-alias binding id (LogicalScan/LogicalCTE/LogicalUnnest.Binding,
// carried from the single mint
// authority assignFromLegBindingIDs). Every correlation / bake-map / window
// key reads THIS; display surfaces keep sourceAlias. Minted ids are
// FOLD-STABLE upper form (`Q$DUPN`) so the existing UPPER-fold lookups treat
// them exactly like aliases; alias-bound legs return sourceAlias's UPPER
// form, so non-duplicate queries are byte-identical to the original alias-only keying.
func sourceBinding(op logical.LogicalOperator) string {
	for cur := op; cur != nil; {
		switch o := cur.(type) {
		case *logical.LogicalInlineValues:
			if o.Binding != "" {
				return unicode15.ToUpperString(o.Binding)
			}
			return sourceAlias(cur)
		case *logical.LogicalScan:
			if o.Binding != "" {
				return unicode15.ToUpperString(o.Binding)
			}
			return sourceAlias(cur)
		case *logical.LogicalUnnest:
			return unicode15.ToUpperString(logical.UnnestBindingName(o.Binding, o.Alias, o.AtAlias))
		case *logical.LogicalJoin:
			return sourceBinding(o.Right)
		case *logical.LogicalCTE:
			if o.Binding != "" {
				return unicode15.ToUpperString(o.Binding)
			}
			if o.PreserveMainSource {
				return sourceBinding(o.Main)
			}
			return sourceAlias(cur)
		default:
			ch := cur.Children()
			if len(ch) == 1 {
				cur = ch[0]
				continue
			}
			return ""
		}
	}
	return ""
}
