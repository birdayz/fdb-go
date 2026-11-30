// Portions derived from FoundationDB Record Layer (Type.java),
// Copyright 2015-2026 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package query

import (
	"fmt"
	"slices"
	"strings"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/relational/query/logical"
	"fdb.dev/internal/unicode15"
	recordlayer "fdb.dev/pkg/recordlayer"
)

// ExactLogicalOutputLabels returns the SQL OUTPUT LABELS of op's row — one per
// column of ExactLogicalResultType(op), in the same order.
//
// The exact row's field NAMES are not those labels. A join row qualifies every
// leg column with its source alias (logicalLegFields) because the executor keys
// its row map by name and `A.K`/`B.K` must stay distinguishable; that spelling
// is a DATUM KEY. `SELECT * FROM A, B` returns columns named AID, K, ARR, BID,
// K — a duplicate among them is ordinary SQL, and a bare reference to it is
// 42702, not a reason to invent distinct names.
//
// Publishing the datum keys where labels were wanted is not a cosmetic error:
// the semantic scope resolves `D.AID` against them, so a CTE over a two-table
// star registered A.AID and the reference failed with 42703 on a column the
// parser had seen perfectly well.
//
// This walks the same structure as exactLogicalResultType and must stay the
// same width — every arm that changes the row's shape appears in both. The
// qualifier is REMOVED STRUCTURALLY, by not adding it, never by slicing at a
// dot: a column can genuinely be named "A.B" (quoted), and a consumer that
// recovers the qualifier from the rendered name cannot tell the two apart.
func ExactLogicalOutputLabels(
	op logical.LogicalOperator,
	md *recordlayer.RecordMetaData,
	enclosing *logical.CTERegistry,
) ([]string, error) {
	labels, err := ExactLogicalOutputLabelsAuthored(op, md, enclosing)
	return OutputLabelNames(labels), err
}

// OutputLabel is one SQL name a logical row publishes, with its provenance.
// Authored reports that the statement's SQL text wrote the name — a
// SELECT-list `AS`, a CTE column list, an unnest's AS or AT alias — rather
// than that it passes a descriptor's column name through. The semantic scope
// resolves an authored name exactly (semantic.Column.SQLAuthored); only a
// descriptor spelling takes the relaxed pass's fold.
type OutputLabel struct {
	Name     string
	Authored bool
}

// OutputLabelNames is the names of labels, in order; nil for nil.
func OutputLabelNames(labels []OutputLabel) []string {
	if labels == nil {
		return nil
	}
	names := make([]string, len(labels))
	for i, label := range labels {
		names[i] = label.Name
	}
	return names
}

// authoredLabels labels each of names as written by the statement.
func authoredLabels(names []string) []OutputLabel {
	labels := make([]OutputLabel, len(names))
	for i, name := range names {
		labels[i] = OutputLabel{Name: name, Authored: true}
	}
	return labels
}

// ExactLogicalOutputLabelsAuthored is ExactLogicalOutputLabels with each
// label's provenance: the same walk, the same width.
func ExactLogicalOutputLabelsAuthored(
	op logical.LogicalOperator,
	md *recordlayer.RecordMetaData,
	enclosing *logical.CTERegistry,
) ([]OutputLabel, error) {
	registry := logical.CTERegistry{}
	if enclosing != nil {
		registry = *enclosing
	}
	env := &logicalLabelScope{
		rows:   cteRows{types: make(map[*logical.CTEProducer]values.Type), registry: registry},
		labels: make(map[*logical.CTEProducer][]OutputLabel),
	}
	return exactLogicalOutputLabels(op, md, env)
}

// logicalLabelScope keeps SQL names separate from exact CTE row types. A UNION
// can publish its first branch's names before promotion has settled its type;
// label-only bindings must never manufacture an executable record type.
type logicalLabelScope struct {
	rows   cteRows
	labels map[*logical.CTEProducer][]OutputLabel
}

