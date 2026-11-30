// Portions derived from FoundationDB Record Layer (DdlVisitor.java,
// SemanticAnalyzer.java, RecordLayerTable.java,
// MaterializedViewIndexGenerator.java, and others),
// Copyright 2015-2025 Apple Inc. and the FoundationDB project authors
// Copyright 2021-2025 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package embedded

import (
	"errors"
	"strconv"
	"strings"

	"fdb.dev/internal/relational/functions"
	"fdb.dev/internal/relational/metadata"
	antlrgen "fdb.dev/internal/relational/parser/gen"
	"fdb.dev/internal/relational/relapi"
	"fdb.dev/pkg/recordlayer"
)

// parseColumnDefinitions parses an ordered columnDefinition list into
// ColumnSpecs — shared by the table pass and the struct pass exactly as
// Java's visitColumnDefinition serves visitTableDefinition and
// visitStructDefinition alike. b provides the custom-type lookup
// (tables-then-auxiliary-types, Java's findType order).
func parseColumnDefinitions(colDefs []antlrgen.IColumnDefinitionContext, b *metadata.Builder) ([]metadata.ColumnSpec, error) {
	var cols []metadata.ColumnSpec
	seen := make(map[string]bool)

	for i, colDef := range colDefs {
		colName := functions.NormalizeIdentifier(colDef.Uid().GetText())
		// Reject a duplicate column name with a clean 42701 here, before the proto
		// descriptor build would surface a leaky internal error (XX000
		// "protodesc.NewFile: descriptor already declared").
		if seen[colName] {
			return nil, api.NewErrorf(api.ErrCodeColumnAlreadyExists,
				"duplicate column name %q in table definition", colName)
		}
		seen[colName] = true
		ct := colDef.ColumnType()
		if ct == nil {
			return nil, api.NewErrorf(api.ErrCodeInvalidSchemaTemplate,
				"column %q has no type", colName)
		}
		isRepeated := colDef.ARRAY() != nil
		nullable := true
		if cc := colDef.ColumnConstraint(); cc != nil {
			if nc, ok := cc.(*antlrgen.NullColumnConstraintContext); ok {
				if nn := nc.NullNotnull(); nn != nil && nn.NOT() != nil {
					nullable = false
				}
			}
		}
		// NOT NULL is rejected except on ARRAY — Java parity, ported
		// verbatim (DdlVisitor.visitColumnDefinition:
		// Assert.thatUnchecked(isRepeated || isNullable,
		// ErrorCode.UNSUPPORTED_OPERATION, ...)). The restriction is not a
		// grammar nicety: RecordMetaData has no way to represent scalar
		// non-nullability (every non-array field is stored LABEL_OPTIONAL),
		// so accepting NOT NULL here would create a constraint the stored
		// descriptor cannot carry — it silently vanished on every catalog
		// round-trip. For ARRAY the wrapper makes it representable
		// (flat repeated = NOT NULL, NullableArrayWrapper = nullable).
		if !isRepeated && !nullable {
			return nil, api.NewError(api.ErrCodeUnsupportedOperation,
				"NOT NULL is only allowed for ARRAY column type")
		}
		dt, err := parseColumnType(ct, nullable, b)
		if err != nil {
			return nil, api.WrapErrorf(err, api.ErrCodeInvalidSchemaTemplate,
				"column %q", colName)
		}
		if isRepeated {
			// Java: ArrayType.from(elementType.withNullable(false), isNullable)
			// The element type is always NOT NULL; the array itself carries nullability.
			dt = api.NewArrayType(dt.WithNullable(false), nullable)
		}
		cols = append(cols, metadata.NewColumnSpec(colName, dt, int32(i+1))) //nolint:gosec
	}
	return cols, nil
}

// parseTableDefinition extracts column specs and primary key column
// PATHS from a TableDefinitionContext. Each path is the key part's uid
// segments — Java's Identifier.fullyQualifiedName fed to
// RecordLayerTable.Builder.addPrimaryKeyPart (DdlVisitor.java:183-188,
// RecordLayerTable.java:295). The segments come from the parse tree, never
// from splitting a joined name: a quoted identifier may itself contain a
// literal '.', and once the segments are joined that dot is
// indistinguishable from a nested-path separator.
func parseTableDefinition(td antlrgen.ITableDefinitionContext, b *metadata.Builder) ([]metadata.ColumnSpec, [][]string, error) {
	cols, err := parseColumnDefinitions(td.AllColumnDefinition(), b)
	if err != nil {
		return nil, nil, err
	}
	seen := make(map[string]bool, len(cols))
	for _, c := range cols {
		seen[c.Name()] = true
		// Java names a column's storage field when it builds the table, before
		// it looks at the primary key: an invalid column name is 42602 first.
		if _, err := recordlayer.ToProtoBufCompliantName(c.Name()); err != nil {
			var invalid *recordlayer.InvalidNameError
			if errors.As(err, &invalid) {
				return nil, nil, api.WrapStatedError(api.ErrCodeInvalidName, invalid.Message, err)
			}
			return nil, nil, err
		}
	}

	var pkCols [][]string
	if pkDef := td.PrimaryKeyDefinition(); pkDef != nil {
		for _, fullID := range pkDef.FullIdList().AllFullId() {
			// The SEGMENTS are the parse tree's uid children. Joining them
			// (FullIdToName) and re-splitting on '.' would treat a quoted
			// column name containing a literal dot ("a.b") as a two-segment
			// nested path and reject the valid DDL.
			uids := fullID.AllUid()
			segments := make([]string, len(uids))
			for i, u := range uids {
				segments[i] = functions.NormalizeIdentifier(u.GetText())
			}
			if len(segments) == 0 {
				continue
			}
			// Reject a PRIMARY KEY over an undefined column with a clean 42703 here,
			// before the metadata builder would surface a leaky internal error
			// (XX000 "build RecordMetaData: ... field not found in message").
			// A MULTI-SEGMENT part (id.a — a nested primary key through a
			// struct column, Java's RecordLayerTable.Builder.toKeyExpression
			// walk) is validated by its head segment; the struct-field descent
			// is checked when the key expression is built at Build() time.
			if !seen[segments[0]] {
				return nil, nil, api.NewErrorf(api.ErrCodeUndefinedColumn,
					"primary key column %q is not a defined column",
					strings.Join(segments, "."))
			}
			pkCols = append(pkCols, segments)
		}
	}

	return cols, pkCols, nil
}

