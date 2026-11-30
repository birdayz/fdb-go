// Portions derived from FoundationDB Record Layer (QueryVisitor.java,
// SemanticAnalyzer.java, LogicalOperator.java, CountValue.java, and others),
// Copyright 2015-2022 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"strings"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/relational/query/semantic"
	"fdb.dev/internal/relational/query/semantic/rlcatalog"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/unicode15"
	recordlayer "fdb.dev/pkg/recordlayer"
	"google.golang.org/protobuf/reflect/protoreflect"
)

// semanticColumnFromExactType is the lossless subset of the rich cascades type
// hierarchy representable by semantic.Column. Unsupported shapes decline;
// critically, they never become UNKNOWN. The strings below are the inverse of
// expr.columnCascadesType's admitted spellings, so a later expression walk
// reconstructs the same code, nullability, and record/array shape.
func semanticColumnFromExactType(name string, typ values.Type) (semantic.Column, bool) {
	// Validate the complete graph once before inspecting methods or recursing:
	// malformed transported graphs (including typed nils and cycles) decline.
	if _, err := values.SnapshotExactType(typ); err != nil {
		return semantic.Column{}, false
	}
	return semanticColumnFromValidatedExactType(name, typ)
}

func semanticColumnFromValidatedExactType(name string, typ values.Type) (semantic.Column, bool) {
	column := semantic.Column{Id: semantic.FromNormalized(name), Nullable: typ.IsNullable()}
	switch typed := typ.(type) {
	case *values.PrimitiveType:
		switch typed.Code() {
		case values.TypeCodeBoolean:
			column.Type = "BOOL"
		case values.TypeCodeInt:
			column.Type = "INT"
		case values.TypeCodeLong:
			column.Type = "BIGINT"
		case values.TypeCodeFloat:
			column.Type = "FLOAT"
		case values.TypeCodeDouble:
			column.Type = "DOUBLE"
		case values.TypeCodeString:
			column.Type = "STRING"
		case values.TypeCodeBytes:
			column.Type = "BYTES"
		case values.TypeCodeVersion:
			column.Type = "VERSION"
		case values.TypeCodeUuid:
			column.Type = "UUID"
		default:
			// NULL/placeholders and primitive codes not understood by the
			// semantic expression bridge have no lossless representation.
			return semantic.Column{}, false
		}
		return column, true
	case *values.VectorType:
		column.Type = "VECTOR"
		column.VectorPrecision = typed.Precision
		column.VectorDimensions = typed.Dimensions
		return column, true
	case *values.EnumType:
		if typed.EnumName == "" || len(typed.Values) == 0 {
			return semantic.Column{}, false
		}
		column.Type = "ENUM"
		column.EnumTypeName = typed.EnumName
		column.EnumMembers = make([]semantic.EnumMember, len(typed.Values))
		for i, member := range typed.Values {
			if member.Name == "" {
				return semantic.Column{}, false
			}
			column.EnumMembers[i] = semantic.EnumMember{Name: member.Name, Number: member.Number}
		}
		return column, true
	case *values.RecordType:
		if len(typed.Fields) == 0 {
			// expr.structColumnType deliberately treats a RECORD with no
			// StructFields as unresolved, so a fieldless record has no
			// representation that survives the round trip.
			return semantic.Column{}, false
		}
		// Type is the SQL kind, literally "RECORD", which is what takes the
		// expr.structColumnType bridge; the record's NAME travels in
		// StructTypeName, the carrier that bridge reads — a declared STRUCT
		// column's descriptor name, or nothing for an anonymous record, which
		// the bridge then rebuilds anonymous — so the round trip mints the same
		// values.RecordType under the same name. The kind is never a name. Declining every
		// nominal record here left a projected STRUCT-typed nested field
		// (`SELECT x.child.v FROM (SELECT t.p.child FROM t) x`, child a
		// declared STRUCT) with no exact row to publish: the whole derived
		// source declined, and the read was refused as a projection slot
		// with no resolved Value.
		column.Type = "RECORD"
		column.StructTypeName = typed.RecordName
		column.StructFields = make([]semantic.Column, len(typed.Fields))
		seen := make(map[string]struct{}, len(typed.Fields))
		for i, field := range typed.Fields {
			if field.Name != "" {
				if _, duplicate := seen[field.Name]; duplicate {
					// The semantic-to-cascades bridge declines duplicate nested
					// field names, so this direction must decline them too.
					return semantic.Column{}, false
				}
				seen[field.Name] = struct{}{}
			}
			child, exact := semanticColumnFromValidatedExactType(field.Name, field.FieldType)
			if !exact {
				return semantic.Column{}, false
			}
			column.StructFields[i] = child
		}
		return column, true
	case *values.ArrayType:
		if typed.ElementType == nil {
			return semantic.Column{}, false
		}
		element, exact := semanticColumnFromValidatedExactType(name, typed.ElementType)
		if !exact || element.IsArray {
			// semantic.Column has one IsArray bit and cannot represent a
			// nested array without erasing a dimension.
			return semantic.Column{}, false
		}
		element.Id = semantic.FromNormalized(name)
		element.IsArray = true
		element.ElementNullable = typed.ElementType.IsNullable()
		element.Nullable = typed.Nullable
		return element, true
	default:
		// Relation/erased-record types need richer semantic carriers.
		return semantic.Column{}, false
	}
}

