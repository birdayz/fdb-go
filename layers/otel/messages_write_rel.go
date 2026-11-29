package otel

// GenAI message storage on a tenant store (rfcs/relational-exporter-migration.md
// §1.5, §3.1) in OTEL_V1 rows. Unique elements are
// MESSAGES rows deduplicated by MESSAGES_HASH (content_hash in the v2 domain,
// the store being the tenant); writers number them (writer, seq) from the
// STORE_META("message_writer") counter, with shard = writer % 16, so
// MESSAGES_TEXT postings append. Small messages share group commits, large
// ones commit their tails first and part 0 last, and MESSAGE_TRACES markers
// precede the spans whose SPANS_REF_CHUNKS reference them.
//
// Message rows are immutable, shared by every span of the store that
// references them, and never collected.

import (
	"context"
	"encoding/hex"
	"sort"
	"sync"
	"time"

	"fdb.dev/layers/otel/otelsql"
	"fdb.dev/layers/otel/otelsql/otelv1pb"
	"fdb.dev/pkg/fdbgo/fdb"
	"fdb.dev/pkg/recordlayer"
	tracepb "go.opentelemetry.io/proto/otlp/trace/v1"
	"google.golang.org/protobuf/proto"
)

// enqueue queues plans for group commit and waits until they settle or ctx
// ends. The shared transactions run under ctx's values without its
// cancellation, as they hold other callers' messages; a canceled caller's
// still-queued messages are dropped.
func (m *relMessageStore) enqueue(ctx context.Context, plans []*messagePlan) (MessageStoreStats, error) {
	q := &m.queue
	sub := &messageSubmission{left: len(plans), done: make(chan struct{})}
	q.mu.Lock()
	if q.closed {
		q.mu.Unlock()
		return MessageStoreStats{}, fail("operation", "message persist", "message queue is closed")
	}
	for _, p := range plans {
		q.pending = append(q.pending, queuedMessage{p, sub})
	}
	start := max(min(messageWriterLimit-q.loops, (len(q.pending)+messageTxnMessages-1)/messageTxnMessages), 0)
	q.loops += start
	q.workers.Add(start)
	q.mu.Unlock()
	loopCtx := context.WithoutCancel(ctx)
	for range start {
		go m.queueLoop(loopCtx)
	}
	select {
	case <-sub.done:
		q.mu.Lock()
		defer q.mu.Unlock()
		return sub.stats, sub.err
	case <-ctx.Done():
		err := wrap("canceled", "message persist", ctx.Err())
		q.mu.Lock()
		defer q.mu.Unlock()
		if sub.err == nil && sub.left > 0 {
			sub.err = err
			close(sub.done)
		}
		return MessageStoreStats{}, err
	}
}

// queueLoop commits queued messages one transaction at a time, releasing its
// writer after each so waiting large-message jobs can take it; messages
// queued meanwhile join the next transaction.
func (m *relMessageStore) queueLoop(ctx context.Context) {
	q := &m.queue
	defer q.workers.Done()
	for {
		w, err := m.acquireWriter(ctx)
		batch := q.take()
		if len(batch) == 0 {
			if err == nil {
				m.releaseWriter(w)
			}
			return
		}
		if err != nil {
			q.finish(batch, MessageStoreStats{}, err)
			continue
		}
		plans := make([]*messagePlan, len(batch))
		for i, qm := range batch {
			plans[i] = qm.plan
		}
		var mu sync.Mutex
		var stats MessageStoreStats
		err = m.writeWithFallback(ctx, w, plans, &stats, &mu, func() error {
			return m.writeSmallMessages(ctx, w, plans, &stats, &mu)
		})
		m.releaseWriter(w)
		q.finish(batch, stats, err)
	}
}

