package embedded

import (
	"fdb.dev/pkg/recordlayer"
	"fdb.dev/pkg/recordlayer/metadatapb"
)

// SQL text access supports only direct scalar coordinates; unsupported key
// expressions retain ordinary record filtering rather than losing identity.
func textIndexScalarColumns(key *metadatapb.KeyExpression) ([]string, bool) {
	if key == nil {
		return nil, false
	}
	switch {
	case key.Field != nil:
		if key.Field.GetFieldName() == "" || key.Field.GetFanType() != metadatapb.Field_SCALAR {
			return nil, false
		}
		// NOT_NULL substitutes protobuf defaults for absent fields, but SQL reads NULL.
		// Matching only the name would consume predicates with different truth values.
		if key.Field.GetNullInterpretation() == metadatapb.Field_NOT_NULL {
			return nil, false
		}
		return []string{recordlayer.ToUserIdentifier(key.Field.GetFieldName())}, true
	case key.Then != nil:
		var columns []string
		for _, child := range key.Then.GetChild() {
			part, ok := textIndexScalarColumns(child)
			if !ok {
				return nil, false
			}
			columns = append(columns, part...)
		}
		return columns, len(columns) > 0
	case key.Grouping != nil:
		return textIndexScalarColumns(key.Grouping.GetWholeKey())
	default:
		return nil, false
	}
}
