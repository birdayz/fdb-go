// Portions derived from FoundationDB Record Layer (
// ValueIndexScanMatchCandidate.java, ValueIndexExpansionVisitor.java,
// OrderFunctionKeyExpression.java, TupleOrdering.java, and others),
// Copyright 2015-2020 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2021 Apple Inc. and the FoundationDB project authors
// Copyright 2024 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package cascades

import (
	"fdb.dev/internal/recordlayer/query/plan/cascades/predicates"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
)

// rowLayouts returns every row layout this candidate's records can have: the
// per-record-type layouts when the def supplied them, else the single flowed
// type.
func (c *ValueIndexScanMatchCandidate) rowLayouts() []values.Type {
	if len(c.recordTypeRowTypes) > 0 {
		return c.recordTypeRowTypes
	}
	return []values.Type{c.flowedType}
}

// orderingKeyLayout returns the ONE row layout this candidate's ordering keys
// may be domained in, or nil.
//
// The layout is the RECORD's row layout, never the per-index entry layout, and
// that is what makes the intersection merge work: a primary-key intersection's
// premise is exactly one common record type, and its comparison keys exist to
// be compared ACROSS legs. Per-index domains would hand two legs two different
// tokens for the same primary-key column, and the merged ordering would be
// empty. It also sits consistently beside the *RecordTypeValue discriminators
// that share the same comparison-key list — those are record-level too.
//
// Fails closed on more than one layout rather than picking one: a multi-record
// -type index has no single row whose ordinals mean anything, and choosing
// layouts[0] would stamp one record type's ordinals onto another's rows.
func (c *ValueIndexScanMatchCandidate) orderingKeyLayout() *values.RecordType {
	layouts := c.rowLayouts()
	if len(layouts) != 1 {
		return nil
	}
	rt, isRecord := layouts[0].(*values.RecordType)
	if !isRecord {
		return nil
	}
	return rt
}

// bakeOrderingColumn resolves a METADATA column name (an index key column, a
// primary-key column) to a domained ordinal in the candidate's record row
// layout, so the ordering key it mints carries an identity instead of a display
// name. A name that does not resolve returns nil: unresolved FieldValues are no
// longer Values, and an unaddressable ordering key must decline the claim.
//
// Resolution is UNIQUE-match, matching the runtime authority this key is
// verified against (bakedIntersectionKeys): first-matching a name against a
// duplicate-named layout would silently bake some other column's slot. A key
// column is baked by its whole field path (bakeOrderingPath), so a nested leaf
// never stands for a top-level field of the same name.
func (c *ValueIndexScanMatchCandidate) bakeOrderingColumn(name string) values.Value {
	return bakeOrderingColumnIn(c.orderingKeyLayout(), name)
}

// bakeOrderingPath is bakeOrderingColumn over a key column's field path, each
// step resolved by its unique name in the record it descends.
func (c *ValueIndexScanMatchCandidate) bakeOrderingPath(path []string) values.Value {
	layout := c.orderingKeyLayout()
	if len(path) == 1 {
		return bakeOrderingColumnIn(layout, path[0])
	}
	if layout == nil || len(path) == 0 {
		return nil
	}
	root, ok := orderingKeyCarrier(layout)
	if !ok {
		return nil
	}
	return resolveUpperFieldPath(root, path)
}

// keyColumnPath is key column i's field path (nil for a column that reads no
// field path, such as an exploded element).
func (c *ValueIndexScanMatchCandidate) keyColumnPath(i int) []string {
	described := c.indexColumns()
	if described == nil || i < 0 || i >= len(described.keyColumns) {
		return nil
	}
	return layoutFieldPath(described.keyColumns[i].path)
}

// nestedKeyColumnPath is keyColumnPath for a nested leaf only.
func (c *ValueIndexScanMatchCandidate) nestedKeyColumnPath(i int) []string {
	if path := c.keyColumnPath(i); len(path) > 1 {
		return path
	}
	return nil
}

