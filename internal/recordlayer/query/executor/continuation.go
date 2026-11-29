// Portions derived from FoundationDB Record Layer (RecordQueryPlanner.java,
// MemorySortCursor.java, RecordQuerySortPlan.java, AccumulatorState.java,
// and others),
// Copyright 2015-2018 Apple Inc. and the FoundationDB project authors
// Copyright 2015-2021 Apple Inc. and the FoundationDB project authors
// Copyright 2021 Apple Inc. and the FoundationDB project authors
// Licensed under the Apache License, Version 2.0; translated to Go and modified.

package executor

import (
	"encoding/binary"
	"fmt"
	"math"
	"math/big"
	"time"

	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/dynamicpb"
)

// The streaming-aggregate and in-memory-sort continuations are GO-INTERNAL: the
// aggregate reuses only the AggregateCursorContinuation / PartialAggregationResult
// proto message NAMES (never Java's payload structure — Go carries its own
// count + per-aggregate count/sum/int-sum/all-int/min/max accumulator model that
// Java's AggregateCursor cannot parse, and vice versa), and the sort reuses only
// MemorySortContinuation's message name. "Java has no in-memory sort at all"
// stood here and is FALSE — Java has MemorySortCursor, named by this very file
// below; what Java's CASCADES has no physical sort operator for is the PLANNING
// path, and Java's legacy RecordQueryPlanner still builds RecordQuerySortPlan and
// mints these tokens. What makes the payload Go-internal is the payload: Go
// writes a positional datum into SortedRecord.message where Java writes
// record-proto bytes. Because neither payload ever interoperates with Java, both carry a
// lossless typed codec instead of encoding/json, which corrupts row values in two
// ways JSON cannot avoid:
//   - the aggregate group-break key is string(tuple.Pack(...)) — arbitrary bytes;
//     a tuple-packed int64>=128, any negative int, or any float64 is invalid UTF-8,
//     and json.Marshal rewrites invalid UTF-8 to U+FFFD, so the resumed key never
//     matches the recomputed key and one straddling group splits into two rows;
//   - every JSON number decodes as float64 and every []byte as a base64 string, so
//     a float64 / int64>2^53 / uint64 / []byte group key, a MIN/MAX partial, or an
//     ORDER BY sort slot loses its Go type and 64-bit precision.
//
// contVal* are the type tags for one continuation value. The codec encodes
// EXACTLY, with NO lossy fallback, every Go type the value layer can carry as a
// grouping key, a MIN/MAX partial, or a sort ORDER BY slot:
//   - nil (SQL NULL), bool, string;
//   - int64 / float64 (the record-materialized numerics) plus int / int32 /
//     float32 (the remaining widths isNumeric admits, so a defensively-typed
//     partial still round-trips exactly);
//   - []byte (BYTES/BINARY) and the neutral UUID [16]byte / tuple.UUID;
//   - uint64 — a positive index-sourced integer using bit 63 (in (2^63, 2^64))
//     decodes from the FDB tuple as uint64 (tuple.decodeInt) and
//     tupleElementToRowValue passes it through unchanged, so it is a reachable key;
//   - *big.Int / big.Int — an integer beyond the uint64 range a tuple key can
//     carry. Not producible from a proto scalar field today (those cap at uint64),
//     but encoded losslessly (sign + magnitude) so it can never silently round;
//   - tag 12 — a time.Time an earlier Go build encoded (MarshalBinary). DATE
//     and TIMESTAMP values are text now, so nothing encodes it; it decodes to
//     the instant's canonical TIMESTAMP text, the value that key now has.
//   - []any — an ARRAY column slot (values.ProtoFieldToRowValue turns a repeated
//     field into []any): uvarint element count + each element recursively, so a
//     nested array (struct arrays' element lists) round-trips too;
//   - proto.Message — a STRUCT column slot (protoScalarToRowValue keeps a nested
//     message raw): one representation flag byte (0 = the encoded value was a
//     generated Go message, 1 = a *dynamicpb.Message) + uvarint-length-prefixed
//     full type name + uvarint-length-prefixed proto.Marshal bytes. Decode is
//     TWO-PHASE: readContValue returns a pendingProtoRowValue placeholder,
//     which the continuation decode path resolves (resolvePendingProtoValues)
//     BY THE ENCODED REPRESENTATION — flag 0 rebuilds the store metadata's
//     descriptor as the compiled type whose descriptor it is (dynamicpb when
//     none is); flag 1 rebuilds via the store's metadata descriptors +
//     dynamicpb. NEVER across representations:
//     fresh rows materialize as the schema's representation (a dynamic record
//     schema importing a compiled message type still materializes
//     *dynamicpb.Message rows even though the name IS registered), and the
//     %T-keyed group/dedup paths would split equal rows straddling a
//     checkpoint if the restored concrete type differed from a fresh row's.
//     An unresolvable representation errors LOUDLY — a placeholder never
//     leaks into the row domain.
//
// List decode and placeholder resolution recurse per nesting level; both are
// capped at maxContNestingDepth — a continuation token is EXTERNAL wire input,
// and a crafted token of deeply nested one-element lists would otherwise cost
// one stack frame per two payload bytes and overflow the stack (an
// unrecoverable runtime crash, not an error).
//
// A value whose Go type is NONE of the above — a map, or any other non-scalar
// the codec cannot faithfully reconstruct — is a correct-or-loud ERROR on
// encode, NOT a silent JSON blob: a straddling group / sort buffer with such a
// key must FAIL the resume loudly, never resume with a mistyped value.
const (
	contValNil      byte = 0
	contValInt64    byte = 1
	contValFloat64  byte = 2
	contValString   byte = 3
	contValBytes    byte = 4
	contValBool     byte = 5
	contValUUID     byte = 6 // neutral [16]byte / tuple.UUID
	contValInt32    byte = 7
	contValFloat32  byte = 8
	contValInt      byte = 9  // platform int, restored as int
	contValUint64   byte = 10 // index-sourced integer in (2^63, 2^64)
	contValBigInt   byte = 11 // *big.Int / big.Int, sign byte + big-endian magnitude
	contValTime     byte = 12 // decode only: an earlier build's time.Time
	contValList     byte = 13 // []any: uvarint count + each element recursively
	contValProtoMsg byte = 14 // proto.Message: full type name + proto.Marshal bytes
	// Tag 15 was contValJSON — the deleted lossy JSON fallback — and is
	// PERMANENTLY RETIRED: never reuse it. Decode treats 15 as an unknown tag,
	// so a legacy JSON payload keeps failing loudly instead of decoding wrong.
)