// writeWithFallback runs write and, while it fails with FDB's
// transaction_too_large, stores plans again as multipart messages cut at a
// quarter of the distinct tokens, down to messageSegmentMinTokens.
func (m *relMessageStore) writeWithFallback(ctx context.Context, w *messageWriter, plans []*messagePlan, stats *MessageStoreStats, mu *sync.Mutex, write func() error) error {
	err := write()
	for distinct := messageSegmentTokens / 4; m.fullText && distinct >= messageSegmentMinTokens && isTransactionTooLarge(err); distinct /= 4 {
		for _, p := range plans {
			if p, err = planRelMessage(p.element, planHash(p), true, distinct); err != nil {
				return err
			}
			if err = m.writeLargeMessage(ctx, w, p, stats, mu); err != nil {
				break
			}
		}
	}
	return err
}

// runMessageTxn runs body in one store transaction, counting retries and
// the committed attempt's TEXT index work.
func (m *relMessageStore) runMessageTxn(ctx context.Context, stats *MessageStoreStats, mu *sync.Mutex, body func(*recordlayer.FDBRecordStore) (MessageStoreStats, error)) error {
	const op = "message persist"
	var got MessageStoreStats
	var attempts int64
	started := time.Now()
	err := m.store.run(ctx, op, func(store *recordlayer.FDBRecordStore) error {
		attempts++
		timer := recordlayer.NewStoreTimer()
		store.Context().SetTimer(timer)
		if err := m.probe("message-before-write", store); err != nil {
			return err
		}
		var err error
		if got, err = body(store); err != nil {
			return err
		}
		messageTimerStats(timer, &got)
		return m.probe("message-before-commit", store)
	})
	mu.Lock()
	defer mu.Unlock()
	stats.Retries += max(attempts-1, 0)
	stats.TxnNs += time.Since(started).Nanoseconds()
	if err == nil {
		got.Transactions = 1
		stats.Add(got)
	}
	return err
}

// writeSmallMessages saves single-part messages in one transaction,
// numbering the absent ones in w.
func (m *relMessageStore) writeSmallMessages(ctx context.Context, w *messageWriter, plans []*messagePlan, stats *MessageStoreStats, mu *sync.Mutex) error {
	const op = "message persist"
	// Failed in-flight claims can put one digest in several submissions.
	original := plans
	unique := make([]*messagePlan, 0, len(plans))
	byDigest := make(map[messageDigest]*messagePlan, len(plans))
	for _, p := range plans {
		if byDigest[p.element.digest] == nil {
			byDigest[p.element.digest] = p
			unique = append(unique, p)
		}
	}
	plans = unique
	base := w.next
	// A commit whose outcome is unknown may have used every seq even when
	// the retry finds only dedup hits, so the whole range is reserved first.
	w.next = base + int64(len(plans))
	err := m.runMessageTxn(ctx, stats, mu, func(store *recordlayer.FDBRecordStore) (MessageStoreStats, error) {
		var s MessageStoreStats
		found, err := readPlanHashes(store, plans)
		if err != nil {
			return s, err
		}
		seq := base
		var absent []*messagePlan
		var records []proto.Message
		for k, p := range plans {
			p.element.written = false
			if found[k].valid() {
				p.element.id = found[k]
				s.Present++
				continue
			}
			seq++
			p.element.id = messageID{w.id, seq}
			setRelMessageID(p.records[0], p.element.id)
			absent = append(absent, p)
			records = append(records, p.records[0])
		}
		if err := canceled(ctx, op); err != nil {
			return s, err
		}
		// One batch: the existence reads and the TEXT bunch reads each take
		// one round trip for every record.
		if _, err := store.SaveRecordBatch(records); err != nil {
			return s, err
		}
		for _, p := range absent {
			p.element.written = true
			s.Written++
			s.Parts++
			s.Postings += p.postings
			s.UnindexedTokens += p.unindexed
		}
		return s, nil
	})
	if err == nil {
		for _, p := range plans {
			if p.element.written {
				p.element.outcome = MessageStoreStats{Written: 1, Parts: 1, Postings: p.postings, UnindexedTokens: p.unindexed}
			} else {
				p.element.outcome.Present = 1
			}
		}
		for _, p := range original {
			if canonical := byDigest[p.element.digest]; canonical != p {
				p.element.id = canonical.element.id
				p.element.written = false
				p.element.outcome.Present = 1
			}
		}
	}
	return err
}