func projectionOutputNames(sq *selectQuery) []string {
	if sq == nil || sq.projCols == nil {
		return nil
	}
	// A `<qualifier>.*` item is ONE sentinel slot here and EVERY column of that
	// source in the built body, so a name list drawn from these slots has the
	// wrong width for a mixed star (`SELECT a.*, b.y`) and the exact derivation
	// declines it. The body's own labels are the authority for such a list.
	for _, col := range sq.projCols {
		if col.star {
			return nil
		}
	}
	names := make([]string, len(sq.projCols))
	for i, column := range sq.projCols {
		name := column.bare
		if name == "" && column.bound == nil && (i >= len(sq.projExprs) || sq.projExprs[i] == nil) {
			name = column.name
		}
		if i < len(sq.projAliases) && sq.projAliases[i] != "" {
			name = sq.projAliases[i]
		}
		names[i] = name
	}
	return names
}

// baseSQLType strips the catalog's embedded " NOT NULL" suffix — the folded
// column's nullability is carried by Column.Nullable alone
// (columnCascadesType re-applies it to the cascades type).
func baseSQLType(t string) string {
	return strings.TrimSuffix(t, " NOT NULL")
}

// aggOutputCol is one VISIBLE output column of an aggregate SELECT body.
//
// carried, when set, is the SOURCE column this output column IS — a grouping
// key, or a type-preserving aggregate over a bare column. It is carried WHOLE
// rather than reduced to (typ, nullable) for the reason renameCarriedColumn
// documents: a rebuilt {Id, Type, Nullable} drops StructFields and IsArray, a
// struct column then types UNKNOWN, and UNKNOWN is deliberately admitted by the
// comparison operand gate — so a whole-struct comparison that rejects 0AF00 on
// the base table plans straight through the derived table.
type aggOutputCol struct {
	name     string
	typ      string
	nullable bool
	carried  semantic.Column
	hasCol   bool
}

// column renders one output column as the semantic.Column the derived-table
// schema installs.
func (c aggOutputCol) column() semantic.Column {
	if c.hasCol {
		return renameCarriedColumn(c.carried, c.name)
	}
	return semantic.Column{Id: semantic.FromNormalized(c.name), Type: c.typ, Nullable: c.nullable}
}

