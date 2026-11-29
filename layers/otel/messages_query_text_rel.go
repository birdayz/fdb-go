package otel

// Message full-text queries on a tenant store (rfcs/relational-exporter-migration.md
// §1.5, §3.2): MESSAGES_TEXT matches, across parts through MESSAGES_LARGE for
// "all", then MESSAGE_TRACES markers name each match's traces and the traces'
// SPANS_REF_CHUNKS entries name the referencing spans. Every read is charged
// to the query's budget; one page is one snapshot.

import (
	"bytes"
	"context"
	"sort"
	"sync"

	"fdb.dev/layers/otel/otelsql"
	"fdb.dev/pkg/fdbgo/fdb"
	"fdb.dev/pkg/fdbgo/fdb/subspace"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
	"fdb.dev/pkg/recordlayer"
)

// keyElem is one element of a key unpackKey decoded: an int64, a byte
// string, or another tuple element.
type keyElem struct {
	kind  byte // 'i' int64, 'b' bytes, 'o' other
	int64 int64
	buf   []byte
	other tuple.TupleElement
}

func (e keyElem) int() (int64, bool)    { return e.int64, e.kind == 'i' }
func (e keyElem) bytes() ([]byte, bool) { return e.buf, e.kind == 'b' }

// unpackKey is space.Unpack(key) appended to dst. It reads the byte strings
// and ints of this store's keys in place, copying a byte string only to
// unescape its zero bytes; a key holding any other element, or an int that
// tuple.Unpack does not decode as an int64, is decoded by space.Unpack, so
// both yield the same elements and errors.
func unpackKey(space subspace.Subspace, key []byte, dst []keyElem) ([]keyElem, error) {
	if out, ok := readKeyTuple(space.Bytes(), key, dst); ok {
		return out, nil
	}
	t, err := space.Unpack(fdb.Key(key))
	if err != nil {
		return nil, err
	}
	out := dst[:0]
	for _, el := range t {
		switch v := el.(type) {
		case int64:
			out = append(out, keyElem{kind: 'i', int64: v})
		case []byte:
			out = append(out, keyElem{kind: 'b', buf: v})
		default:
			out = append(out, keyElem{kind: 'o', other: v})
		}
	}
	return out, nil
}

// readKeyTuple decodes key below prefix if every element is a byte string or
// an int of at most 7 bytes, or of 8 that tuple.Unpack reads as an int64.
func readKeyTuple(prefix, key []byte, dst []keyElem) ([]keyElem, bool) {
	if !bytes.HasPrefix(key, prefix) {
		return nil, false
	}
	b, out := key[len(prefix):], dst[:0]
	for pos := 0; pos < len(b); {
		c := b[pos]
		switch {
		case c == 0x01:
			v, next, ok := readKeyBytes(b, pos+1)
			if !ok {
				return nil, false
			}
			out, pos = append(out, keyElem{kind: 'b', buf: v}), next
		case c >= 0x0d && c <= 0x1b:
			// Ints of up to 7 bytes; tuple.Unpack decodes 8-byte ones as
			// uint64 or big ints at the edges, so those take its path.
			n := int(c) - 0x14
			neg := n < 0
			if neg {
				n = -n
			}
			if pos+n >= len(b) && n > 0 {
				return nil, false
			}
			var v int64
			for _, d := range b[pos+1 : pos+1+n] {
				v = v<<8 | int64(d)
			}
			switch {
			case neg:
				v -= 1<<(8*n) - 1
			case n > 0 && v == 0:
				// tuple.Unpack decodes this zero as uint64.
				return nil, false
			}
			out, pos = append(out, keyElem{kind: 'i', int64: v}), pos+1+n
		default:
			return nil, false
		}
	}
	return out, true
}

// readKeyBytes reads the byte string whose content starts at b[pos]: a
// subslice of b, or a copy when it escapes zero bytes as 0x00 0xff.
func readKeyBytes(b []byte, pos int) ([]byte, int, bool) {
	var out []byte
	for i := pos; ; {
		j := bytes.IndexByte(b[i:], 0x00)
		if j < 0 {
			return nil, 0, false
		}
		j += i
		if j+1 < len(b) && b[j+1] == 0xff {
			if out == nil {
				out = make([]byte, 0, len(b)-pos)
			}
			out, i = append(out, b[i:j+1]...), j+2
			continue
		}
		if out == nil {
			return b[pos:j:j], j + 1, true
		}
		return append(out, b[i:j]...), j + 1, true
	}
}