// columnPaths returns the nested field path of every key and value column,
// nil for a top-level one, for the plan's column metadata.
func (c *ValueIndexScanMatchCandidate) columnPaths() (keyPaths, valuePaths [][]string) {
	described := c.indexColumns()
	if described == nil {
		return nil, nil
	}
	nested := func(columns []keyExpansionColumn) [][]string {
		var out [][]string
		for i, column := range columns {
			if len(column.path) > 1 {
				if out == nil {
					out = make([][]string, len(columns))
				}
				out[i] = layoutFieldPath(column.path)
			}
		}
		return out
	}
	return nested(described.keyColumns), nested(described.valueColumns)
}

// trimmableKeyColumnNames are the key columns a primary-key column of the same
// name is trimmed against: top-level fields only, as Java's trimPrimaryKey
// compares key expressions: CARDINALITY(x), S.X and fan-out elements are not
// the root field X.
func (c *ValueIndexScanMatchCandidate) trimmableKeyColumnNames() []string {
	names := make([]string, 0, len(c.columnNames))
	duplicates := c.duplicateProducingColumns()
	for i, name := range c.columnNames {
		if duplicates[i] {
			continue
		}
		if i < len(c.columnFunctions) && c.columnFunctions[i] == FunctionKindCardinality {
			continue
		}
		if c.nestedKeyColumnPath(i) != nil {
			continue
		}
		names = append(names, name)
	}
	return names
}

// keyColumnCanExtendOrderingClaim is values.ColumnCanExtendOrderingClaim for
// key column i, answered for a nested leaf by the type its path reads.
func (c *ValueIndexScanMatchCandidate) keyColumnCanExtendOrderingClaim(i int) bool {
	path := c.nestedKeyColumnPath(i)
	if path == nil {
		return values.ColumnCanExtendOrderingClaim(c.orderingKeyLayout(), c.columnNames[i])
	}
	if i < len(c.keyComponentTypes) && c.keyComponentTypes[i] != nil &&
		c.keyComponentTypes[i].Code() != values.TypeCodeUnknown {
		return !values.TypeTerminatesOrderingClaim(c.keyComponentTypes[i])
	}
	leaf := c.bakeOrderingPath(path)
	return leaf != nil && !values.TypeTerminatesOrderingClaim(leaf.Type())
}

// floatQuestionColumnNames is columnNames with a nested leaf's name blanked:
// it is no top-level column, so a name-keyed float question must not find one
// (a blank name could be a float).
func (c *ValueIndexScanMatchCandidate) floatQuestionColumnNames() []string {
	names := append([]string(nil), c.columnNames...)
	for i := range names {
		if c.nestedKeyColumnPath(i) != nil {
			names[i] = ""
		}
	}
	return names
}

// bakeOrderingColumnIn is bakeOrderingColumn's body, shared with the
// primary-scan candidate: both mint their matched ordering parts from a
// metadata column-name list against the one record row layout the scan flows,
// and both feed the same set-operation merge, so they must agree on the domain
// token or the merge collapses.
func bakeOrderingColumnIn(layout *values.RecordType, name string) values.Value {
	if layout == nil {
		return nil
	}
	ordinal, unique := uniqueUpperFieldIndex(layout, name)
	if !unique {
		return nil
	}
	root, ok := orderingKeyCarrier(layout)
	if !ok {
		return nil
	}
	resolved, err := values.ResolveFieldOrdinals(root, []int{ordinal})
	if err != nil {
		return nil
	}
	return resolved
}

// resolvedColumnsInRow converts metadata column labels into immutable,
// QOV-rooted ordinal accesses against the one authoritative row layout. It is
// intentionally all-or-nothing: a missing or duplicate label makes the whole
// key unavailable instead of returning a partially typed key whose remaining
// coordinates could be mistaken for a complete primary key.
func resolvedColumnsInRow(layout values.Type, columns []string) []values.Value {
	if len(columns) == 0 {
		return nil
	}
	record, ok := layout.(*values.RecordType)
	if !ok || record == nil {
		return nil
	}
	root, ok := orderingKeyCarrier(record)
	if !ok {
		return nil
	}
	result := make([]values.Value, len(columns))
	for i, column := range columns {
		ordinal, unique := uniqueUpperFieldIndex(record, column)
		if !unique {
			return nil
		}
		resolved, err := values.ResolveFieldOrdinals(root, []int{ordinal})
		if err != nil {
			return nil
		}
		result[i] = resolved
	}
	return result
}