func exactLogicalOutputLabels(
	op logical.LogicalOperator,
	md *recordlayer.RecordMetaData,
	env *logicalLabelScope,
) ([]OutputLabel, error) {
	if op == nil {
		return nil, fmt.Errorf("cannot label a nil logical operator")
	}
	var rows cteRows
	if env != nil {
		rows = env.rows
	}
	switch typed := op.(type) {
	case *logical.LogicalScan:
		if producer := logical.ResolveScan(typed, rows.registry); producer != nil {
			if labels, ok := env.labels[producer]; ok {
				return append([]OutputLabel(nil), labels...), nil
			}
			bodyScope := *env
			bodyScope.rows.registry = rows.registry.BodyScope(producer)
			body := producer.Body()
			if producer.Recursive() {
				if union, ok := body.(*logical.LogicalUnion); ok {
					for _, branch := range union.Inputs {
						if !logical.ReferencesCTEInScope(branch, producer, bodyScope.rows.registry) {
							body = branch
							break
						}
					}
				}
			}
			labels, err := exactLogicalOutputLabels(body, md, &bodyScope)
			if err != nil {
				return nil, err
			}
			if producer.Recursive() {
				labels = quantifierLabels(labels)
			}
			if aliases := producer.ColumnAliases(); len(aliases) > 0 {
				if len(aliases) != len(labels) {
					return nil, fmt.Errorf("CTE %q column list has %d names but its body flows %d columns", producer.Name(), len(aliases), len(labels))
				}
				labels = authoredLabels(aliases)
			}
			env.labels[producer] = append([]OutputLabel(nil), labels...)
			return labels, nil
		}
	case *logical.LogicalProject:
		// The SQL names, one per slot and NOT deduplicated: these labels are
		// what a derived source publishes for resolution, where a repeated
		// name must stay repeated so a reference that spells it is ambiguous.
		// The exact result type applies the constructor's suffix to the same
		// names, because it states the row the plan flows.
		if typed.SQLNames != nil {
			if len(typed.SQLNames) != len(typed.Projections) {
				return nil, fmt.Errorf("projection has %d semantic names for %d slots", len(typed.SQLNames), len(typed.Projections))
			}
			labels := make([]OutputLabel, len(typed.SQLNames))
			for i, name := range typed.SQLNames {
				labels[i] = OutputLabel{Name: name, Authored: name != "" && projectionSlotAuthored(typed, i)}
			}
			return labels, nil
		}
		labels := make([]OutputLabel, len(typed.Projections))
		for i := range typed.Projections {
			if i < len(typed.IsComputed) && typed.IsComputed[i] && (i >= len(typed.Aliases) || typed.Aliases[i] == "") {
				continue // an unnamed expression's physical key is not a SQL name
			}
			labels[i] = OutputLabel{Name: projectionSlotSQLName(typed, i), Authored: projectionSlotAuthored(typed, i)}
		}
		return labels, nil
	case *logical.LogicalFilter:
		return exactLogicalOutputLabels(typed.Input, md, env)
	case *logical.LogicalSort:
		return exactLogicalOutputLabels(typed.Input, md, env)
	case *logical.LogicalLimit:
		return exactLogicalOutputLabels(typed.Input, md, env)
	case *logical.LogicalDistinct:
		return exactLogicalOutputLabels(typed.Input, md, env)
	case *logical.LogicalUnion:
		if len(typed.Inputs) == 0 {
			return nil, fmt.Errorf("union has no inputs")
		}
		// SQL publishes the first branch's names. Label derivation must not
		// require branch type equality: promotion is settled by union planning,
		// and an invalid branch deserves that path's precise diagnostic rather
		// than an earlier metadata error.
		return exactLogicalOutputLabels(typed.Inputs[0], md, env)
	case *logical.LogicalJoin:
		left, err := exactLogicalLegLabels(typed.Left, md, env)
		if err != nil {
			return nil, err
		}
		right, err := exactLogicalLegLabels(typed.Right, md, env)
		if err != nil {
			return nil, err
		}
		return append(append(make([]OutputLabel, 0, len(left)+len(right)), left...), right...), nil
	case *logical.LogicalCTE:
		nested := *env
		nested.rows.registry = rows.registry.With(typed.CTEProducer)
		return exactLogicalOutputLabels(typed.Main, md, &nested)
	case *logical.LogicalDelete:
		return exactLogicalOutputLabels(typed.Input, md, env)
	case *logical.LogicalUpdate:
		return []OutputLabel{{Name: "old", Authored: true}, {Name: "new", Authored: true}}, nil
	}
	// Every other node's exact row already carries its own labels: a
	// projection's are its aliases, a scan's are its stored column names, an
	// aggregate's are its key and call names. Only a join qualifies, and only
	// the arms above reach one.
	typ, err := exactLogicalResultType(op, md, rows)
	if err != nil {
		return nil, err
	}
	return rowLabels(typ, op)
}

// exactLogicalLegLabels labels one join leg: the leg's own row, unqualified.
func exactLogicalLegLabels(
	op logical.LogicalOperator,
	md *recordlayer.RecordMetaData,
	env *logicalLabelScope,
) ([]OutputLabel, error) {
	// An UNNEST publishes its AS/AT columns rather than its whole element row.
	// Every other leg uses the same label walk, including pending CTE types
	// behind transparent wrappers and duplicate names in derived projections.
	if _, isUnnest := op.(*logical.LogicalUnnest); isUnnest {
		return legLabelsForType(op, nil)
	}
	return exactLogicalOutputLabels(op, md, env)
}

