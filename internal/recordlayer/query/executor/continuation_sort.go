// Portions derived from FoundationDB Record Layer (RecordQueryPlanner.java,
// MemorySortCursor.java, RecordQuerySortPlan.java, AccumulatorState.java,
// and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2021 Apple Inc. and the FoundationDB project authors
// Copyright 2021 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package executor

import (
	"encoding/json"
	"fmt"
	"math/big"

	sortingpb "fdb.dev/internal/pb/sorting"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/vectorcodec"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
	"fdb.dev/pkg/recordlayer"
	"google.golang.org/protobuf/proto"
)

// sortInnerExhaustedMarker rides the proto's minimum_key field as the Go-owned
// EMIT-PHASE discriminator: the sort plan is a Go extension on the CASCADES path
// (Java's Cascades has no physical sort operator; its legacy RecordQueryPlanner
// does, and mints these tokens — so "Java can neither produce nor consume these
// continuations" stood here and was false. Go cannot consume a Java-minted one
// because the payloads differ, which is the property that actually holds), and
// Go's fill phase never uses minimum_key — in Java's own
// MemorySortCursor the field's presence likewise means "rows were already
// emitted". A present marker means the INNER WAS EXHAUSTED when the
// continuation was taken (a per-row emit-phase continuation): resume must go
// straight to emit over the restored remaining buffer — re-running the fill
// loop would re-scan the inner from scratch and duplicate every restored row
// (Go's buffer is a slice, not Java's key-deduped scratchpad map).
var sortInnerExhaustedMarker = []byte{1}

// encodeSortContinuation serializes the sort cursor's state using
// Java's MemorySortContinuation proto. The buffered records are
// serialized as JSON bytes in the SortedRecord.message field.
// Java uses protobuf-serialized records; Go serializes each buffered row's
// positional data (field names + a typed-codec slot blob) as JSON in that
// Go-owned field.
//
// innerExhausted=true is the EMIT-PHASE form (sortEmitContinuation): buf is the
// REMAINING sorted output and the inner continuation is omitted (the inner is
// done); the minimum_key marker tells decode to resume in emit phase.
func encodeSortContinuation(
	innerCont recordlayer.RecordCursorContinuation,
	buf []QueryResult,
	innerExhausted bool,
) ([]byte, error) {
	var innerBytes []byte
	if innerCont != nil && !innerExhausted {
		var err error
		innerBytes, err = innerCont.ToBytes()
		if err != nil {
			return nil, err
		}
	}

	msg := &sortingpb.MemorySortContinuation{
		Continuation: innerBytes,
	}
	if innerExhausted {
		msg.MinimumKey = sortInnerExhaustedMarker
	}

	for _, qr := range buf {
		srBytes, err := encodeSortRecord(qr)
		if err != nil {
			return nil, err
		}
		msg.Records = append(msg.Records, srBytes)
	}

	return proto.Marshal(msg)
}