// orderingKeyCarrier mints the stable owner-current phase root for metadata
// ordering keys over a record row. Independent scan candidates over the same
// exact row type must state the same root: their primary-key suffixes are
// compared across legs when an intersection ordering is merged. A fresh unique
// correlation per candidate makes the same (domain, ordinal) look like two
// different columns and silently deletes the merge ordering.
//
// The values-owned layout factory is the only legal way to mint this tagged
// current root. The identity tile states the ordinary scan representation; no
// source windows are needed because these keys address the emitted row itself.
func orderingKeyCarrier(record *values.RecordType) (values.QuantifiedObjectValue, bool) {
	if record == nil {
		return nil, false
	}
	var tiles []values.OrdinalTileSpec
	if width := len(record.Fields); width > 0 {
		tiles = []values.OrdinalTileSpec{{Start: 0, Width: width, Kind: values.OrdinalTileFlat}}
	}
	layout, err := values.NewOrdinalLayoutForCarrierType(record, tiles, nil)
	if err != nil {
		return nil, false
	}
	return layout.Carrier(), true
}

// orderingColumnValue is ColumnValue for the ordering-key mint: the same Value
// shape, with the plain-field case carrying its resolved identity.
//
// A CARDINALITY column is no column of the row layout: it is the function over
// its argument baked like any key column, so it is minted on the same carrier
// root and compares as a whole Value against the request's.
func (c *ValueIndexScanMatchCandidate) orderingColumnValue(i int) values.Value {
	if i < len(c.columnFunctions) && c.columnFunctions[i] != "" {
		if _, isOrder := OrderFunctionDirection(c.columnFunctions[i]); !isOrder {
			if c.columnFunctions[i] != FunctionKindCardinality {
				return c.keyValueOverOrderingCarrier(i)
			}
			argument := c.bakeOrderingPath(c.keyColumnPath(i))
			if argument == nil {
				return nil
			}
			return values.NewCardinalityValue(argument)
		}
		// An order-wrapped column ORDERS BY its underlying field — the
		// wrapper only changes the physical encoding and the direction,
		// which columnMatchedSortOrder carries separately. Java derives the
		// same split by simplifying ToOrderedBytesValue(fv) to (fv,
		// direction) when minting ordering parts
		// (OrderingValueComputationRuleSet's ToOrderedBytes rule).
	}
	path := c.keyColumnPath(i)
	if len(path) == 0 {
		return nil
	}
	return c.bakeOrderingPath(path)
}

// keyValueOverOrderingCarrier is key column i's Value as the expansion built
// it (FunctionKeyExpression.toValue), re-rooted on the ordering carrier the
// baked columns use.
func (c *ValueIndexScanMatchCandidate) keyValueOverOrderingCarrier(i int) values.Value {
	expansion := c.indexExpansion()
	layout := c.orderingKeyLayout()
	if expansion == nil || layout == nil || i < 0 || i >= len(expansion.keyValues) ||
		expansion.keyValues[i] == nil {
		return nil
	}
	root, ok := orderingKeyCarrier(layout)
	if !ok {
		return nil
	}
	translation := values.NewTranslationMapBuilder().
		When(expansion.base.Correlation()).
		Then(func(_ values.CorrelationIdentifier, _ values.Value) values.Value { return root }).
		Build()
	translated, err := values.TranslateCorrelationsChecked(expansion.keyValues[i], translation)
	if err != nil {
		return nil
	}
	return translated
}

// FunctionKindCardinality is the columnFunctions entry marking a key column as
// CARDINALITY(field). Matches the "cardinality" function-key name on the
// record-layer side so the bridge is name-stable across the two layers.
const FunctionKindCardinality = "cardinality"

