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

	cursorpb "fdb.dev/internal/pb/cursor"
	"fdb.dev/internal/recordlayer/query/plan/cascades/expressions"
	"fdb.dev/internal/recordlayer/query/plan/cascades/values"
	"fdb.dev/internal/recordlayer/query/plan/plans"
	"fdb.dev/pkg/recordlayer"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protodesc"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"
)

// pendingProtoRowValue is the DESCRIPTOR-LESS decode of a contValProtoMsg value
// (a STRUCT column slot in a buffered sort row). readContValue deliberately does
// NOT rebuild the message itself: rebuilding is a POLICY decision that differs
// per decode path — the sort path rebuilds the encoded representation
// (resolvePendingProtoValues), while the aggregate paths REJECT any
// placeholder outright (rejectPendingProtoValues — their state is scalar-only,
// and a resolvable crafted token must not be laundered into a resumed group).
// Every decode path must do one or the other; a placeholder leaking into the
// row domain would evaluate as a wrong, mistyped value.
type pendingProtoRowValue struct {
	TypeName string // the message's full proto name (the representation-specific lookup key)
	Bytes    []byte // proto.Marshal payload
	Dynamic  bool   // the ORIGINAL representation: true = *dynamicpb.Message, false = generated
}

// protoDescriptorResolver resolves a proto message full name to its message
// descriptor. A name the resolver cannot find MUST return an error (never
// (nil, nil)) — an unresolvable buffered struct value fails the resume loudly.
type protoDescriptorResolver func(fullName string) (protoreflect.MessageDescriptor, error)

// resolvePendingProtoValues walks a decoded row value RECURSIVELY (lists may
// contain messages — struct arrays) and replaces every pendingProtoRowValue
// with the real message, rebuilt as its ENCODED representation:
//   - flag 0 (generated): the resolver's metadata descriptor, as the compiled
//     Go type whose descriptor it is (recordlayer.GeneratedMessageType), the
//     type a fresh record of that metadata holds; dynamicpb over it when the
//     compiled message only shares its name. A nil resolver or an
//     unresolvable name is a LOUD error.
//   - flag 1 (dynamic): the resolver's metadata descriptor +
//     dynamicpb.NewMessage — the value was a *dynamicpb.Message when encoded (a
//     dynamic, metadata-built schema — INCLUDING one that imports a compiled
//     message type, whose rows are still dynamicpb even though the name is
//     registered). A nil resolver or an unresolvable name is a LOUD error.
//
// NEVER across representations: the group/dedup keys (computeGroupKey,
// packedDedupKey) fall back to %T:%v for composite
// slots, so a restored slot whose concrete Go type differs from a freshly-
// materialized row's would never key-match it — equal rows straddling a
// checkpoint would split into duplicate groups / duplicate DISTINCT rows
// (wrong results, no error). So a flag-1 slot is never rebuilt as a compiled
// type, and a flag-0 slot is dynamicpb only when the metadata's descriptor is
// not compiled, the one form its fresh rows take. A payload that does not
// unmarshal is a LOUD error too — never a silent nil slot. The list walk
// shares readContValue's nesting budget (defense in depth: the cap must not
// depend on the caller having decoded through readContValue).
func resolvePendingProtoValues(v any, resolve protoDescriptorResolver) (any, error) {
	return resolvePendingProtoValuesDepth(v, resolve, 0)
}