// relPipelinedRanges reads up to messageRefReads ranges concurrently,
// charging every row read and passing it to visit, and returns each range's
// row count. A positive limits[i] caps range i's rows below the budget's.
func relPipelinedRanges(ctx context.Context, tx fdb.ReadTransaction, ranges []fdb.KeyRange, limits []int, work *queryWork, visit func(i int, kv fdb.KeyValue) error) ([]int, error) {
	const op = "message full-text query"
	counts := make([]int, len(ranges))
	for lo := 0; lo < len(ranges); lo += messageRefReads {
		if err := canceled(ctx, op); err != nil {
			return nil, err
		}
		hi := min(lo+messageRefReads, len(ranges))
		// No range returns more rows than the budget has left.
		budget := max(work.maxCandidates-work.candidates, 0) + 1
		pending := make([]fdb.RangeResult, hi-lo)
		for i := lo; i < hi; i++ {
			limit := budget
			if limits != nil && limits[i] > 0 {
				limit = min(limit, limits[i])
			}
			pending[i-lo] = tx.GetRange(ranges[i], fdb.RangeOptions{Limit: limit, Mode: fdb.StreamingModeWantAll})
		}
		for i := lo; i < hi; i++ {
			rows, err := pending[i-lo].GetSliceWithError()
			if err != nil {
				return nil, err
			}
			counts[i] = len(rows)
			for _, kv := range rows {
				if err := work.charge(op, int64(len(kv.Key)+len(kv.Value))); err != nil {
					return nil, err
				}
				if err := visit(i, kv); err != nil {
					return nil, err
				}
			}
		}
	}
	return counts, nil
}

// textComparison is plan's TextScan comparison: its type and tokens, a
// phrase's with "" at the positions of its stop words.
func (plan *messageQueryPlan) textComparison() (recordlayer.TextComparisonType, []string) {
	switch plan.mode {
	case MessageMatchAny:
		return recordlayer.TextContainsAny, plan.terms
	case MessageMatchPhrase:
		tokens := make([]string, plan.phrase[len(plan.phrase)-1].offset+1)
		for _, pt := range plan.phrase {
			tokens[pt.offset] = pt.term
		}
		return recordlayer.TextContainsPhrase, tokens
	}
	return recordlayer.TextContainsAll, plan.terms
}

// matchMessages returns the messages matching plan, by ID, with the role
// group each matched in: one TextScan per (role, shard), the shards of a
// role concurrently, and for "all" across parts one message-bounded scan
// per term of every multipart message. Segments overlap by
// messageSegmentOverlap tokens, so phrase and any matches are per part.
func matchMessages(ctx context.Context, store *recordlayer.FDBRecordStore, plan *messageQueryPlan, work *queryWork) ([]*relMessageCandidate, error) {
	const op = "message full-text query"
	idx, err := readableIndex(store, op, messagesTextIndex)
	if err != nil {
		return nil, err
	}
	roles := []string{plan.role}
	if plan.role == "" {
		if roles, err = messageTextRoles(ctx, store, idx, work); err != nil {
			return nil, err
		}
	}
	typ, tokens := plan.textComparison()
	// An "all" query of several terms also checks the multipart messages
	// for terms in different parts.
	spread := plan.mode == MessageMatchAll && len(plan.terms) > 1
	var large []messageID
	if spread {
		if large, err = largeMessages(ctx, store, work); err != nil {
			return nil, err
		}
	}
	// The roles run concurrently; each may use the remaining budget, and
	// their sum must fit it too.
	found := make([][]messageID, len(roles))
	subs := make([]queryWork, len(roles))
	errs := make([]error, len(roles))
	var wg sync.WaitGroup
	for i, role := range roles {
		subs[i] = queryWork{maxCandidates: work.maxCandidates - work.candidates, maxBytes: work.maxBytes - work.bytes}
		wg.Go(func() {
			sub := &subs[i]
			ids, err := shardTextMatches(ctx, store, idx, role, typ, tokens, plan.terms, sub)
			if err == nil && spread {
				var more []messageID
				more, err = spreadAllMatches(ctx, store, idx, role, plan.terms, large, sub)
				ids = append(ids, more...)
			}
			found[i], errs[i] = ids, err
		})
	}
	wg.Wait()
	for _, s := range subs {
		work.candidates += s.candidates
		work.bytes += s.bytes
	}
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	if err := work.check(op); err != nil {
		return nil, err
	}
	seen := map[messageID]bool{}
	var out []*relMessageCandidate
	for i, role := range roles {
		for _, id := range found[i] {
			if !seen[id] {
				seen[id] = true
				out = append(out, &relMessageCandidate{id: id, role: role})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].id.less(out[j].id) })
	return out, nil
}