// legLabelsForType is logicalLegFields' naming rule with the qualifier left
// off. A scalar leg still contributes exactly one column named for its source,
// which is the label SQL gives it.
func legLabelsForType(op logical.LogicalOperator, typ values.Type) ([]OutputLabel, error) {
	if unnest, ok := op.(*logical.LogicalUnnest); ok {
		fields := boundUnnestLegColumns(unnest)
		if fields == nil {
			return nil, fmt.Errorf("lateral source has no exact bound output labels")
		}
		// SQL labels may repeat even though the physical slots have unique keys.
		// Both are the statement's own aliases.
		labels := make([]OutputLabel, 0, len(fields))
		if unnest.Alias != "" {
			labels = append(labels, OutputLabel{Name: unnest.Alias, Authored: true})
		}
		if unnest.AtAlias != "" {
			labels = append(labels, OutputLabel{Name: unnest.AtAlias, Authored: true})
		}
		return labels, nil
	}
	if record, ok := typ.(*values.RecordType); ok {
		labels := make([]OutputLabel, len(record.Fields))
		for i, field := range record.Fields {
			// The row's own field names, VERBATIM. These labels are published
			// as a derived source's columns, and a reference resolves against
			// them; folding here registered a column under a name the row
			// flowing beneath it does not carry.
			labels[i] = OutputLabel{Name: field.Name}
		}
		return labels, nil
	}
	alias := unicode15.ToUpperString(sourceAlias(op))
	if alias == "" {
		return nil, fmt.Errorf("scalar logical leg %T has no source alias", op)
	}
	return []OutputLabel{{Name: alias}}, nil
}

func rowLabels(typ values.Type, op logical.LogicalOperator) ([]OutputLabel, error) {
	record, ok := typ.(*values.RecordType)
	if !ok {
		alias := unicode15.ToUpperString(sourceAlias(op))
		if alias == "" {
			return nil, fmt.Errorf("scalar logical row %T has no source alias", op)
		}
		return []OutputLabel{{Name: alias}}, nil
	}
	labels := make([]OutputLabel, len(record.Fields))
	for i, field := range record.Fields {
		// Verbatim, for the same reason as legLabelsForType above it.
		labels[i] = OutputLabel{Name: field.Name}
	}
	return labels, nil
}

// projectionSlotSQLName is the SQL name of one projected slot: the alias when
// the item carries one, the reference's own bare segment when the parse tree
// captured one, else the rendering with a leading qualifier stripped.
// Qualification is parse-tree segment count, never punctuation recovered from
// a rendering — a quoted one-segment column named "A.B" has Bare="A.B" and
// keeps that literal dot. VERBATIM: every branch produces a name already
// normalized at the parse boundary, so re-folding here would only destroy the
// one spelling that carries information, a quoted identifier's case (`AS "x"`
// once emitted a column named X, which no reference to it could spell). Shared
// by the exact result type, which then applies the constructor's dedup, and by
// the label derivation, which must not.
func projectionSlotSQLName(typed *logical.LogicalProject, i int) string {
	name := typed.Projections[i]
	if i < len(typed.Aliases) && typed.Aliases[i] != "" &&
		!(i < len(typed.AliasMinted) && typed.AliasMinted[i]) {
		return typed.Aliases[i]
	}
	if i < len(typed.ProjectionRefs) && typed.ProjectionRefs[i].Present {
		return typed.ProjectionRefs[i].Bare
	}
	if dot := strings.LastIndexByte(name, '.'); dot >= 0 {
		return name[dot+1:]
	}
	return name
}

// projectionSlotAuthored reports slot i's recorded name provenance
// (LogicalProject.SQLNameAuthored). An unrecorded slot is not authored.
func projectionSlotAuthored(typed *logical.LogicalProject, i int) bool {
	return i < len(typed.SQLNameAuthored) && typed.SQLNameAuthored[i]
}

// quantifierLabels renames labels as a quantifier's row names them
// (QuantifierColumnNames); a renamed column's name is the statement's.
func quantifierLabels(labels []OutputLabel) []OutputLabel {
	names := QuantifierColumnNames(OutputLabelNames(labels))
	var renamed []OutputLabel
	for i, label := range labels {
		if names[i] == label.Name {
			continue
		}
		if renamed == nil {
			renamed = append([]OutputLabel(nil), labels...)
		}
		renamed[i] = OutputLabel{Name: names[i], Authored: true}
	}
	if renamed == nil {
		return labels
	}
	return renamed
}

// quantifierNamedRow is a recursive CTE's seed row as Java's union quantifier
// flows it: its fields named by QuantifierColumnNames over the seed's labels.
func quantifierNamedRow(seedBranch logical.LogicalOperator, seed values.Type, md *recordlayer.RecordMetaData, env cteRows) (values.Type, error) {
	record, ok := seed.(*values.RecordType)
	if !ok {
		return seed, nil
	}
	labels, err := exactLogicalOutputLabels(seedBranch, md, &logicalLabelScope{
		rows: env, labels: make(map[*logical.CTEProducer][]OutputLabel),
	})
	if err != nil || len(labels) != len(record.Fields) {
		return seed, nil
	}
	names := QuantifierColumnNames(OutputLabelNames(labels))
	if slices.Equal(names, OutputLabelNames(labels)) {
		return seed, nil
	}
	fields := append([]values.Field(nil), record.Fields...)
	for i := range fields {
		fields[i].Name = names[i]
		fields[i].Ordinal = i
	}
	return &values.RecordType{
		RecordName: record.RecordName,
		Nullable:   record.Nullable,
		Fields:     fields,
		Legs:       append([]values.RecordTypeLeg(nil), record.Legs...),
	}, nil
}