// appendContValue appends v to buf in the typed, lossless continuation encoding.
// A type the codec cannot faithfully reconstruct is a correct-or-loud error, never
// a silent JSON blob (which would resume a straddling group / sort buffer with a
// mistyped value).
func appendContValue(buf []byte, v any) ([]byte, error) {
	switch t := v.(type) {
	case nil:
		return append(buf, contValNil), nil
	case int64:
		return binary.BigEndian.AppendUint64(append(buf, contValInt64), uint64(t)), nil
	case int:
		return binary.BigEndian.AppendUint64(append(buf, contValInt), uint64(int64(t))), nil
	case int32:
		return binary.BigEndian.AppendUint32(append(buf, contValInt32), uint32(t)), nil
	case uint64:
		return binary.BigEndian.AppendUint64(append(buf, contValUint64), t), nil
	case float64:
		return binary.BigEndian.AppendUint64(append(buf, contValFloat64), math.Float64bits(t)), nil
	case float32:
		return binary.BigEndian.AppendUint32(append(buf, contValFloat32), math.Float32bits(t)), nil
	case bool:
		b := byte(0)
		if t {
			b = 1
		}
		return append(buf, contValBool, b), nil
	case string:
		buf = append(buf, contValString)
		buf = binary.AppendUvarint(buf, uint64(len(t)))
		return append(buf, t...), nil
	case []byte:
		buf = append(buf, contValBytes)
		buf = binary.AppendUvarint(buf, uint64(len(t)))
		return append(buf, t...), nil
	case [16]byte:
		return append(append(buf, contValUUID), t[:]...), nil
	case tuple.UUID:
		return append(append(buf, contValUUID), t[:]...), nil
	case *big.Int:
		return appendContBigInt(buf, t), nil
	case big.Int:
		return appendContBigInt(buf, &t), nil
	case []any:
		// An ARRAY column slot. Elements recurse through appendContValue, so
		// nested lists and struct elements work; an unencodable element
		// propagates its loud error.
		buf = append(buf, contValList)
		buf = binary.AppendUvarint(buf, uint64(len(t)))
		for _, e := range t {
			var err error
			buf, err = appendContValue(buf, e)
			if err != nil {
				return nil, err
			}
		}
		return buf, nil
	case proto.Message:
		// A STRUCT column slot (protoScalarToRowValue keeps nested messages
		// raw — generated or dynamicpb). Encoded as full type name + marshal
		// bytes; decode rebuilds it via a metadata descriptor resolver (see
		// pendingProtoRowValue). This interface case must stay BELOW every
		// concrete case: none of them implement proto.Message today, and any
		// future one must keep its more specific encoding.
		return appendContProtoMessage(buf, t)
	default:
		// Correct-or-loud: a non-scalar the codec cannot faithfully reconstruct
		// (a map has no stable typed form) must FAIL the encode, so a
		// straddling group / sort buffer whose key or partial is such a value
		// fails the resume loudly rather than silently resuming with a
		// mistyped value.
		return nil, fmt.Errorf("continuation: cannot encode value of type %T (unsupported continuation value)", v)
	}
}