// Order-function column tags — the four OrderFunctionKeyExpression names
// (OrderFunctionKeyExpressionFactory.java:44-48: "order_" + Direction
// lowercased). A key column carrying one stores the TupleOrdering encoding of
// its field, so its candidate-side Value is ToOrderedBytesValue(field,
// direction) (OrderFunctionKeyExpression.toValue,
// OrderFunctionKeyExpression.java:99-103) and its matched ordering direction
// is the function's, not the tuple-natural ascending.
const (
	FunctionKindOrderAscNullsFirst  = "order_asc_nulls_first"
	FunctionKindOrderAscNullsLast   = "order_asc_nulls_last"
	FunctionKindOrderDescNullsFirst = "order_desc_nulls_first"
	FunctionKindOrderDescNullsLast  = "order_desc_nulls_last"
)

// OrderFunctionDirection maps an order-function name to its TupleOrdering
// direction; ok=false for any other function name.
//
// EXACT match, not case-folded. Java never classifies by name at all — it holds
// the direction as a field on OrderFunctionKeyExpression and dispatches on the
// type — and it registers the four builders under names already lowercased
// (OrderFunctionKeyExpressionFactory: `FUNCTION_NAME_PREFIX +
// direction.name().toLowerCase(Locale.ROOT)`), so no upper-case spelling can
// name a built-in order function in either engine.
//
// Folding case here was not a harmless convenience. RegisterFunction is public
// API over a CASE-SENSITIVE map (key_expression.go), so an application may
// register its own evaluator under `ORDER_ASC_NULLS_FIRST`; the record layer
// would then encode that column with the application's function while the
// planner classified it as the built-in tuple-order encoding, deriving ordered
// ranges — or eliminating a sort — from bytes nothing ever wrote in that order.
// Exact match keeps this consistent with isOrderFunctionName
// (order_function_key_expression.go), which never folded.
func OrderFunctionDirection(name string) (values.OrderedBytesDirection, bool) {
	switch name {
	case FunctionKindOrderAscNullsFirst:
		return values.OrderedBytesAscNullsFirst, true
	case FunctionKindOrderAscNullsLast:
		return values.OrderedBytesAscNullsLast, true
	case FunctionKindOrderDescNullsFirst:
		return values.OrderedBytesDescNullsFirst, true
	case FunctionKindOrderDescNullsLast:
		return values.OrderedBytesDescNullsLast, true
	default:
		return 0, false
	}
}

// matchedSortOrderForDirection maps a TupleOrdering direction to the matched
// sort order of a FORWARD scan over entries encoded in that direction — the
// entry bytes ARE the direction's ordering, so a forward scan yields it
// directly and a reverse scan yields its polar opposite (Java: TupleOrdering
// .Direction ↔ OrderingPart sort-order mapping in OrderingValueComputationRuleSet).
func matchedSortOrderForDirection(dir values.OrderedBytesDirection) MatchedSortOrder {
	switch dir {
	case values.OrderedBytesAscNullsLast:
		return MatchedSortOrderAscendingNullsLast
	case values.OrderedBytesDescNullsFirst:
		return MatchedSortOrderDescendingNullsFirst
	case values.OrderedBytesDescNullsLast:
		return MatchedSortOrderDescending
	default:
		return MatchedSortOrderAscending
	}
}

// flipMatchedSortOrder is the polar opposite (reverse scan) of a matched sort
// order: ASC_NULLS_FIRST ↔ DESC_NULLS_LAST, ASC_NULLS_LAST ↔ DESC_NULLS_FIRST
// — byte-order reversal flips direction AND null placement together.
func flipMatchedSortOrder(s MatchedSortOrder) MatchedSortOrder {
	switch s {
	case MatchedSortOrderAscending:
		return MatchedSortOrderDescending
	case MatchedSortOrderDescending:
		return MatchedSortOrderAscending
	case MatchedSortOrderAscendingNullsLast:
		return MatchedSortOrderDescendingNullsFirst
	default:
		return MatchedSortOrderAscendingNullsLast
	}
}