// limitedScan sets props' scan limiter one past the budget's remaining
// work, so a scan over the budget is seen, not cut short.
func limitedScan(props recordlayer.ScanProperties, work *queryWork) (recordlayer.ScanProperties, *recordlayer.ScanLimiterState) {
	props.ExecuteProperties.ScannedRecordsLimit = max(work.maxCandidates-work.candidates, 0) + 1
	props.ExecuteProperties.ScannedBytesLimit = max(work.maxBytes-work.bytes, 0) + 1
	state := recordlayer.NewScanLimiterState()
	props.ExecuteProperties.ScanState = state
	return props, state
}

// messageTextRoles lists the roles of MESSAGES_TEXT's groups by one
// positioned token scan per role, each skipping the role's (role, shard)
// groups.
func messageTextRoles(ctx context.Context, store *recordlayer.FDBRecordStore, idx *recordlayer.Index, work *queryWork) ([]string, error) {
	const op = "message roles"
	var out []string
	rng := recordlayer.TupleRangeAll
	for {
		props := recordlayer.ForwardScan()
		props.ExecuteProperties.ReturnedRowLimit = 1
		props, state := limitedScan(props, work)
		cur := store.ScanIndexByType(idx, recordlayer.IndexScanByTextToken, rng, nil, props)
		r, err := cur.OnNext(ctx)
		cur.Close()
		if err != nil {
			return nil, err
		}
		work.candidates += state.RecordsScanned()
		work.bytes += state.BytesScanned()
		if err := work.check(op); err != nil {
			return nil, err
		}
		if !r.HasNext() {
			if reason := r.GetNoNextReason(); reason != recordlayer.SourceExhausted && reason != recordlayer.ReturnLimitReached {
				return nil, failf("budget", op, "text scan stopped: %v", reason)
			}
			return out, nil
		}
		e := r.GetValue()
		role, ok := "", len(e.Key) > 0
		if ok {
			role, ok = e.Key[0].(string)
		}
		if !ok {
			return nil, fail("corruption", op, "malformed message text index entry")
		}
		out = append(out, role)
		rng = recordlayer.TupleRange{Low: tuple.Tuple{role}, LowEndpoint: recordlayer.EndpointTypeRangeExclusive, HighEndpoint: recordlayer.EndpointTypeTreeEnd}
	}
}

// textScanMatches runs one TextScan and returns the IDs of the messages its
// entries name, charging its reads to work.
func textScanMatches(ctx context.Context, store *recordlayer.FDBRecordStore, scan *recordlayer.TextScan, limit int, work *queryWork) ([]messageID, error) {
	const op = "message full-text query"
	props := recordlayer.ForwardScan()
	props.ExecuteProperties.ReturnedRowLimit = limit
	props, state := limitedScan(props, work)
	cur, err := scan.Scan(store, nil, props)
	if err != nil {
		return nil, typedError("config", op, "text scan", err)
	}
	defer cur.Close()
	md := store.GetRecordMetaData()
	var out []messageID
	for {
		r, err := cur.OnNext(ctx)
		if err != nil {
			return nil, err
		}
		if !r.HasNext() {
			work.candidates += state.RecordsScanned()
			work.bytes += state.BytesScanned()
			if reason := r.GetNoNextReason(); reason != recordlayer.SourceExhausted && reason != recordlayer.ReturnLimitReached {
				return nil, failf("budget", op, "text scan stopped: %v; candidates=%d logical_bytes=%d", reason, work.candidates, work.bytes)
			}
			return out, work.check(op)
		}
		id, _, err := messagePK(md, op, r.GetValue().PrimaryKey())
		if err != nil {
			return nil, err
		}
		out = append(out, id)
	}
}