// appendContProtoMessage encodes a proto.Message row value as
// contValProtoMsg || flag || uvarint(len(fullName)) || fullName ||
// uvarint(len(payload)) || payload. The flag byte records the ORIGINAL Go
// representation — 1 = the value was a *dynamicpb.Message, 0 = a generated
// message — so the decode side rebuilds the SAME concrete type a freshly-
// materialized row carries (the %T-keyed group/dedup paths depend on that
// identity). The full name ALONE cannot pick the representation: a dynamic
// record schema importing a compiled message type materializes dynamicpb rows
// even though the name IS registered in protoregistry.GlobalTypes. The name is
// the decode-side lookup key into the store's metadata descriptors.
func appendContProtoMessage(buf []byte, msg proto.Message) ([]byte, error) {
	fullName := string(msg.ProtoReflect().Descriptor().FullName())
	// Deterministic marshal: the flag byte below exists precisely because msg can be a
	// *dynamicpb.Message, and a dynamic message's default marshal iterates fields in Go map
	// order — the same cursor position would then emit DIFFERENT continuation bytes on each
	// call. A continuation token is wire-visible state that must be BYTE-STABLE for a given
	// position: tokens get compared for equality and asserted against in goldens, and a
	// deterministic-simulation replay of an identical run must reproduce an identical token
	// stream. So the encoding is pinned here.
	//
	// Deterministic:true delivers that stability and nothing more — it is not a canonical
	// encoding. It marshals in order.LegacyFieldOrder (extensions first, then non-oneof fields
	// before oneof fields, then by field number) and sorts map entries by key, and upstream
	// disclaims cross-language and cross-release canonicality of the result. Nothing here
	// depends on the bytes matching Java's; only on Go producing the same bytes for the same
	// cursor position.
	payload, err := proto.MarshalOptions{Deterministic: true}.Marshal(msg)
	if err != nil {
		return nil, fmt.Errorf("continuation: cannot encode proto message value of type %q: %w", fullName, err)
	}
	flag := byte(0)
	if _, isDynamic := msg.(*dynamicpb.Message); isDynamic {
		flag = 1
	}
	buf = append(buf, contValProtoMsg, flag)
	buf = binary.AppendUvarint(buf, uint64(len(fullName)))
	buf = append(buf, fullName...)
	buf = binary.AppendUvarint(buf, uint64(len(payload)))
	return append(buf, payload...), nil
}

// appendContBigInt encodes an arbitrary-precision integer as
// contValBigInt || sign byte (0 = zero/positive, 1 = negative) ||
// uvarint(len(magnitude)) || big-endian magnitude. big.Int.Bytes() yields the
// big-endian magnitude (empty for zero); the sign byte restores the sign on decode.
func appendContBigInt(buf []byte, i *big.Int) []byte {
	buf = append(buf, contValBigInt)
	sign := byte(0)
	if i.Sign() < 0 {
		sign = 1
	}
	buf = append(buf, sign)
	mag := i.Bytes()
	buf = binary.AppendUvarint(buf, uint64(len(mag)))
	return append(buf, mag...)
}

// maxContNestingDepth caps list (tag 13) nesting for the decode recursion
// (readContValue) AND the placeholder-resolution walk (resolvePendingProtoValues).
// A continuation token is EXTERNAL wire input: without a cap, a crafted token of
// deeply nested one-element lists costs one stack frame per two payload bytes
// and overflows the stack — an unrecoverable runtime crash, not an error. No
// real row nests anywhere near this deep (an ARRAY column is one level, a
// struct array's element lists two).
const maxContNestingDepth = 64