// resolvePendingProtoValuesDepth is resolvePendingProtoValues with the nesting
// budget threaded through: depth is the number of enclosing lists.
func resolvePendingProtoValuesDepth(v any, resolve protoDescriptorResolver, depth int) (any, error) {
	switch t := v.(type) {
	case pendingProtoRowValue:
		if !t.Dynamic {
			// Flag 0: the encoder saw a generated message. Java parses it with
			// the metadata's descriptor; it is the compiled type only when that
			// descriptor is the compiled one, as Build decodes fresh records.
			if resolve == nil {
				return nil, fmt.Errorf("continuation: value carries a generated proto message of type %q but no descriptor resolver is available — cannot rebuild it", t.TypeName)
			}
			desc, err := resolve(t.TypeName)
			if err != nil {
				return nil, fmt.Errorf("continuation: cannot resolve descriptor for proto message type %q: %w", t.TypeName, err)
			}
			if desc == nil {
				return nil, fmt.Errorf("continuation: descriptor resolver returned no descriptor for proto message type %q", t.TypeName)
			}
			var msg proto.Message = dynamicpb.NewMessage(desc)
			if mt := recordlayer.GeneratedMessageType(desc); mt != nil {
				msg = mt.New().Interface()
			}
			// Read as the row it was buffered from read: a record's value, as
			// protobuf-java parses a record (proto_closed_enums.go), so a closed
			// enum's undeclared number the row held as unknown stays unknown.
			if uErr := recordlayer.UnmarshalRecordAsJava(t.Bytes, msg, false); uErr != nil {
				return nil, fmt.Errorf("continuation: cannot unmarshal buffered proto message of type %q: %w", t.TypeName, uErr)
			}
			return msg, nil
		}
		// Flag 1: the encoder saw a *dynamicpb.Message, so ONLY the metadata
		// resolver may rebuild it — even when the name IS registered (a dynamic
		// schema importing a compiled type still materializes dynamicpb rows).
		if resolve == nil {
			return nil, fmt.Errorf("continuation: value carries a dynamic proto message of type %q but no descriptor resolver is available — cannot rebuild it", t.TypeName)
		}
		desc, err := resolve(t.TypeName)
		if err != nil {
			return nil, fmt.Errorf("continuation: cannot resolve descriptor for proto message type %q: %w", t.TypeName, err)
		}
		if desc == nil {
			// Defensive: a resolver must error, not return nil — but a nil
			// descriptor here would panic dynamicpb, so reject it loudly.
			return nil, fmt.Errorf("continuation: descriptor resolver returned no descriptor for proto message type %q", t.TypeName)
		}
		msg := dynamicpb.NewMessage(desc)
		if uErr := recordlayer.UnmarshalRecordAsJava(t.Bytes, msg, false); uErr != nil {
			return nil, fmt.Errorf("continuation: cannot unmarshal buffered proto message of type %q: %w", t.TypeName, uErr)
		}
		return msg, nil
	case []any:
		if depth >= maxContNestingDepth {
			return nil, fmt.Errorf("continuation: list nesting exceeds %d levels while resolving proto placeholders — corrupt or crafted token", maxContNestingDepth)
		}
		for i, e := range t {
			nv, err := resolvePendingProtoValuesDepth(e, resolve, depth+1)
			if err != nil {
				return nil, err
			}
			t[i] = nv
		}
		return t, nil
	default:
		return v, nil
	}
}

// rejectPendingProtoValues walks a decoded value (lists recursively) and errors
// on any pendingProtoRowValue. The aggregate decode paths use it instead of
// resolvePendingProtoValues: group keys and MIN/MAX partials are never proto
// messages (the aggregate encoder never writes a contValProtoMsg there), so a
// tag-14 placeholder is crafted/corrupt input and must be rejected even when
// its type name IS resolvable — the representation-tagged resolution above
// would happily rebuild a well-formed token, and that must not launder a
// crafted token into a resumed group. Recursion depth is bounded by readContValue's
// decode budget (this helper only ever sees values it decoded).
func rejectPendingProtoValues(v any) error {
	switch t := v.(type) {
	case pendingProtoRowValue:
		return fmt.Errorf("continuation: unexpected proto message value of type %q (this state only carries scalar values)", t.TypeName)
	case []any:
		for _, e := range t {
			if err := rejectPendingProtoValues(e); err != nil {
				return err
			}
		}
	}
	return nil
}