// shardTextMatches unions the role's shard scans of the comparison typ over
// tokens. An ALL or PHRASE comparison of several terms matches only in a
// shard that holds every term, so it scans only the shards textShards keeps.
func shardTextMatches(ctx context.Context, store *recordlayer.FDBRecordStore, idx *recordlayer.Index, role string, typ recordlayer.TextComparisonType, tokens, terms []string, work *queryWork) ([]messageID, error) {
	shards := make([]int, messageTextShards)
	for i := range shards {
		shards[i] = i
	}
	if (typ == recordlayer.TextContainsAll || typ == recordlayer.TextContainsPhrase) && len(terms) > 1 {
		var err error
		if shards, err = textShards(ctx, store, idx, role, terms, work); err != nil {
			return nil, err
		}
	}
	scans := make([]*recordlayer.TextScan, len(shards))
	for i, shard := range shards {
		scans[i] = recordlayer.NewTextScan(idx, tuple.Tuple{role, int64(shard)}, recordlayer.NewTextComparisonTokens(typ, tokens, "", ""), nil)
	}
	found, err := textScans(ctx, store, scans, 0, work)
	if err != nil {
		return nil, err
	}
	var ids []messageID
	for _, f := range found {
		ids = append(ids, f...)
	}
	return ids, nil
}

// textSampleRows bounds the postings textShards counts per term in shard 0.
const textSampleRows = 16

// textShards returns the shards of role that hold every one of terms, or
// may: a scan of several terms opens a range read per term in each shard,
// so most of a role-less phrase query's reads were of shards lacking a
// rare term. It counts each term's postings in shard 0, up to
// textSampleRows, then probes the rarest of them in the other shards and
// keeps shard 0 if it holds every term and each other shard that holds
// the rarest. When every term is common in shard 0 a probe would rarely
// exclude a shard, so it keeps them all.
func textShards(ctx context.Context, store *recordlayer.FDBRecordStore, idx *recordlayer.Index, role string, terms []string, work *queryWork) ([]int, error) {
	term := func(shard int, t string) *recordlayer.TextScan {
		return recordlayer.NewTextScan(idx, tuple.Tuple{role, int64(shard)}, recordlayer.NewTextComparisonTokens(recordlayer.TextContainsAll, []string{t}, "", ""), nil)
	}
	sample := make([]*recordlayer.TextScan, len(terms))
	for i, t := range terms {
		sample[i] = term(0, t)
	}
	counts, err := textScans(ctx, store, sample, textSampleRows, work)
	if err != nil {
		return nil, err
	}
	rarest, holdsAll := 0, true
	for i, c := range counts {
		holdsAll = holdsAll && len(c) > 0
		if len(c) < len(counts[rarest]) {
			rarest = i
		}
	}
	var shards []int
	if holdsAll {
		shards = append(shards, 0)
	}
	if len(counts[rarest]) == textSampleRows {
		for shard := 1; shard < messageTextShards; shard++ {
			shards = append(shards, shard)
		}
		return shards, nil
	}
	probe := make([]*recordlayer.TextScan, messageTextShards-1)
	for i := range probe {
		probe[i] = term(i+1, terms[rarest])
	}
	held, err := textScans(ctx, store, probe, 1, work)
	if err != nil {
		return nil, err
	}
	for i, h := range held {
		if len(h) > 0 {
			shards = append(shards, i+1)
		}
	}
	return shards, nil
}