// readContValue decodes one typed continuation value, returning it and the
// unconsumed tail. A truncated or unknown-tag payload is a corrupt continuation
// and errors — never a silent wrong resume. Nesting beyond maxContNestingDepth
// is rejected loudly (see the const).
func readContValue(b []byte) (any, []byte, error) {
	return readContValueDepth(b, 0)
}

// readContValueDepth is readContValue with the nesting budget threaded through:
// depth is the number of enclosing lists (0 at the top level).
func readContValueDepth(b []byte, depth int) (any, []byte, error) {
	if len(b) == 0 {
		return nil, nil, fmt.Errorf("continuation: truncated typed value")
	}
	tag := b[0]
	b = b[1:]
	need := func(n int) error {
		if len(b) < n {
			return fmt.Errorf("continuation: truncated typed value (tag %d)", tag)
		}
		return nil
	}
	switch tag {
	case contValNil:
		return nil, b, nil
	case contValInt64:
		if err := need(8); err != nil {
			return nil, nil, err
		}
		return int64(binary.BigEndian.Uint64(b)), b[8:], nil
	case contValInt:
		if err := need(8); err != nil {
			return nil, nil, err
		}
		return int(int64(binary.BigEndian.Uint64(b))), b[8:], nil
	case contValUint64:
		if err := need(8); err != nil {
			return nil, nil, err
		}
		return binary.BigEndian.Uint64(b), b[8:], nil
	case contValInt32:
		if err := need(4); err != nil {
			return nil, nil, err
		}
		return int32(binary.BigEndian.Uint32(b)), b[4:], nil
	case contValFloat64:
		if err := need(8); err != nil {
			return nil, nil, err
		}
		return math.Float64frombits(binary.BigEndian.Uint64(b)), b[8:], nil
	case contValFloat32:
		if err := need(4); err != nil {
			return nil, nil, err
		}
		return math.Float32frombits(binary.BigEndian.Uint32(b)), b[4:], nil
	case contValBool:
		if err := need(1); err != nil {
			return nil, nil, err
		}
		return b[0] != 0, b[1:], nil
	case contValString:
		run, rest, err := readContBytes(b, tag)
		if err != nil {
			return nil, nil, err
		}
		return string(run), rest, nil
	case contValBytes:
		run, rest, err := readContBytes(b, tag)
		if err != nil {
			return nil, nil, err
		}
		// Copy: run aliases the proto buffer; a []byte value must own its bytes.
		out := make([]byte, len(run))
		copy(out, run)
		return out, rest, nil
	case contValUUID:
		if err := need(16); err != nil {
			return nil, nil, err
		}
		var u [16]byte
		copy(u[:], b[:16])
		return u, b[16:], nil
	case contValBigInt:
		return readContBigIntValue(b, tag)
	case contValTime:
		return readContTimeValue(b, tag)
	case contValList:
		return readContListValue(b, tag, depth)
	case contValProtoMsg:
		return readContProtoValue(b, tag)
	default:
		return nil, nil, fmt.Errorf("continuation: unknown typed-value tag %d", tag)
	}
}

func readContBigIntValue(b []byte, tag byte) (any, []byte, error) {
	if len(b) < 1 {
		return nil, nil, fmt.Errorf("continuation: truncated typed value (tag %d)", tag)
	}
	sign := b[0]
	if sign > 1 {
		return nil, nil, fmt.Errorf("continuation: bad big.Int sign byte %d (tag %d)", sign, tag)
	}
	mag, rest, err := readContBytes(b[1:], tag)
	if err != nil {
		return nil, nil, err
	}
	n := new(big.Int).SetBytes(mag)
	if sign == 1 {
		n.Neg(n)
	}
	return n, rest, nil
}

func readContTimeValue(b []byte, tag byte) (any, []byte, error) {
	run, rest, err := readContBytes(b, tag)
	if err != nil {
		return nil, nil, err
	}
	var tm time.Time
	if uErr := tm.UnmarshalBinary(run); uErr != nil {
		return nil, nil, fmt.Errorf("continuation: bad time.Time value (tag %d): %w", tag, uErr)
	}
	return values.CanonicalTimestampText(tm), rest, nil
}