// columnMatchedSortOrder returns the matched sort order of column i for a scan
// in the given direction: tuple-natural ascending for a plain column, the
// order function's direction for an order-wrapped one.
func (c *ValueIndexScanMatchCandidate) columnMatchedSortOrder(i int, isReverse bool) MatchedSortOrder {
	order := MatchedSortOrderAscending
	if i < len(c.columnFunctions) {
		if dir, isOrder := OrderFunctionDirection(c.columnFunctions[i]); isOrder {
			order = matchedSortOrderForDirection(dir)
		}
	}
	if isReverse {
		return flipMatchedSortOrder(order)
	}
	return order
}

// ComputeMatchedOrderingParts computes ordering parts for each index
// column, using bound comparison ranges from the match info. Ports
// Java's ValueIndexLikeMatchCandidate.computeMatchedOrderingParts.
func (c *ValueIndexScanMatchCandidate) ComputeMatchedOrderingParts(
	matchInfo MatchInfo,
	sortParameterIDs []values.CorrelationIdentifier,
	isReverse bool,
) []*MatchedOrderingPart {
	if !c.canProduceScanPlan() {
		return nil
	}
	regularInfo := matchInfo.GetRegularMatchInfo()
	bindings := regularInfo.GetParameterBindingMap()
	scan := &matchedOrderingScan{
		c:        c,
		bindings: bindings,
		prefix:   c.ComputeBoundParameterPrefixMap(bindings),
		// Signed-zero-widened equality can claim its own order but not carry a
		// suffix, even when it fills the last index coordinate.
		suffixCarried: true,
		isReverse:     isReverse,
	}
	scan.duplicateProducingColumns = c.duplicateProducingColumns()
	// Share physical float classification with the plan-side splitKeyOrder.
	scan.columnCouldBeFloat = plans.IndexColumnCouldBeFloat(c.keyComponentTypes, c.orderingKeyLayout(), c.floatQuestionColumnNames(), scan.duplicateProducingColumns)
	for _, paramID := range sortParameterIDs {
		if !scan.extendWithParameter(paramID) {
			break
		}
	}

	// Go synthesizes Java's full-key PK placeholders only after the whole key
	// carries suffix order; trimming affects order, not universal-index storage.
	if scan.passed == len(c.columnNames) && scan.suffixCarried {
		scan.appendPKSuffixParts()
	}
	return scan.parts
}

// matchedOrderingScan is the mutable state of one ComputeMatchedOrderingParts
// walk over the sort parameters.
type matchedOrderingScan struct {
	c                         *ValueIndexScanMatchCandidate
	bindings                  map[values.CorrelationIdentifier]*predicates.ComparisonRange
	prefix                    map[values.CorrelationIdentifier]*predicates.ComparisonRange
	duplicateProducingColumns []bool
	columnCouldBeFloat        func(int) bool
	isReverse                 bool
	parts                     []*MatchedOrderingPart
	suffixCarried             bool
	// The suffix requires every key position passed, including pinned fan-out.
	passed int
}

// extendWithParameter processes one sort parameter and reports whether the
// walk continues to the next one.
func (s *matchedOrderingScan) extendWithParameter(paramID values.CorrelationIdentifier) bool {
	c := s.c
	idx := -1
	for i, alias := range c.sargableAliases {
		if alias == paramID {
			idx = i
			break
		}
	}
	if idx < 0 || idx >= len(c.columnNames) {
		return false
	}

	cr := s.bindings[paramID]
	// Java skips equality-pinned exploded elements; ranges stop ordering.
	// Widened signed-zero equality cannot carry a suffix either.
	if s.duplicateProducingColumns[idx] {
		if plans.EqualityPinsSinglePhysicalKeyOnColumn(s.prefix[paramID], s.columnCouldBeFloat(idx)) {
			s.passed++
			return true
		}
		return false
	}

	return s.claimParameter(paramID, idx, cr)
}