func encodeSortRecord(qr QueryResult) ([]byte, error) {
	// Errors are PROPAGATED, never swallowed into a skipped record: a
	// dropped buffer row would silently vanish from the sorted output on
	// resume (wrong results, no error).
	//
	// PAYLOAD FORMAT (Go-owned): the SortedRecord proto mirrors Java's
	// byte-for-byte and cannot grow fields, but Go already stores a JSON
	// datum in `message` where Java stores record-proto bytes — the
	// payload inside the opaque field is ours to version. The ONE format
	// is a 3-element JSON array [_, _, positional]; the decoder rejects
	// every other shape (the pre-release object/2-element tolerances are
	// deleted). Slot 1 was the QueryResult
	// .Complete flag, now RETIRED — the field is deleted, decode IGNORES slot 1,
	// and it is written as a constant `false` dead placeholder purely to keep the
	// 3-slot array shape wire-identical (no format-version bump).
	//
	// The Positional row is the SOLE runtime output row (there is no
	// name-keyed row), so a resumed sort buffer MUST carry it or the reader
	// rejects every buffered row after a page boundary. Slot 0 (formerly the
	// JSON datum) is null, slot 1 is the retired-Complete placeholder, slot 2
	// is the positional {n:[field names], b:<typed-codec slot blob>}. The slots
	// ride the typed codec (appendContSlice), NOT JSON: JSON collapses []byte to
	// a base64 string, every number to float64 (int64>2^53 rounds, a whole
	// DOUBLE re-narrows to int64), corrupting a BYTES/DOUBLE ORDER BY key whose
	// buffer straddles a page. `b` is a []byte, so json.Marshal base64-encodes
	// the blob (invalid UTF-8 in the typed bytes survives). Decode reconstructs
	// the PositionalRow via positionalTypeFromNames + readContSlice. A
	// pre-positional binary's object / 2-element payload, or an OLD 3-element
	// {n, s:[JSON slots]} payload (no `b`), carries no typed blob and is rejected
	// on decode (fail-closed — its slots are unreconstructable losslessly).
	// A buffered sort row without a positional layout cannot round-trip:
	// the strict decoder (rightly) rejects a 2-element payload, so
	// emitting one would mint a continuation THIS binary cannot resume.
	// Fail the encode loudly instead.
	if qr.Positional == nil || qr.Positional.Type == nil {
		return nil, fmt.Errorf("sort continuation: a buffered row has no positional layout — cannot encode a resumable continuation")
	}
	positional, err := encodeSortPositionalPayload(qr.Positional)
	if err != nil {
		return nil, err
	}
	payload := []any{nil, false, positional}
	jsonBytes, jErr := json.Marshal(payload)
	if jErr != nil {
		return nil, fmt.Errorf("failed to marshal sorted record for continuation: %w", jErr)
	}
	var pkBytes []byte
	if qr.PrimaryKey != nil {
		pkBytes = qr.PrimaryKey.Pack()
	}
	sr := &sortingpb.SortedRecord{
		PrimaryKey: pkBytes,
		Message:    jsonBytes,
	}
	srBytes, srErr := proto.Marshal(sr)
	if srErr != nil {
		return nil, fmt.Errorf("failed to marshal sorted record for continuation: %w", srErr)
	}
	return srBytes, nil
}