// validateAggExtremum gates a decoded MIN/MAX partial to exactly what the
// accumulator can produce: accumulateRow's isNumeric gate + aggMinMax only ever
// yield int64/int32/int/float64/float32 — or nil for "no non-NULL rows yet".
// Any other decoded shape (a tag-13 []any, a string, a proto placeholder) is a
// crafted or corrupt continuation and must error loudly, never seed the fold
// with a value aggMinMax cannot compare.
func validateAggExtremum(v any) error {
	switch v.(type) {
	case nil, int64, int32, int, float64, float32:
		return nil
	default:
		return fmt.Errorf("continuation: MIN/MAX partial has type %T — the accumulator only produces int64/int32/int/float64/float32 or nil (corrupt or crafted continuation)", v)
	}
}

// metadataMessageResolver builds a protoDescriptorResolver over the store's
// RecordMetaData and optional computed files: a dynamic schema's descriptors are dynamicpb-built
// from store metadata (usually not in protoregistry.GlobalTypes — and a
// flag-1 slot must rebuild from metadata even when its name IS registered),
// so a buffered dynamic STRUCT value's descriptor is found in the metadata's
// record-type file descriptors — top-level and nested messages, plus
// transitive imports (a struct column's message type may live in an imported
// file). The full-name →
// descriptor index is built ONCE, lazily on the first lookup (a resume without
// unregistered struct slots never pays the schema walk), then reused — the
// pre-index resolver re-walked every record type's file tree PER placeholder,
// O(rows × schema) on a struct-heavy buffer. The returned closure memoizes
// without a lock: it serves a single sequential decode pass and is NOT safe
// for concurrent use.
func metadataMessageResolver(md *recordlayer.RecordMetaData, computedFiles ...protoreflect.FileDescriptor) protoDescriptorResolver {
	var index map[protoreflect.FullName]protoreflect.MessageDescriptor
	var indexErr error
	return func(fullName string) (protoreflect.MessageDescriptor, error) {
		if md == nil && len(computedFiles) == 0 {
			return nil, fmt.Errorf("no record metadata or computed types available to resolve message descriptors")
		}
		if index == nil {
			index, indexErr = buildMetadataMessageIndex(md, computedFiles...)
		}
		if indexErr != nil {
			return nil, indexErr
		}
		if found, ok := index[protoreflect.FullName(fullName)]; ok {
			return found, nil
		}
		return nil, fmt.Errorf("message type %q not found in the store's record metadata descriptors or the selected plan's computed descriptors", fullName)
	}
}

// buildMetadataMessageIndex walks the metadata's record-type file descriptors
// — top-level and nested messages, plus transitive imports — into a full-name
// → descriptor map, including files bound to the selected plan. Equivalent
// definitions share the first descriptor; conflicting named shapes are errors.
func buildMetadataMessageIndex(md *recordlayer.RecordMetaData, computedFiles ...protoreflect.FileDescriptor) (map[protoreflect.FullName]protoreflect.MessageDescriptor, error) {
	index := make(map[protoreflect.FullName]protoreflect.MessageDescriptor)
	var conflict error
	seen := make(map[protoreflect.FileDescriptor]bool)
	var addMsgs func(msgs protoreflect.MessageDescriptors)
	addMsgs = func(msgs protoreflect.MessageDescriptors) {
		for i := 0; i < msgs.Len(); i++ {
			m := msgs.Get(i)
			if prior, dup := index[m.FullName()]; !dup {
				index[m.FullName()] = m
			} else if conflict == nil && !proto.Equal(protodesc.ToDescriptorProto(prior), protodesc.ToDescriptorProto(m)) {
				// The token names the message, not its descriptor graph. Two
				// shapes with that name cannot be decoded unambiguously.
				conflict = fmt.Errorf("conflicting continuation descriptors for message %q", m.FullName())
			}
			addMsgs(m.Messages())
		}
	}
	var addFile func(fd protoreflect.FileDescriptor)
	addFile = func(fd protoreflect.FileDescriptor) {
		if fd == nil || seen[fd] {
			return
		}
		seen[fd] = true
		addMsgs(fd.Messages())
		imports := fd.Imports()
		for i := 0; i < imports.Len(); i++ {
			addFile(imports.Get(i).FileDescriptor)
		}
	}
	// The metadata's files first: an equivalent computed copy of a message then
	// resolves to the metadata's descriptor, the one a compiled type has.
	if md != nil {
		for _, rt := range md.RecordTypes() {
			if rt.Descriptor != nil {
				addFile(rt.Descriptor.ParentFile())
			}
		}
		if ud := md.GetUnionDescriptor(); ud != nil {
			addFile(ud.ParentFile())
		}
	}
	for _, file := range computedFiles {
		addFile(file)
	}
	return index, conflict
}