// writeLargeMessage commits the tails in transactions of up to
// messagePartTxnBytes, then part 0. Each transaction rechecks the hash; a
// message found stored ends the write. The message takes a fresh seq per
// call, so a failed attempt's tails are never published under it.
func (m *relMessageStore) writeLargeMessage(ctx context.Context, w *messageWriter, p *messagePlan, stats *MessageStoreStats, mu *sync.Mutex) error {
	const op = "message persist"
	if p.element.outcome.Written != 0 || p.element.outcome.Present != 0 {
		return nil // an earlier fallback pass already committed this outcome
	}
	var committed MessageStoreStats
	var committedMu sync.Mutex
	defer func() {
		p.element.outcome.Parts += committed.Parts
		p.element.outcome.Postings += committed.Postings
		p.element.outcome.UnindexedTokens += committed.UnindexedTokens
		if committed.Written > 0 {
			p.element.outcome.Written = 1
		} else if committed.Present > 0 {
			p.element.outcome.Present = 1
		}
		mu.Lock()
		stats.Add(committed)
		mu.Unlock()
	}()
	p.element.written = false
	w.next++
	id := messageID{w.id, w.next}
	for _, r := range p.records {
		setRelMessageID(r, id)
	}
	present := false
	check := func(store *recordlayer.FDBRecordStore) (bool, error) {
		found, err := readPlanHashes(store, []*messagePlan{p})
		if err != nil || !found[0].valid() {
			return false, err
		}
		p.element.id = found[0]
		return true, nil
	}
	for next := 1; next < len(p.records) && !present; {
		lo := next
		err := m.runMessageTxn(ctx, &committed, &committedMu, func(store *recordlayer.FDBRecordStore) (MessageStoreStats, error) {
			next = lo
			var err error
			if present, err = check(store); err != nil || present {
				return MessageStoreStats{Present: 1}, err
			}
			var s MessageStoreStats
			for next < len(p.records) {
				if err := canceled(ctx, op); err != nil {
					return s, err
				}
				if _, err := store.SaveRecord(p.records[next]); err != nil {
					return s, err
				}
				next++
				s.Parts++
				n, err := store.Context().Transaction().GetApproximateSize().Get()
				if err != nil {
					return s, err
				}
				if n >= messagePartTxnBytes {
					break
				}
			}
			return s, nil
		})
		if err != nil {
			return err
		}
	}
	if present {
		return nil
	}
	return m.runMessageTxn(ctx, &committed, &committedMu, func(store *recordlayer.FDBRecordStore) (MessageStoreStats, error) {
		present, err := check(store)
		if err != nil || present {
			return MessageStoreStats{Present: 1}, err
		}
		if _, err := store.SaveRecord(p.records[0]); err != nil {
			return MessageStoreStats{}, err
		}
		p.element.id, p.element.written = id, true
		return MessageStoreStats{Written: 1, Parts: 1, Postings: p.postings, UnindexedTokens: p.unindexed}, nil
	})
}

// ---------------------------------------------------------------------------
// Trace markers and span references
// ---------------------------------------------------------------------------