func encodeSortPositionalPayload(pos *PositionalRow) (map[string]any, error) {
	// THESE NAMES ARE values.ProjectionColumnName's OUTPUT, so they move
	// whenever the naming rule moves — and RFC-229 §2.3 moved them: a nested
	// projection's slots were spelled after the struct ROOT (`SELECT n.sk,
	// n.co` wrote ["N","N"]) and are now spelled by the resolved PATH
	// (["N.SK","N.CO"], or ["T1.N.SK", …] over a multi-source FROM). A token
	// therefore outlives the rule that minted it, and a binary reading an
	// older one sees names its own columns do not match.
	//
	// THAT BREAK IS ACCEPTED, on three grounds, recorded here because a
	// continuation change with no explanation is alarming on sight:
	//
	//  1. It fails CLOSED. The result set's positionalAligned
	//     (internal/relational/resultset) is deliberately all-or-nothing,
	//     so a stale token's row is rejected wholesale and every read returns
	//     a loud XX000 — there is no arm that repairs slots individually and
	//     therefore no way to serve N's value for column SK. A break that
	//     cannot produce a wrong row is categorically different from one that
	//     can, and the strictness is what buys that. Pinned, with the
	//     mutation showing a TOLERANT alignment check would start serving the
	//     wrong column silently, at internal/relational/resultset's
	//     TestResultSet_PreRFC229SortContinuationNamesFailClosed.
	//  2. NO JAVA-MINTED TOKEN CARRIES THESE NAMES. Stated carefully, because
	//     the obvious phrasing — "Java never mints this token" — is FALSE and
	//     was written here once: MemorySortContinuation is a JAVA proto, and
	//     Java's MemorySortCursorContinuation.toProto mints it from
	//     RecordQuerySortPlan, which the LEGACY RecordQueryPlanner constructs.
	//     What is true is narrower and sufficient. Java's CASCADES never builds
	//     a physical sort (RemoveSortRule must eliminate the logical sort or
	//     planning fails), so nothing on the shared planning path produces one;
	//     and the payload diverged independently of this change — Go writes
	//     each buffered row's positional datum into SortedRecord.message where
	//     Java writes record-proto bytes, a Go-owned format Java cannot decode.
	//     A Java-minted token therefore cannot reach this decoder at all, names
	//     or no names. The wire-compat hard line covers what the two engines
	//     SHARE — record and index format, key encoding, and the continuations
	//     Java mints AND Go reads — and this pairing is not among them.
	//  3. Pre-release, so a break confined to an in-flight sort continuation
	//     across a rolling upgrade is an acceptable cost.
	//
	// If any of the three stops holding, this needs a format-version bump and a
	// decode-side reconciliation, not a relaxed alignment check. The condition
	// to watch for (2) is NOT "if Java ever gains a physical sort" — Java has
	// had one all along, which is precisely why that tripwire was dead on
	// arrival. Watch instead for the PAYLOAD converging: if Go ever writes
	// record-proto bytes into SortedRecord.message, or a Java-minted token
	// becomes readable here by any route, then these names become an interop
	// surface and (2) has stopped holding.
	names := make([]string, len(pos.Type.Fields))
	for fi, f := range pos.Type.Fields {
		names[fi] = f.Name
	}
	blob, bErr := appendContSlice(nil, pos.Slots)
	if bErr != nil {
		return nil, fmt.Errorf("failed to encode sorted record slots for continuation: %w", bErr)
	}
	positional := map[string]any{
		"n": names,
		"b": blob, // typed-codec slot blob; json.Marshal base64-encodes []byte
	}
	// "p" — the per-row MATCH STATE of every null-supplying window, in window
	// order. It has to be carried because it cannot be recovered: an unmatched
	// outer-join leg and a matched leg whose columns are all SQL NULL have
	// identical slots and different meaning, so the slot blob alone cannot
	// answer the question the binder asks. Without it a resumed row reached
	// the binder with no match state at all and the read failed loudly
	// (`null-supplying window has no row match state`) — every buffered row
	// after a page boundary on a `LEFT JOIN … ORDER BY` was unreadable.
	//
	// Omitted entirely when the layout has no null-supplying window, so the
	// common token is byte-identical to before.
	if layout := pos.Layout; layout != nil {
		if sources := layout.NullSupplyingWindowSources(); len(sources) > 0 {
			matches := make([]bool, len(sources))
			for si, source := range sources {
				if pos.LayoutPresence == nil {
					return nil, fmt.Errorf("sort continuation: a buffered row's layout has %d null-supplying window(s) but the row carries no match state — encoding it would mint a token whose resumed rows cannot be read", len(sources))
				}
				matched, known := pos.LayoutPresence.MatchState(source)
				if !known {
					return nil, fmt.Errorf("sort continuation: null-supplying window %q has unknown match state — a guess here is an unmatched row served as matched", source.Correlation().Name())
				}
				matches[si] = matched
			}
			positional["p"] = matches
		}
	}
	return positional, nil
}