// decodeAggGroupKey reads the legacy group key: the packed key bytes, then
// the typed key values.
func decodeAggGroupKey(b []byte) (groupKey string, keyVals []any, err error) {
	n, m := binary.Uvarint(b)
	if m <= 0 {
		return "", nil, fmt.Errorf("continuation: bad group-key length prefix")
	}
	b = b[m:]
	if uint64(len(b)) < n {
		return "", nil, fmt.Errorf("continuation: truncated group key")
	}
	groupKey = string(b[:n])
	b = b[n:]
	keyVals, _, err = readContSlice(b)
	if err != nil {
		return "", nil, err
	}
	return groupKey, keyVals, nil
}

// encodeAggregateContinuation is AggregateCursor.AggregateCursorContinuation:
// the inner cursor position and, for a group in progress, its partial state in
// Java's payload (see aggregate_state_codec.go).
func encodeAggregateContinuation(
	innerCont recordlayer.RecordCursorContinuation,
	groupingKeys []values.Value,
	keyVals []any,
	gs *groupState,
	aggregates []expressions.AggregateSpec,
) ([]byte, error) {
	var innerBytes []byte
	if innerCont != nil {
		var err error
		innerBytes, err = innerCont.ToBytes()
		if err != nil {
			return nil, err
		}
	}
	msg := &cursorpb.AggregateCursorContinuation{Continuation: innerBytes}
	if gs != nil {
		types, err := newAggregateStateTypes(groupingKeys, aggregates)
		if err != nil {
			return nil, fmt.Errorf("aggregate continuation: %w", err)
		}
		par, err := types.encodeJavaPartial(keyVals, gs, aggregates)
		if err != nil {
			return nil, fmt.Errorf("aggregate continuation: %w", err)
		}
		msg.PartialAggregationResults = par
	}
	return proto.Marshal(msg)
}

// decodeAggregateContinuation reads an AggregateCursorContinuation: the inner
// continuation and the partial group, in Java's payload or in the layout Go
// wrote before it (one AccumulatorState of 1+6n slots, which Java's one state
// per aggregate never matches).
func decodeAggregateContinuation(data []byte, groupingKeys []values.Value, aggregates []expressions.AggregateSpec, resolve protoDescriptorResolver) (
	innerContinuation []byte,
	groupKey string,
	gs *groupState,
	err error,
) {
	msg := &cursorpb.AggregateCursorContinuation{}
	if err := recordlayer.UnmarshalAsJava(data, msg); err != nil {
		return nil, "", nil, fmt.Errorf("failed to unmarshal aggregate continuation: %w", err)
	}
	innerContinuation = msg.Continuation
	par := msg.PartialAggregationResults
	if par == nil {
		return innerContinuation, "", nil, nil
	}
	if isLegacyAggregatePartial(par, aggregates) {
		groupKey, gs, err = decodeLegacyAggregatePartial(par, aggregates, resolve)
		if err != nil {
			return nil, "", nil, err
		}
		return innerContinuation, groupKey, gs, nil
	}
	types, err := newAggregateStateTypes(groupingKeys, aggregates)
	if err != nil {
		return nil, "", nil, fmt.Errorf("aggregate continuation: %w", err)
	}
	keyVals, gs, err := types.decodeJavaPartial(par, aggregates)
	if err != nil {
		return nil, "", nil, fmt.Errorf("aggregate continuation: %w", err)
	}
	if len(groupingKeys) > 0 {
		if groupKey, err = packGroupKey(keyVals); err != nil {
			return nil, "", nil, fmt.Errorf("aggregate continuation: %w", err)
		}
	}
	return innerContinuation, groupKey, gs, nil
}