// aggBodySourceColumns resolves the aggregate body's single FROM table to its
// declared columns, which is what typing an aggregate's OUTPUT needs: Java
// derives the result type from the ARGUMENT's type, so the argument has to be
// resolvable. A nil result means "not derivable here", and every caller must
// treat that as UNKNOWN rather than as an empty column list — the two are
// different claims and only one of them is honest.
//
// A body with joins is declined rather than searched: with more than one source
// a bare argument name can be ambiguous, and answering it by first-match would
// type an output column off the wrong table.
func aggBodySourceColumns(sq *selectQuery, md *recordlayer.RecordMetaData, templateName string) []semantic.Column {
	if sq == nil || md == nil || sq.tableName == "" || len(sq.joins) > 0 {
		return nil
	}
	// A DERIVED body is not the rare case, it is the corpus's case:
	// `SELECT MIN(x.col2) … FROM (SELECT col1, col2 FROM t1) AS x GROUP BY x.col1`
	// aggregates over a subquery, and tableName then holds that subquery's
	// ALIAS rather than a catalog table. Resolving the alias against the
	// catalog fails, so typing off it alone would have declined exactly the
	// shape this typing exists for — measured: with only the base-table arm,
	// the corpus row still reported INTEGER.
	if sq.inlineValues != nil {
		src, ok := parsedInlineValuesScopeSource(sq.inlineValues, sq.tableAlias, sq.bindingID, md)
		if !ok || src.Table == nil {
			return nil
		}
		return src.Table.Columns()
	} else if sq.derivedQuery != nil {
		src, err := buildDerivedTableSourceWithCTEsChecked(md, sq.tableName, sq.derivedQuery, templateName, nil)
		if err != nil || src.Table == nil {
			return nil
		}
		return src.Table.Columns()
	}
	analyzer := semantic.NewAnalyzer(rlcatalog.Wrap(md), false)
	tbl, err := analyzer.ResolveTable(semantic.FromSegments(strings.Split(sq.tableName, "."), true))
	if err != nil || tbl == nil {
		return nil
	}
	return tbl.Columns()
}

// aggregateOutputColumn types ONE aggregate output column the way Java does.
// Java has no table of SQL-level aggregate result types; the type falls out of
// which PhysicalOperator `encapsulate` selects for the (function, argument
// TypeCode) pair (NumericAggregationValue.java:194-213), and that lookup is
// EXACT — there is no widening, so SUM over an INT column is INT and not
// BIGINT. Reading the operators off the enum:
//
//   - COUNT, COUNT(*): always LONG. CountValue's two operators both carry
//     TypeCode.LONG (CountValue.java:241-243) and getResultType returns it
//     unconditionally (:140-141). The argument's type is irrelevant.
//   - AVG: always DOUBLE. AVG_I, AVG_L, AVG_F and AVG_D all declare
//     TypeCode.DOUBLE as their result (NumericAggregationValue.java:634-676),
//     so an integer average widens.
//   - SUM, MIN, MAX: the ARGUMENT's type, exactly. SUM_I/L/F/D and the MIN_*
//     and MAX_* families each pair an argument TypeCode with the SAME result
//     TypeCode (:629-632, :679-687).
//
// NULLABILITY is `true` for every aggregate, which is also Java's:
// getResultType builds `Type.primitiveType(resultTypeCode)` and the one-argument
// overload defaults isNullable to true (Type.java:404-405). That includes COUNT.
//
// UNKNOWN is the answer whenever the argument's type is not in hand — a computed
// argument expression, or a body whose source columns could not be resolved. It
// is what this function returned for EVERY aggregate before, so it is the
// established meaning of "no type", not a new state.
func aggregateOutputColumn(ac aggSelectCol, name string, srcCols []semantic.Column) aggOutputCol {
	unknown := aggOutputCol{name: name, typ: "UNKNOWN", nullable: true}
	switch unicode15.ToUpperString(ac.aggFunc) {
	case "COUNT":
		return aggOutputCol{name: name, typ: "BIGINT", nullable: true}
	case "AVG":
		return aggOutputCol{name: name, typ: "DOUBLE", nullable: true}
	case "SUM", "MIN", "MAX":
		if ac.aggExpr != nil || srcCols == nil {
			return unknown
		}
		arg, found := lookupSourceColumn(srcCols, ac.aggArgBare, ac.aggArg)
		if !found {
			return unknown
		}
		// The whole column, renamed — the result type IS the argument type, so
		// the argument column IS the output column. Carrying it keeps
		// StructFields and IsArray, and NULLABILITY is forced to true
		// independently of the argument's: an aggregate over an empty group
		// yields NULL even when the column is declared NOT NULL.
		arg.Nullable = true
		arg.Type = baseSQLType(arg.Type)
		return aggOutputCol{name: name, typ: arg.Type, nullable: true, carried: arg, hasCol: true}
	}
	return unknown
}