// decodeSortContinuation deserializes the MemorySortContinuation proto.
// Buffered STRUCT column slots (contValProtoMsg placeholders, see
// pendingProtoRowValue) rebuild as their ENCODED representation over resolve's
// metadata descriptors (resolvePendingProtoValues). A nil resolve is valid ONLY
// for buffers with no struct slots — a placeholder with no resolver fails the
// resume loudly, never silently.
//
// innerExhausted reports the emit-phase marker (sortInnerExhaustedMarker in
// minimum_key): true means the inner was exhausted when the continuation was
// taken and buf is the remaining SORTED output — the resumed cursor must go
// straight to emit (loaded=true), never re-run the fill loop.
func decodeSortContinuation(
	data []byte,
	resolve protoDescriptorResolver,
	expectedLayouts ...values.OrdinalLayout,
) (innerContinuation []byte, buf []QueryResult, innerExhausted bool, err error) {
	expectedLayout, expectedType, err := resolveExpectedSortLayout(expectedLayouts...)
	if err != nil {
		return nil, nil, false, err
	}
	msg := &sortingpb.MemorySortContinuation{}
	if err := recordlayer.UnmarshalAsJava(data, msg); err != nil {
		return nil, nil, false, fmt.Errorf("failed to unmarshal sort continuation: %w", err)
	}
	innerExhausted = len(msg.MinimumKey) > 0

	for i, srBytes := range msg.Records {
		qr, err := decodeSortRecord(i, srBytes, resolve, expectedLayout, expectedType)
		if err != nil {
			return nil, nil, false, err
		}
		buf = append(buf, qr)
	}

	return msg.Continuation, buf, innerExhausted, nil
}

func resolveExpectedSortLayout(expectedLayouts ...values.OrdinalLayout) (values.OrdinalLayout, *values.RecordType, error) {
	if len(expectedLayouts) > 1 {
		return nil, nil, fmt.Errorf("sort continuation: %d expected layouts, want at most one", len(expectedLayouts))
	}
	if len(expectedLayouts) == 0 {
		return nil, nil, nil
	}
	expectedLayout := expectedLayouts[0]
	if expectedLayout == nil || expectedLayout.CarrierKind() != values.OrdinalCarrierRecord || expectedLayout.Carrier() == nil {
		return nil, nil, fmt.Errorf("sort continuation: expected layout is not a concrete record carrier")
	}
	expectedType, ok := values.PhysicalCarrierType(expectedLayout).(*values.RecordType)
	if !ok || expectedType == nil {
		return nil, nil, fmt.Errorf("sort continuation: expected record layout carries %T", values.PhysicalCarrierType(expectedLayout))
	}
	return expectedLayout, expectedType, nil
}