// legacyAggregateSlots is the slot count of the pre-Java Go layout.
func legacyAggregateSlots(aggregates []expressions.AggregateSpec) int {
	want := 1 + 6*len(aggregates)
	for _, agg := range aggregates {
		if agg.Function == expressions.AggArrayAgg || agg.Function == expressions.AggBitmapConstructAgg {
			want++
		}
	}
	return want
}

func isLegacyAggregatePartial(par *cursorpb.PartialAggregationResult, aggregates []expressions.AggregateSpec) bool {
	states := par.GetAccumulatorStates()
	return len(states) == 1 && len(states[0].GetState()) == legacyAggregateSlots(aggregates)
}

// decodeLegacyAggregatePartial reads the partial group in the layout Go wrote
// before it wrote Java's: [count] ++ per aggregate [count, sum, sumI, allInt,
// min, max] ++ one slot per ARRAY_AGG ++ one per BITMAP_CONSTRUCT_AGG, and a
// group key of the packed key bytes followed by its typed values.
func decodeLegacyAggregatePartial(par *cursorpb.PartialAggregationResult, aggregates []expressions.AggregateSpec, resolve protoDescriptorResolver) (
	groupKey string,
	gs *groupState,
	err error,
) {
	groupKey, keyVals, err := decodeLegacyAggregateGroupKey(par)
	if err != nil {
		return "", nil, err
	}
	if len(par.AccumulatorStates) == 0 {
		return groupKey, nil, nil
	}
	as := par.AccumulatorStates[0]
	gs, err = initLegacyGroupState(as, keyVals, aggregates)
	if err != nil {
		return "", nil, err
	}
	idx, err := decodeLegacyScalarPartials(as, gs, len(aggregates))
	if err != nil {
		return "", nil, err
	}
	if err := decodeLegacyArrayAndBitmapPartials(as, gs, aggregates, idx, resolve); err != nil {
		return "", nil, err
	}
	return groupKey, gs, nil
}

func decodeLegacyAggregateGroupKey(par *cursorpb.PartialAggregationResult) (string, []any, error) {
	// Decode groupKey + keyVals from the typed payload. Unparseable bytes are a
	// corrupt continuation and must error: silently coercing them to a raw group
	// key would resume aggregation under a key that never matches the recomputed
	// keys (wrong results, no error).
	if par.GroupKey == nil {
		return "", nil, nil
	}
	groupKey, keyVals, gkErr := decodeAggGroupKey(par.GroupKey)
	if gkErr != nil {
		return "", nil, fmt.Errorf("failed to decode group key in aggregate continuation: %w", gkErr)
	}
	// Group keys are SCALARS — the aggregate encoder never writes a
	// contValProtoMsg key, so a pendingProtoRowValue here is a crafted or
	// corrupt continuation. It must error loudly via the EXPLICIT rejection
	// walk (NOT resolvePendingProtoValues, whose representation-tagged
	// resolution would happily rebuild a resolvable crafted token), never
	// leak a placeholder into the resumed group's output row.
	for ki := range keyVals {
		if gErr := rejectPendingProtoValues(keyVals[ki]); gErr != nil {
			return "", nil, fmt.Errorf("invalid group-key value %d in aggregate continuation: %w", ki, gErr)
		}
	}
	return groupKey, keyVals, nil
}