// aggOutputCols returns the aggregate body's VISIBLE output columns in install
// order (the SELECT-list COUNT(*) first, then the aggregate/group columns) — the
// SINGLE authority both buildDerivedTableSourceFromAgg (to build the schema) and
// the ON-only complete-or-decline gate (to dedup) consume, so the derivation is
// never twice-written. HIDDEN aggregates (a HAVING/ORDER-BY COUNT(*) harvested
// into aggCols with visible=false) are NOT output columns — they must not be
// advertised in the schema nor counted by the dup gate (else e.g.
// `SELECT COUNT(*) … HAVING COUNT(*) > 0` false-collides its lone output).
// countStar is set only for a SELECT-list COUNT(*), so it is always visible.
//
// EVERY OUTPUT IS TYPED, and it used to be that only the SELECT-list COUNT(*)
// was: every other entry was minted "UNKNOWN". That is not a missing-metadata
// state, it is a dropped one — the body's source table is right there — and it
// crossed the derived-table boundary as a loss of the column's real type. The
// visible symptom is arithmetic: `SELECT G + 4 FROM (SELECT MIN(col2) AS G …)
// AS Y` returned an Integer where Java returns a Long, because G arrived
// untyped and the addition fell back to the narrow lane.
//
// md may be nil — the type simply stays UNKNOWN then, exactly as before. It is
// never a reason to decline the source: the NAMES are what the caller's dedup
// gate and the enclosing resolver need, and they do not depend on the types.
func aggOutputCols(sq *selectQuery, md *recordlayer.RecordMetaData, templateName string) []aggOutputCol {
	var out []aggOutputCol
	if sq.countStar {
		name := sq.countStarAlias
		// NULLABLE, exactly like every other aggregate output below. Java's
		// CountValue.getResultType is `Type.primitiveType(TypeCode.LONG)`
		// (CountValue.java:140-141) and the one-argument overload hardcodes
		// isNullable=true (Type.java:404-405), so COUNT(*) is LONG NULLABLE
		// there. This arm minted it NOT NULL, which contradicted the COUNT arm
		// of aggregateOutputColumn twenty lines down — the same function, the
		// same Java rule, two answers.
		out = append(out, aggOutputCol{name: name, typ: "BIGINT", nullable: true})
	}
	srcCols := aggBodySourceColumns(sq, md, templateName)
	for _, index := range aggregateColumnsInSelectOrder(sq.aggCols) {
		ac := sq.aggCols[index]
		name := aggregateOutputSQLName(ac)
		if ac.aggFunc == "" {
			// A GROUPING KEY, not an aggregate: the output column IS the source
			// column, so it is carried whole under the output name. Grouping
			// does not change a value's type, and a key over a struct column
			// (`GROUP BY n`) must keep its StructFields for the same reason
			// renameCarriedColumn exists.
			if srcCols != nil {
				if src, found := lookupSourceColumn(srcCols, ac.groupColBare, ac.groupCol); found {
					out = append(out, aggOutputCol{
						name: name, typ: baseSQLType(src.Type), nullable: src.Nullable,
						carried: src, hasCol: true,
					})
					continue
				}
			}
			out = append(out, aggOutputCol{name: name, typ: "UNKNOWN", nullable: true})
			continue
		}
		out = append(out, aggregateOutputColumn(ac, name, srcCols))
	}
	return out
}

func buildDerivedTableSourceFromAgg(alias string, sq *selectQuery, md *recordlayer.RecordMetaData, templateName string) (semantic.ScopeSource, bool) {
	cols := aggOutputCols(sq, md, templateName)
	if len(cols) == 0 {
		return semantic.ScopeSource{}, false
	}
	columns := make([]semantic.Column, len(cols))
	for i, c := range cols {
		columns[i] = c.column()
	}
	aliasID := semantic.FromNormalized(alias)
	virtualTable := &semantic.StaticTable{
		TableName:    semantic.FromSegments([]string{alias}, false),
		TableColumns: columns,
	}
	return semantic.ScopeSource{
		Table:           virtualTable,
		Alias:           aliasID,
		CorrelationName: aliasID.Name(),
	}, true
}