// parseColumnType maps a ColumnTypeContext to an api.DataType. A
// non-primitive type is a CUSTOM type reference (grammar: columnType :
// primitiveType | customType=uid): Java resolves it against the metadata
// under construction (SemanticAnalyzer.lookupType with
// metadataBuilder::findType) and falls back to an UnresolvedType
// placeholder for a forward reference, fixed up at build time.
func parseColumnType(ct antlrgen.IColumnTypeContext, nullable bool, b *metadata.Builder) (api.DataType, error) {
	pt := ct.PrimitiveType()
	if pt == nil {
		custom := ct.GetCustomType()
		if custom == nil {
			return nil, api.NewErrorf(api.ErrCodeUnsupportedOperation,
				"unsupported column type: %s", ct.GetText())
		}
		typeName := functions.NormalizeIdentifier(custom.GetText())
		if found, ok := b.FindType(typeName); ok {
			return found.WithNullable(nullable), nil
		}
		return api.NewUnresolvedType(typeName, nullable), nil
	}
	switch {
	case pt.BOOLEAN() != nil:
		return api.NewBooleanType(nullable), nil
	case pt.INTEGER() != nil:
		return api.NewIntegerType(nullable), nil
	case pt.BIGINT() != nil:
		return api.NewLongType(nullable), nil
	case pt.FLOAT() != nil:
		return api.NewFloatType(nullable), nil
	case pt.DOUBLE() != nil:
		return api.NewDoubleType(nullable), nil
	case pt.STRING() != nil:
		return api.NewStringType(nullable), nil
	case pt.BYTES() != nil:
		return api.NewBytesType(nullable), nil
	case pt.UUID() != nil:
		return api.NewUUIDType(nullable), nil
	case pt.DATE() != nil:
		return api.NewDateType(nullable), nil
	case pt.TIMESTAMP() != nil:
		return api.NewTimestampType(nullable), nil
	case pt.VectorType() != nil:
		return parseVectorColumnType(pt.VectorType(), nullable)
	default:
		return nil, api.NewErrorf(api.ErrCodeUnsupportedOperation,
			"unsupported column type: %s", ct.GetText())
	}
}

// parseVectorColumnType parses a VECTOR(dimensions, elementType) column
// type into an api.VectorType. Element-type precision: HALF=16, FLOAT=32,
// DOUBLE=64 bits per element. Mirrors Java's DataType.VectorType.
func parseVectorColumnType(vt antlrgen.IVectorTypeContext, nullable bool) (api.DataType, error) {
	vtc, ok := vt.(*antlrgen.VectorTypeContext)
	if !ok {
		return nil, api.NewErrorf(api.ErrCodeUnsupportedOperation,
			"unsupported vector type context %T", vt)
	}
	dimsTok := vtc.GetDimensions()
	if dimsTok == nil {
		return nil, api.NewError(api.ErrCodeInvalidSchemaTemplate,
			"vector type requires a dimension count")
	}
	dims, err := strconv.Atoi(dimsTok.GetText())
	if err != nil || dims <= 0 {
		return nil, api.NewErrorf(api.ErrCodeInvalidSchemaTemplate,
			"invalid vector dimension count %q", dimsTok.GetText())
	}
	precision, err := vectorPrecisionBits(vtc.VectorElementType())
	if err != nil {
		return nil, err
	}
	return api.NewVectorType(precision, dims, nullable), nil
}

// vectorPrecisionBits maps a vectorElementType to its bit precision.
func vectorPrecisionBits(et antlrgen.IVectorElementTypeContext) (int, error) {
	etc, ok := et.(*antlrgen.VectorElementTypeContext)
	if !ok || et == nil {
		return 0, api.NewError(api.ErrCodeInvalidSchemaTemplate,
			"vector type requires an element type")
	}
	switch {
	case etc.HALF() != nil:
		return 16, nil
	case etc.FLOAT() != nil:
		return 32, nil
	case etc.DOUBLE() != nil:
		return 64, nil
	default:
		return 0, api.NewErrorf(api.ErrCodeUnsupportedOperation,
			"unsupported vector element type %q", et.GetText())
	}
}