// persistTraceMarkers saves the absent MESSAGE_TRACES markers of d's
// references before any span commits. The snapshot presence reads are safe:
// concurrent saves of one marker conflict on their own existence reads.
func (m *relMessageStore) persistTraceMarkers(ctx context.Context, d *messageDecomposition) (int64, error) {
	const op = "message trace markers"
	seen := map[traceMarker]bool{}
	var pending []traceMarker
	for key, uses := range d.uses {
		trace := key[:32]
		for _, u := range uses {
			k := traceMarker{u.element.id, trace}
			if !k.id.valid() {
				return 0, fail("operation", op, "message element has no stored ID")
			}
			if !seen[k] && !m.markers.has(k) {
				seen[k] = true
				pending = append(pending, k)
			}
		}
	}
	sort.Slice(pending, func(i, j int) bool {
		if pending[i].id != pending[j].id {
			return pending[i].id.less(pending[j].id)
		}
		return pending[i].trace < pending[j].trace
	})
	var written int64
	for lo := 0; lo < len(pending); lo += messageMarkerTxn {
		group := pending[lo:min(lo+messageMarkerTxn, len(pending))]
		var n int64
		err := m.store.run(ctx, op, func(store *recordlayer.FDBRecordStore) error {
			n = 0
			if err := m.probe("marker-before-write", store); err != nil {
				return err
			}
			records := store.RecordsSubspace()
			snap := store.Context().Transaction().Snapshot()
			reads := make([]fdb.RangeResult, len(group))
			traces := make([][]byte, len(group))
			for i, k := range group {
				trace, err := hex.DecodeString(k.trace)
				if err != nil {
					return wrap("operation", op, err)
				}
				traces[i] = trace
				pk, err := tableKey(store, op, messageTracesRecordType, k.id.writer, k.id.seq, trace)
				if err != nil {
					return err
				}
				r, err := fdb.PrefixRange(records.Pack(pk))
				if err != nil {
					return err
				}
				reads[i] = snap.GetRange(r, fdb.RangeOptions{Limit: 1})
			}
			var absent []proto.Message
			for i, k := range group {
				rows, err := reads[i].GetSliceWithError()
				if err != nil {
					return err
				}
				if len(rows) == 0 {
					absent = append(absent, otelsql.BuildMessageTraceCompiled(k.id.writer, k.id.seq, traces[i]))
				}
			}
			if len(absent) == 0 {
				return nil
			}
			n = int64(len(absent))
			_, err := store.SaveRecordBatch(absent)
			return err
		})
		if err != nil {
			return written, err
		}
		written += n
		m.markers.add(group)
	}
	return written, nil
}

// refChunks packs one span's references into SPANS.ref_chunks values. An
// element without a stored ID packs as messagePlaceholderID, which chunks as
// any real ID does (otelsql.PackRefChunks), so preflight sizing holds.
func (m *relMessageStore) refChunks(uses []messageUse) ([][]byte, error) {
	chunks, err := otelsql.PackRefChunks(messageRefs(uses))
	if err != nil {
		return nil, typedError("admission", "message references", "pack", err)
	}
	return chunks, nil
}

// messageRefs is uses as otelsql.MessageRef, for PackRefChunks or
// otelsql.Span.Refs.
func messageRefs(uses []messageUse) []otelsql.MessageRef {
	refs := make([]otelsql.MessageRef, len(uses))
	for i, u := range uses {
		id := u.element.id
		if !id.valid() {
			id = messagePlaceholderID
		}
		refs[i] = otelsql.MessageRef{Writer: id.writer, Seq: id.seq, Attribute: u.attribute, Newest: u.newest, Ordinals: u.ordinals}
	}
	return refs
}

// ---------------------------------------------------------------------------
// Reconstruction
// ---------------------------------------------------------------------------

// reconstruct restores, in place, the original attribute values of a loaded
// single-span ResourceSpans from the MESSAGES rows its manifests name, in
// two read waves (heads, then the remaining raw parts of multipart
// messages), counting every row read in work. LoadSpanOTLP has no budget
// (§1.3), so the count never fails the load: a span may hold 16 MiB elements.
func (m *relMessageStore) reconstruct(ctx context.Context, store *recordlayer.FDBRecordStore, rs *tracepb.ResourceSpans, work *queryWork) error {
	p, err := planReconstruct(ctx, []*tracepb.ResourceSpans{rs})
	if err != nil || len(p.sites) == 0 {
		return err
	}
	raws, _, err := loadRelMessages(store, p.refs, p.encodings, work, nil)
	if err != nil {
		return err
	}
	out, err := p.apply(raws)
	if err != nil {
		return err
	}
	proto.Reset(rs)
	proto.Merge(rs, out[0])
	return nil
}