// claimParameter classifies one resolved sort parameter and emits its ordering
// part when the claim may extend; it reports whether the walk continues.
func (s *matchedOrderingScan) claimParameter(paramID values.CorrelationIdentifier, idx int, cr *predicates.ComparisonRange) bool {
	c := s.c
	// Use the candidate's column Value (FieldValue, or
	// CardinalityValue(FieldValue) for a function-keyed column) so the
	// ordering part carries the SAME Value the query's sort key does —
	// resolved against the record row layout it indexes, so the key states
	// a column identity rather than a display name.
	// An ordering claim terminates at a coordinate whose physical key order
	// is not its logical order. A FLOAT/DOUBLE column is such a coordinate:
	// NaN payloads pack into two disjoint blocks (negative NaN before -Inf,
	// positive NaN after +Inf) while the comparator ranks every NaN equal
	// and greatest. Stop before emitting it — and, because the loop stops,
	// the PK-suffix continuation below is skipped too, which is required:
	// all NaNs are ONE logical tie class split across two physical ranges,
	// so no later column is ordered within that tie.
	//
	// A coordinate PINNED to one physical key is exempt, float or not: it
	// is FIXED, not sorted, so it claims no order and the columns after it
	// stay claimable. The duplicate-producing arm above does NOT cover this
	// — it is gated on duplicateProducingColumns[idx] and never sees an
	// ordinary column. Ask the plan-side authorities instead — the same
	// EqualityBoundCoordinateClaimsOwnOrder / EqualityPinsSinglePhysicalKey
	// OnColumn pair splitKeyOrder consults, fed the same per-coordinate
	// type answer (IndexColumnCouldBeFloat) — so the two derivations
	// classify every coordinate alike: a widened equality claims its own
	// order on both sides (SORTED there), a pinned equality is FIXED on both
	// sides even after a widened one, and nothing after a widened
	// coordinate is claimed sorted on either.
	//
	// TWO questions, deliberately asked separately, because a signed-zero
	// float equality answers them differently and answering both with one
	// predicate is what previously cost this coordinate its own claim:
	//
	//   claimsOwnOrder  — may THIS column be emitted as an ordering part?
	//   carriesTheSuffix — may LATER columns claim order THROUGH it?
	//
	// A zero-valued float equality spans BOTH signed zeros. It therefore
	// pins no single key and cannot carry the suffix (a later column
	// restarts at the block boundary), yet the executor's range set opens
	// the two zero blocks in KEY ORDER — reversed wholesale under a reverse
	// scan. So it claims its own order while terminating the suffix.
	//
	// That enumeration order is the WHOLE ground. Do not reason instead that
	// the admitted rows share one logical value and so satisfy any ORDER BY:
	// the predicate comparator and the sort comparator disagree on signed
	// zeros by design (see plans.EqualityBoundCoordinateClaimsOwnOrder), so
	// the claim is directional and a DESC request is not free.
	canExtend := c.keyColumnCanExtendOrderingClaim(idx)
	claimsOwnOrder := plans.EqualityBoundCoordinateClaimsOwnOrder(cr) || canExtend
	// canExtend ("this column is not a float") still short-circuits: a
	// non-float coordinate has no signed zero, so it carries the suffix
	// whether it is equality-bound or merely sorted.
	//
	// A FLOAT coordinate must prove it pins, and the operand alone cannot
	// prove it. An IN-list binding arrives UNKNOWN-typed, which the
	// operand-only predicate reads as "not a float" and pins on — so the
	// per-binding leg advertised a PK order the runtime signed-zero widening
	// does not deliver. Ask the column-aware authority, the same one the
	// plans-side derivation asks per coordinate (splitKeyOrder's pins), so
	// neither half can classify this coordinate differently from the other.
	pinsOneKey := plans.EqualityPinsSinglePhysicalKeyOnColumn(cr, s.columnCouldBeFloat(idx))
	carriesTheSuffix := canExtend || pinsOneKey
	// Past a coordinate that does not carry the suffix, only a coordinate
	// PINNED to one physical key may still be emitted: every admitted row
	// carries its one value within every block of the widened coordinate,
	// so it is FIXED everywhere in the stream (`d = 0.0 AND b = 1` binds B
	// FIXED; the plan-side rich form says the same). A coordinate that is
	// merely sorted, or itself widened, restarts at each block boundary and
	// is not ordered across the stream, so it ends the claim here — and the
	// PK suffix stays refused (suffixCarried) whatever follows.
	if !s.suffixCarried && !pinsOneKey {
		return false
	}
	if !claimsOwnOrder {
		return false
	}

	return s.emitOrderingPart(paramID, idx, cr, carriesTheSuffix)
}