// recordTypeCI resolves a record type by name CASE-INSENSITIVELY. SQL table names arrive
// upper-cased (functions.FullIdToName), but a proto-derived record type keeps its proto
// message-name case (e.g. "Order"), and the catalog/analyzer the WHERE/SELECT path uses
// resolves case-insensitively — so a raw, case-sensitive md.GetRecordType would wrongly
// miss a real table (e.g. SQL "ORDER" vs record type "Order"). The fast path tries the
// exact key first (the common CREATE TABLE case, where the type is already upper-cased).
func recordTypeCI(md *recordlayer.RecordMetaData, name string) *recordlayer.RecordType {
	if md == nil {
		return nil
	}
	if rt := md.GetRecordType(name); rt != nil {
		return rt
	}
	for n, rt := range md.RecordTypes() {
		if unicode15.EqualFold(n, name) {
			return rt
		}
	}
	return nil
}

func resolveProjectionTypes(op logical.LogicalOperator, md *recordlayer.RecordMetaData) []protoreflect.Kind {
	proj := findProjection(op)
	if proj == nil {
		return nil
	}
	tableName := findScanTable(op)
	if tableName == "" {
		return nil
	}
	rt := md.GetRecordType(tableName)
	if rt == nil || rt.Descriptor == nil {
		return nil
	}
	desc := rt.Descriptor
	kinds := make([]protoreflect.Kind, len(proj.Projections))
	for i, col := range proj.Projections {
		if i < len(proj.IsComputed) && proj.IsComputed[i] {
			continue
		}
		bare := parseColRef(col).bare()
		fd := desc.Fields().ByName(protoreflect.Name(unicode15.ToLowerString(bare)))
		if fd == nil {
			fd = desc.Fields().ByName(protoreflect.Name(bare))
		}
		if fd != nil {
			kinds[i] = fd.Kind()
		}
	}
	return kinds
}

func aggregateCallOutputTypeChecked(call logical.AggregateCall, operands []values.Value) (values.Type, error) {
	typ := aggregateCallOutputType(call, operands)
	if len(operands) == 0 || operands[0] == nil || operands[0].Type() == nil {
		return typ, nil
	}
	operandCode := operands[0].Type().Code()
	if operandCode == values.TypeCodeUnknown || operandCode.IsNumeric() {
		return typ, nil
	}
	switch unicode15.ToUpperString(call.Func) {
	case "SUM", "AVG", "MIN", "MAX":
		return values.UnknownType, api.NewError(api.ErrCodeUnsupportedOperation,
			"unable to encapsulate aggregate operation due to type mismatch(es)")
	default:
		return typ, nil
	}
}

// aggregateCallOutputType maps an aggregate call to the DECLARED Java
// result type (nullable — Type.primitiveType defaults nullable=true;
// a scalar subquery with zero rows is NULL anyway). The code-level
// table is javaAggregateResultCode; a combination with no Java row —
// including a STRUCTURED operand code, which has no NumericAggregation
// operator and must never reach NewPrimitiveType's structured-code
// panic — reports UnknownType (gate-exempt, no false claims).
func aggregateCallOutputType(call logical.AggregateCall, operands []values.Value) values.Type {
	opCode := values.TypeCodeUnknown
	if len(operands) >= 1 && operands[0] != nil {
		if t := operands[0].Type(); t != nil {
			opCode = t.Code()
		}
	}
	if code, ok := javaAggregateResultCode(call.Func, opCode); ok {
		return values.NewPrimitiveType(code, true)
	}
	return values.UnknownType
}

// javaAggregateResultCode is THE Java aggregate result-type table at the
// TypeCode level (NumericAggregationValue / CountValue, tag 4.12.11.0):
// COUNT and COUNT(*) return LONG regardless of operand; AVG returns
// DOUBLE for every numeric operand; SUM/MIN/MAX return the OPERAND's
// code — and Java defines those operators ONLY over INT/LONG/FLOAT/
// DOUBLE (SUM_I/L/F/D, MIN_*, MAX_*), so any other operand code has no
// row (ok=false). Its consumers document their own nullability choice at the
// call site.
func javaAggregateResultCode(fn string, operandCode values.TypeCode) (values.TypeCode, bool) {
	return values.JavaAggregateResultCode(fn, operandCode)
}