func initLegacyGroupState(as *cursorpb.AccumulatorState, keyVals []any, aggregates []expressions.AggregateSpec) (*groupState, error) {
	// SHAPE GUARD — the format is GO-ENGINE-PRIVATE (see the file header): the
	// AggregateCursorContinuation proto SCHEMA is shared with Java, but Go packs
	// a Go-specific layout into AccumulatorState.state — exactly
	// [count] ++ per-aggregate[count, sum, sumI, allInt, min, max] = 1+6*numAggs
	// typed slots. Java's StreamGrouping writes a different layout under the same
	// schema, so a foreign continuation would proto-Unmarshal cleanly and then be
	// mis-read positionally — silently zero-filling the partials (wrong
	// aggregates on resume, no error). Requiring the EXACT Go slot count rejects
	// any non-Go-format continuation loudly, and also catches internal
	// encode/decode drift. (Reachable only defensively today: the SQL layer
	// rejects external continuations with ErrCodeUnsupportedOperation, and the
	// record-layer executor is Go's own engine — but correct-or-loud, never
	// silent.)
	numAggs := len(aggregates)
	numArrays := 0
	numBitmaps := 0
	for _, agg := range aggregates {
		if agg.Function == expressions.AggBitmapConstructAgg {
			numBitmaps++
		}
		if agg.Function == expressions.AggArrayAgg {
			numArrays++
		}
	}
	if want := 1 + 6*numAggs + numArrays + numBitmaps; len(as.State) != want {
		return nil, fmt.Errorf(
			"aggregate continuation: accumulator has %d typed states, expected %d (1 + 6*%d aggregates + %d ARRAY_AGG + %d BITMAP_CONSTRUCT_AGG) — not a Go-format continuation",
			len(as.State), want, numAggs, numArrays, numBitmaps)
	}
	return &groupState{
		keyVals: keyVals,
		counts:  make([]int64, numAggs),
		sums:    make([]float64, numAggs),
		sumsI:   make([]int64, numAggs),
		allInt:  make([]bool, numAggs),
		mins:    make([]any, numAggs),
		maxs:    make([]any, numAggs),
		arrays:  make([][]any, numAggs),
		bitmaps: make([][]byte, numAggs),
	}, nil
}

func decodeLegacyScalarPartials(as *cursorpb.AccumulatorState, gs *groupState, numAggs int) (int, error) {
	// Positional decode, correct-or-loud: each slot MUST carry the type the
	// encoder wrote. A type mismatch is a foreign/corrupt continuation (the
	// shape guard above already rejects a wrong slot COUNT; this rejects a wrong
	// slot TYPE at a matching count) — error, never silently coerce to zero.
	idx := 0
	int64At := func(what string) (int64, error) {
		v, ok := as.State[idx].State.(*cursorpb.OneOfTypedState_Int64State)
		if !ok {
			return 0, fmt.Errorf("aggregate continuation: %s slot %d is not int64 — not a Go-format continuation", what, idx)
		}
		idx++
		return v.Int64State, nil
	}
	doubleAt := func(what string) (float64, error) {
		v, ok := as.State[idx].State.(*cursorpb.OneOfTypedState_DoubleState)
		if !ok {
			return 0, fmt.Errorf("aggregate continuation: %s slot %d is not double — not a Go-format continuation", what, idx)
		}
		idx++
		return v.DoubleState, nil
	}
	var err error
	if gs.count, err = int64At("count"); err != nil {
		return 0, err
	}
	for i := 0; i < numAggs; i++ {
		if gs.counts[i], err = int64At("agg-count"); err != nil {
			return 0, err
		}
		if gs.sums[i], err = doubleAt("agg-sum"); err != nil {
			return 0, err
		}
		if gs.sumsI[i], err = int64At("agg-sumI"); err != nil {
			return 0, err
		}
		allIntVal, aiErr := int64At("agg-allInt")
		if aiErr != nil {
			return 0, aiErr
		}
		gs.allInt[i] = allIntVal != 0
		// min_i / max_i: one BYTES slot each (the encoder always writes
		// BytesState). A non-bytes slot is a foreign/corrupt continuation →
		// loud, matching the numeric slots above. An EMPTY byte run is the
		// legitimate "no partial" case (nil min/max); non-empty bytes must
		// decode and validate.
		extremum := func(what string) (any, error) {
			v, ok := as.State[idx].State.(*cursorpb.OneOfTypedState_BytesState)
			if !ok {
				return nil, fmt.Errorf("aggregate continuation: %s slot %d is not bytes — not a Go-format continuation", what, idx)
			}
			idx++
			if len(v.BytesState) == 0 {
				return nil, nil // absent partial
			}
			val, _, dErr := readContValue(v.BytesState)
			if dErr != nil {
				return nil, fmt.Errorf("failed to decode %s state in aggregate continuation: %w", what, dErr)
			}
			// A partial is a scalar NUMERIC or nil — anything else (a []any, a
			// string, a proto placeholder) is crafted/corrupt.
			if gErr := validateAggExtremum(val); gErr != nil {
				return nil, fmt.Errorf("invalid %s state in aggregate continuation: %w", what, gErr)
			}
			return val, nil
		}
		if gs.mins[i], err = extremum("MIN"); err != nil {
			return 0, err
		}
		if gs.maxs[i], err = extremum("MAX"); err != nil {
			return 0, err
		}
	}
	return idx, nil
}