// emitOrderingPart emits the ordering part of a coordinate that may claim its
// own order; it reports whether the walk continues.
func (s *matchedOrderingScan) emitOrderingPart(paramID values.CorrelationIdentifier, idx int, cr *predicates.ComparisonRange, carriesTheSuffix bool) bool {
	c := s.c
	colValue := c.orderingColumnValue(idx)
	if colValue == nil {
		return false
	}

	// A plain column orders tuple-naturally; an order-wrapped column
	// orders in its function's direction (forward scan), flipped whole —
	// direction and null placement together — under a reverse scan.
	sortOrder := c.columnMatchedSortOrder(idx, s.isReverse)

	s.parts = append(s.parts, NewMatchedOrderingPart(paramID, colValue, cr, sortOrder))
	s.passed++

	// Emitted, but nothing may claim order THROUGH it. Recording the
	// refusal AFTER the append rather than breaking before it is the whole
	// point of the split: the coordinate keeps its own claim. The PK
	// suffix, however, must be refused — the equality spans two physical
	// blocks, so a later sorted column restarts at the boundary and is not
	// ordered across them (do not call this a "tie class": for signed zeros
	// the two comparators disagree, so the admitted rows are two sort
	// values, not one) — and the loop continuing for pinned coordinates
	// does not refuse it either: the gate below counts emitted parts
	// against the key length, and a fully pinned tail fills that count.
	if !carriesTheSuffix {
		s.suffixCarried = false
	}
	return true
}

// appendPKSuffixParts appends the trimmed primary-key suffix parts.
func (s *matchedOrderingScan) appendPKSuffixParts() {
	c := s.c
	for _, col := range plans.TrimmedPKSuffix(c.trimmableKeyColumnNames(), c.pkColumnNames) {
		// The suffix terminates on the same rule as the key columns: a
		// FLOAT/DOUBLE PK column cannot extend the claim.
		if !values.ColumnCanExtendOrderingClaim(c.orderingKeyLayout(), col) {
			break
		}
		colValue := c.bakeOrderingColumn(col)
		if colValue == nil {
			break
		}
		sortOrder := MatchedSortOrderAscending
		if s.isReverse {
			sortOrder = MatchedSortOrderDescending
		}
		// PK parts have no sargable alias by design; the parameter id
		// is only informational on MatchedOrderingPart (no production
		// consumer reads it), so a fresh identifier is used.
		s.parts = append(s.parts, NewMatchedOrderingPart(
			values.UniqueCorrelationIdentifier(), colValue, nil, sortOrder))
	}
}

// orderingColumns states what each key column orders the scan plan by: a
// plain field tuple-natural ascending, an order-wrapped field in the function's
// direction, a CARDINALITY column by the cardinality of its field. ok=false
// when the key carries another shape.
func (c *ValueIndexScanMatchCandidate) orderingColumns() ([]plans.IndexOrderingColumn, bool) {
	if !c.canProduceScanPlan() || c.rootKeyExpression == nil {
		return nil, false
	}
	described := c.indexColumns()
	columns := make([]plans.IndexOrderingColumn, len(described.keyColumns))
	for i, column := range described.keyColumns {
		if described.keyDuplicates[i] {
			// FAN_OUT contributes no Value: a pinned element is skipped,
			// and an unpinned element ends the plan's ordering.
			continue
		}
		if len(column.path) == 0 && column.function == "" {
			return nil, false
		}
		switch column.function {
		case "":
		case FunctionKindCardinality:
			columns[i].Cardinality = true
		default:
			if direction, isOrder := OrderFunctionDirection(column.function); isOrder {
				columns[i].Direction = direction
				continue
			}
			expansion := c.indexExpansion()
			if expansion == nil || expansion.keyValues[i] == nil {
				return nil, false
			}
			columns[i].Key = expansion.keyValues[i]
			columns[i].KeyRoot = expansion.base.Correlation()
		}
	}
	return columns, true
}