func decodeSortRecord(
	i int,
	srBytes []byte,
	resolve protoDescriptorResolver,
	expectedLayout values.OrdinalLayout,
	expectedType *values.RecordType,
) (QueryResult, error) {
	// Errors are PROPAGATED, never swallowed into a skipped record: a
	// corrupt buffered record must fail the resume, not silently drop a
	// row from the sorted output (wrong results, no error).
	sr := &sortingpb.SortedRecord{}
	if pErr := recordlayer.UnmarshalAsJava(srBytes, sr); pErr != nil {
		return QueryResult{}, fmt.Errorf("failed to unmarshal sorted record %d in continuation: %w", i, pErr)
	}
	// SINGLE payload format (RFC-180 H6 — the pre-release tolerance
	// branches for the bare-object datum, the two-element array and the
	// lossy {n, s:[JSON slots]} form are deleted by the same argument
	// that deleted JSON tag 15: no shipped binary ever wrote them):
	// a 3-element JSON array whose slot 2 is {n:[names], b:<typed-codec
	// slot blob>}. Slots 0/1 are historical placeholders, ignored.
	// Anything else fails the resume loudly.
	var wrapper []json.RawMessage
	if jErr := json.Unmarshal(sr.Message, &wrapper); jErr != nil {
		return QueryResult{}, fmt.Errorf("failed to unmarshal sorted record %d payload in continuation: %w", i, jErr)
	}
	if len(wrapper) != 3 {
		return QueryResult{}, fmt.Errorf("sorted record %d payload has %d elements, want 3 — not a sort continuation this binary wrote", i, len(wrapper))
	}
	var pp struct {
		N []string `json:"n"`
		B []byte   `json:"b"` // typed-codec slot blob (base64 in JSON)
		P []bool   `json:"p"` // null-supplying window match state, in window order
	}
	if jErr := json.Unmarshal(wrapper[2], &pp); jErr != nil {
		return QueryResult{}, fmt.Errorf("failed to unmarshal sorted record %d positional payload in continuation: %w", i, jErr)
	}
	// A present positional always encodes at least the uvarint slot
	// count, so an empty blob is not a shape this binary produces.
	if len(pp.B) == 0 {
		return QueryResult{}, fmt.Errorf("sorted record %d has no typed slot blob — not a sort continuation this binary wrote; restart the query", i)
	}
	slots, _, sErr := readContSlice(pp.B)
	if sErr != nil {
		return QueryResult{}, fmt.Errorf("failed to decode sorted record %d slots in continuation: %w", i, sErr)
	}
	if len(slots) != len(pp.N) {
		return QueryResult{}, fmt.Errorf("sorted record %d: %d slots for %d column names — corrupt continuation", i, len(slots), len(pp.N))
	}
	// Rebuild STRUCT column slots (and struct elements inside ARRAY
	// slots) from their descriptor-less placeholders. Any failure —
	// no resolver, unresolvable type, bad payload — is a LOUD
	// error: a placeholder must never leak into the row domain.
	for si := range slots {
		rv, rErr := resolvePendingProtoValues(slots[si], resolve)
		if rErr != nil {
			return QueryResult{}, fmt.Errorf("failed to rebuild sorted record %d slot %d in continuation: %w", i, si, rErr)
		}
		slots[si] = rv
	}
	rowType, err := alignSortRowType(i, pp.N, slots, expectedType)
	if err != nil {
		return QueryResult{}, err
	}
	positional := &PositionalRow{Type: rowType, Slots: slots}
	if err := restoreSortRowPresence(i, positional, expectedLayout, pp.P); err != nil {
		return QueryResult{}, err
	}
	var pk tuple.Tuple
	if sr.PrimaryKey != nil {
		var pkErr error
		pk, pkErr = tuple.Unpack(sr.PrimaryKey)
		if pkErr != nil {
			return QueryResult{}, fmt.Errorf("failed to unpack sorted record %d primary key in continuation: %w", i, pkErr)
		}
	}
	return QueryResult{PrimaryKey: pk, Positional: positional}, nil
}

func alignSortRowType(i int, names []string, slots []any, expectedType *values.RecordType) (*values.RecordType, error) {
	if expectedType == nil {
		return positionalTypeFromNames(names), nil
	}
	if len(expectedType.Fields) != len(names) {
		return nil, fmt.Errorf(
			"sorted record %d: continuation has %d columns, selected plan expects %d",
			i, len(names), len(expectedType.Fields),
		)
	}
	for fieldOrdinal := range expectedType.Fields {
		if expectedType.Fields[fieldOrdinal].Name != names[fieldOrdinal] {
			return nil, fmt.Errorf(
				"sorted record %d: continuation column %d is %q, selected plan expects %q",
				i, fieldOrdinal, names[fieldOrdinal], expectedType.Fields[fieldOrdinal].Name,
			)
		}
	}
	for fieldOrdinal := range slots {
		if slotErr := validateContinuationDatum(slots[fieldOrdinal], expectedType.Fields[fieldOrdinal].FieldType); slotErr != nil {
			return nil, fmt.Errorf(
				"sorted record %d column %d (%q): %w",
				i, fieldOrdinal, expectedType.Fields[fieldOrdinal].Name, slotErr,
			)
		}
	}
	return expectedType, nil
}