func readContListValue(b []byte, tag byte, depth int) (any, []byte, error) {
	// The nesting budget: reject a list nested deeper than the cap BEFORE
	// recursing into its elements (a crafted token of one-element lists
	// would otherwise recurse once per two payload bytes — stack overflow).
	if depth >= maxContNestingDepth {
		return nil, nil, fmt.Errorf("continuation: list nesting exceeds %d levels (tag %d) — corrupt or crafted token", maxContNestingDepth, tag)
	}
	cnt, m := binary.Uvarint(b)
	if m <= 0 {
		return nil, nil, fmt.Errorf("continuation: bad list-count prefix (tag %d)", tag)
	}
	b = b[m:]
	// Each element consumes at least one tag byte, so a count exceeding the
	// remaining bytes is corrupt — reject before allocating.
	if cnt > uint64(len(b)) {
		return nil, nil, fmt.Errorf("continuation: list count %d exceeds remaining bytes (tag %d)", cnt, tag)
	}
	out := make([]any, 0, cnt)
	for i := uint64(0); i < cnt; i++ {
		var v any
		var err error
		v, b, err = readContValueDepth(b, depth+1)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, v)
	}
	return out, b, nil
}

func readContProtoValue(b []byte, tag byte) (any, []byte, error) {
	// The representation flag: 0 = generated, 1 = *dynamicpb.Message (see
	// appendContProtoMessage). Any other value is corrupt/crafted.
	if len(b) < 1 {
		return nil, nil, fmt.Errorf("continuation: truncated typed value (tag %d)", tag)
	}
	flag := b[0]
	if flag > 1 {
		return nil, nil, fmt.Errorf("continuation: bad proto-message representation flag %d (tag %d)", flag, tag)
	}
	name, rest, err := readContBytes(b[1:], tag)
	if err != nil {
		return nil, nil, err
	}
	payload, rest, err := readContBytes(rest, tag)
	if err != nil {
		return nil, nil, err
	}
	// Copy: payload aliases the proto buffer; the placeholder must own its
	// bytes (string(name) already copies).
	own := make([]byte, len(payload))
	copy(own, payload)
	// No descriptor here — return the placeholder; the caller MUST resolve
	// it (resolvePendingProtoValues) or error loudly. It must never leak
	// into the row domain.
	return pendingProtoRowValue{TypeName: string(name), Bytes: own, Dynamic: flag == 1}, rest, nil
}

// readContBytes reads a uvarint-length-prefixed byte run, returning a subslice
// (the caller copies when it must own the bytes) and the tail.
func readContBytes(b []byte, tag byte) (run, rest []byte, err error) {
	n, m := binary.Uvarint(b)
	if m <= 0 {
		return nil, nil, fmt.Errorf("continuation: bad length prefix (tag %d)", tag)
	}
	b = b[m:]
	if uint64(len(b)) < n {
		return nil, nil, fmt.Errorf("continuation: truncated byte run (tag %d)", tag)
	}
	return b[:n], b[n:], nil
}

// appendContSlice appends a uvarint count prefix followed by each value in the
// typed continuation encoding. Shared by the aggregate group-key keyVals and the
// sort buffer's ORDER BY slots. An unencodable element propagates the
// appendContValue error (correct-or-loud).
func appendContSlice(buf []byte, vals []any) ([]byte, error) {
	buf = binary.AppendUvarint(buf, uint64(len(vals)))
	for _, v := range vals {
		var err error
		buf, err = appendContValue(buf, v)
		if err != nil {
			return nil, err
		}
	}
	return buf, nil
}

// readContSlice reads a count-prefixed run of typed continuation values written
// by appendContSlice, returning the values and the unconsumed tail.
func readContSlice(b []byte) ([]any, []byte, error) {
	cnt, m := binary.Uvarint(b)
	if m <= 0 {
		return nil, nil, fmt.Errorf("continuation: bad value-count prefix")
	}
	b = b[m:]
	// Each value consumes at least one tag byte, so a count exceeding the
	// remaining bytes is corrupt — reject before allocating.
	if cnt > uint64(len(b)) {
		return nil, nil, fmt.Errorf("continuation: value count %d exceeds remaining bytes", cnt)
	}
	out := make([]any, 0, cnt)
	for i := uint64(0); i < cnt; i++ {
		var v any
		var err error
		v, b, err = readContValue(b)
		if err != nil {
			return nil, nil, err
		}
		out = append(out, v)
	}
	return out, b, nil
}