// loadRelMessages returns the raw element bytes of each message, read in two
// waves: the heads, then the other parts of multipart messages. Without
// admit each message's parts are requested as its head arrives; with admit
// the second wave waits for every head and runs only if admit accepts the
// messages' raw sizes, else ok is false.
func loadRelMessages(store *recordlayer.FDBRecordStore, refs []messageID, encodings map[messageID]string, work *queryWork, admit func(sizes map[messageID]int64) bool) (raws map[messageID][]byte, ok bool, err error) {
	const op = "message reconstruct"
	load := func(id messageID, part int64) (recordlayer.PendingRead[*recordlayer.FDBStoredRecord[proto.Message]], error) {
		pk, err := tableKey(store, op, messagesRecordType, id.writer, id.seq, part)
		if err != nil {
			return nil, err
		}
		return store.LoadRecordAsync(pk, nil), nil
	}
	get := func(f recordlayer.PendingRead[*recordlayer.FDBStoredRecord[proto.Message]], id messageID, what string) (*otelv1pb.MESSAGES, error) {
		r, err := f.Get()
		if err != nil {
			return nil, err
		}
		if r == nil {
			return nil, failf("corruption", op, "missing %s of message %d/%d", what, id.writer, id.seq)
		}
		work.candidates++
		work.bytes += int64(r.KeySize + r.ValueSize)
		return compiledRecord[*otelv1pb.MESSAGES](op, r)
	}
	heads := make([]recordlayer.PendingRead[*recordlayer.FDBStoredRecord[proto.Message]], len(refs))
	for i, id := range refs {
		var err error
		if heads[i], err = load(id, 0); err != nil {
			return nil, false, err
		}
	}
	type rest struct {
		id    messageID
		size  int64
		count int64 // parts after the head
		parts []recordlayer.PendingRead[*recordlayer.FDBStoredRecord[proto.Message]]
	}
	request := func(x *rest) error {
		for p := int64(1); p <= x.count; p++ {
			f, err := load(x.id, p)
			if err != nil {
				return err
			}
			x.parts = append(x.parts, f)
		}
		return nil
	}
	var more []rest
	sizes := make(map[messageID]int64, len(refs))
	out := make(map[messageID][]byte, len(refs))
	for i, id := range refs {
		h, err := get(heads[i], id, "head")
		if err != nil {
			return nil, false, err
		}
		parts, size := h.GetPARTS(), h.GetRAW_BYTES()
		if h.GetENCODING() != encodings[id] || parts < 1 || size < 0 || size > maxMessageBytes {
			return nil, false, failf("corruption", op, "message %d/%d header disagrees with its manifest", id.writer, id.seq)
		}
		sizes[id] = size
		if raw := h.GetRAW(); int64(len(raw)) == size {
			out[id] = raw
			continue
		}
		x := rest{id: id, size: size}
		out[id] = append([]byte(nil), h.GetRAW()...)
		for p := int64(1); p < parts && p*messagePartRawBytes < size; p++ {
			x.count++
		}
		if admit == nil {
			if err := request(&x); err != nil {
				return nil, false, err
			}
		}
		more = append(more, x)
	}
	if admit != nil {
		if !admit(sizes) {
			return nil, false, nil
		}
		for k := range more {
			if err := request(&more[k]); err != nil {
				return nil, false, err
			}
		}
	}
	for _, x := range more {
		for _, f := range x.parts {
			r, err := get(f, x.id, "part")
			if err != nil {
				return nil, false, err
			}
			out[x.id] = append(out[x.id], r.GetRAW()...)
		}
		if int64(len(out[x.id])) != x.size {
			return nil, false, failf("corruption", op, "message %d/%d has %d raw bytes, header says %d", x.id.writer, x.id.seq, len(out[x.id]), x.size)
		}
	}
	return out, true, nil
}