func restoreSortRowPresence(i int, positional *PositionalRow, expectedLayout values.OrdinalLayout, matchBools []bool) error {
	if expectedLayout == nil {
		return nil
	}
	positional.Layout = expectedLayout
	// Restore the match state the encoder carried. A null-supplying
	// window's state is not derivable from the slots — a matched all-NULL
	// leg and an unmatched leg are identical there — so a row whose layout
	// needs it and whose token does not carry it is rejected rather than
	// served with a guess. That is the same fail-closed rule the column
	// alignment above uses, applied to the one fact the slots cannot state.
	sources := expectedLayout.NullSupplyingWindowSources()
	if len(sources) == 0 {
		return nil
	}
	if len(matchBools) != len(sources) {
		return fmt.Errorf(
			"sorted record %d: continuation carries %d null-supplying match state(s), selected plan has %d — restart the query",
			i, len(matchBools), len(sources))
	}
	matches := make([]values.WindowMatch, len(sources))
	for si, source := range sources {
		matches[si] = values.WindowMatch{Source: source, Matched: matchBools[si]}
	}
	presence, pErr := values.NewWindowMatchPresence(matches)
	if pErr != nil {
		return fmt.Errorf("sorted record %d match state: %w", i, pErr)
	}
	positional.LayoutPresence = presence
	return nil
}

func validateContinuationDatum(value any, expected values.Type) error {
	if expected == nil {
		return fmt.Errorf("selected plan has no exact field type")
	}
	if value == nil {
		if expected.IsNullable() {
			return nil
		}
		return fmt.Errorf("SQL NULL is not valid for %s", expected)
	}
	switch expected.Code() {
	case values.TypeCodeBoolean:
		if _, ok := value.(bool); ok {
			return nil
		}
	case values.TypeCodeInt:
		switch value.(type) {
		case int, int32, int64:
			return nil
		}
	case values.TypeCodeLong:
		switch value.(type) {
		case int, int32, int64, uint64, *big.Int, big.Int:
			return nil
		}
	case values.TypeCodeFloat, values.TypeCodeDouble:
		switch value.(type) {
		case float32, float64:
			return nil
		}
	case values.TypeCodeString, values.TypeCodeDate, values.TypeCodeTimestamp:
		if _, ok := value.(string); ok {
			return nil
		}
	case values.TypeCodeBytes, values.TypeCodeVersion:
		if _, ok := value.([]byte); ok {
			return nil
		}
	case values.TypeCodeVector:
		vectorType, ok := expected.(*values.VectorType)
		if !ok {
			return fmt.Errorf("selected plan has an erased VECTOR shape")
		}
		data, ok := value.([]byte)
		if !ok {
			break
		}
		// The continuation carries the same tagged RealVector bytes as a
		// stored field. Match both its precision and its exact component count
		// to the selected plan before publishing a buffered row.
		_, payload, stride, ok := vectorcodec.Payload(data)
		if !ok || stride*8 != vectorType.Precision || len(payload)%stride != 0 || len(payload)/stride != vectorType.Dimensions {
			return fmt.Errorf("vector payload does not match %s", expected)
		}
		return nil
	case values.TypeCodeUuid:
		switch value.(type) {
		case [16]byte, tuple.UUID:
			return nil
		}
	case values.TypeCodeEnum:
		switch value.(type) {
		case int, int32, int64:
			return nil
		}
	case values.TypeCodeRecord:
		if _, ok := value.(proto.Message); ok {
			return nil
		}
		if _, ok := value.(values.OrdinalRow); ok {
			return nil
		}
	case values.TypeCodeArray:
		array, ok := value.([]any)
		if !ok {
			break
		}
		arrayType, ok := expected.(*values.ArrayType)
		if !ok || arrayType.ElementType == nil {
			return fmt.Errorf("selected plan has an erased ARRAY element type")
		}
		for elementIndex := range array {
			if err := validateContinuationDatum(array[elementIndex], arrayType.ElementType); err != nil {
				return fmt.Errorf("array element %d: %w", elementIndex, err)
			}
		}
		return nil
	}
	return fmt.Errorf("runtime value %T does not match %s", value, expected)
}