// textScans runs scans concurrently, each returning at most limit message
// IDs (0: unbounded); each may use the remaining budget, and their sum must
// fit it too.
func textScans(ctx context.Context, store *recordlayer.FDBRecordStore, scans []*recordlayer.TextScan, limit int, work *queryWork) ([][]messageID, error) {
	const op = "message full-text query"
	found := make([][]messageID, len(scans))
	subs := make([]queryWork, len(scans))
	errs := make([]error, len(scans))
	var wg sync.WaitGroup
	for i, scan := range scans {
		subs[i] = queryWork{maxCandidates: work.maxCandidates - work.candidates, maxBytes: work.maxBytes - work.bytes}
		wg.Go(func() { found[i], errs[i] = textScanMatches(ctx, store, scan, limit, &subs[i]) })
	}
	wg.Wait()
	for _, s := range subs {
		work.candidates += s.candidates
		work.bytes += s.bytes
	}
	for _, err := range errs {
		if err != nil {
			return nil, err
		}
	}
	if err := work.check(op); err != nil {
		return nil, err
	}
	return found, nil
}

// largeMessages lists the multipart messages of MESSAGES_LARGE, whose terms
// may lie in different parts: one scan.
func largeMessages(ctx context.Context, store *recordlayer.FDBRecordStore, work *queryWork) ([]messageID, error) {
	const op = "message full-text query"
	large, err := readableIndex(store, op, messagesLargeIndex)
	if err != nil {
		return nil, err
	}
	md := store.GetRecordMetaData()
	props, state := limitedScan(recordlayer.ForwardScan(), work)
	cur := store.ScanIndex(large, recordlayer.TupleRangeAllOf(tuple.Tuple{int64(1)}), nil, props)
	defer cur.Close()
	var out []messageID
	var scanned int
	var scannedBytes int64
	for {
		r, err := cur.OnNext(ctx)
		work.candidates += state.RecordsScanned() - scanned
		work.bytes += state.BytesScanned() - scannedBytes
		scanned, scannedBytes = state.RecordsScanned(), state.BytesScanned()
		if err != nil {
			return nil, err
		}
		if err := work.check(op); err != nil {
			return nil, err
		}
		if !r.HasNext() {
			if reason := r.GetNoNextReason(); reason != recordlayer.SourceExhausted {
				return nil, failf("budget", op, "large message scan stopped: %v; candidates=%d logical_bytes=%d", reason, work.candidates, work.bytes)
			}
			return out, nil
		}
		id, _, err := messagePK(md, op, r.GetValue().PrimaryKey())
		if err != nil {
			return nil, err
		}
		out = append(out, id)
	}
}

// spreadAllMatches finds the messages of large that hold every term in some
// part of role's text: per message one scan per term bounded to the
// message's entries.
func spreadAllMatches(ctx context.Context, store *recordlayer.FDBRecordStore, text *recordlayer.Index, role string, terms []string, large []messageID, work *queryWork) ([]messageID, error) {
	const op = "message full-text query"
	var out []messageID
	for _, id := range large {
		// The TEXT entries after the token are the message's primary key.
		prefix, err := tableKey(store, op, messagesRecordType, id.writer, id.seq)
		if err != nil {
			return nil, err
		}
		within := recordlayer.TupleRangeAllOf(prefix)
		group := tuple.Tuple{role, otelsql.MessageShard(id.writer)}
		all := true
		for _, t := range terms {
			cmp := recordlayer.NewTextComparisonTokens(recordlayer.TextContainsAll, []string{t}, "", "")
			found, err := textScanMatches(ctx, store, recordlayer.NewTextScan(text, group, cmp, &within), 1, work)
			if err != nil {
				return nil, err
			}
			if len(found) == 0 {
				all = false
				break
			}
		}
		if all {
			out = append(out, id)
		}
	}
	return out, nil
}

// QueryMessageFullText searches message text; the exporter must index it.
func (e *Exporter) QueryMessageFullText(ctx context.Context, q MessageFullTextQuery) (MessageFullTextPage, error) {
	const op = "message full-text query"
	empty := MessageFullTextPage{Hits: []MessageSpanHit{}}
	if !e.cfg.EnableMessageFullText {
		return empty, fail("config", op, "enable_message_full_text is off; message text is not indexed")
	}
	if err := e.begin(op); err != nil {
		return empty, err
	}
	defer e.active.Done()
	return e.reader.QueryMessageFullText(e.txnContext(ctx), q)
}