func decodeLegacyArrayAndBitmapPartials(as *cursorpb.AccumulatorState, gs *groupState, aggregates []expressions.AggregateSpec, idx int, resolve protoDescriptorResolver) error {
	for i, agg := range aggregates {
		if agg.Function != expressions.AggArrayAgg {
			continue
		}
		v, ok := as.State[idx].State.(*cursorpb.OneOfTypedState_BytesState)
		if !ok {
			return fmt.Errorf("aggregate continuation: ARRAY_AGG slot %d is not bytes — not a Go-format continuation", idx)
		}
		idx++
		val, _, dErr := readContValue(v.BytesState)
		if dErr != nil {
			return fmt.Errorf("failed to decode ARRAY_AGG state in aggregate continuation: %w", dErr)
		}
		elems, ok := val.([]any)
		if !ok {
			return fmt.Errorf("aggregate continuation: ARRAY_AGG state is %T, want a list", val)
		}
		resolved, rErr := resolvePendingProtoValues(elems, resolve)
		if rErr != nil {
			return fmt.Errorf("failed to rebuild ARRAY_AGG state in aggregate continuation: %w", rErr)
		}
		gs.arrays[i] = resolved.([]any)
	}

	for i, agg := range aggregates {
		if agg.Function != expressions.AggBitmapConstructAgg {
			continue
		}
		v, ok := as.State[idx].State.(*cursorpb.OneOfTypedState_BytesState)
		if !ok {
			return fmt.Errorf("aggregate continuation: bitmap slot %d is not bytes", idx)
		}
		idx++
		size := len(v.BytesState)
		if (gs.counts[i] == 0 && size != 0) || (gs.counts[i] != 0 && (size < 1250 || size > 31250)) {
			return fmt.Errorf("aggregate continuation: invalid bitmap size %d for count %d", size, gs.counts[i])
		}
		gs.bitmaps[i] = append([]byte(nil), v.BytesState...)
	}
	return nil
}

// continuationMessageResolver restores dynamic messages with the descriptors
// already bound to the selected plan, then falls back to stored metadata.
// Collection remains lazy: ordinary scalar continuations do not walk the plan.
func continuationMessageResolver(md *recordlayer.RecordMetaData, plan plans.RecordQueryPlan) protoDescriptorResolver {
	var resolve protoDescriptorResolver
	return func(name string) (protoreflect.MessageDescriptor, error) {
		if resolve == nil {
			var files []protoreflect.FileDescriptor
			seen := map[protoreflect.FileDescriptor]bool{}
			plans.ForEachPlanMessageDescriptor(plan, func(desc protoreflect.MessageDescriptor) {
				file := desc.ParentFile()
				if !seen[file] {
					seen[file] = true
					files = append(files, file)
				}
			})
			resolve = metadataMessageResolver(md, files...)
		}
		return resolve(name)
	}
}
