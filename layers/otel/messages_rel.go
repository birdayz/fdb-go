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
	"bytes"
	"context"
	"sync"
	"time"

	"fdb.dev/layers/otel/otelsql"
	"fdb.dev/layers/otel/otelsql/otelv1pb"
	"fdb.dev/pkg/fdbgo/fdb"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
	"fdb.dev/pkg/recordlayer"
	"google.golang.org/protobuf/proto"
)

// OTEL_V1 message tables and indexes.
const (
	messagesRecordType      = "MESSAGES"
	messageTracesRecordType = "MESSAGE_TRACES"
	messagesHashIndex       = "MESSAGES_HASH"    // content_hash, unique
	messagesTextIndex       = "MESSAGES_TEXT"    // FULLTEXT content, groups (role, shard)
	messagesLargeIndex      = "MESSAGES_LARGE"   // ("L", writer, seq) of multipart text
	spansRefChunksIndex     = "SPANS_REF_CHUNKS" // trace_id, start_ns, span_id, chunk, refs
)

// relMessageStore stores the GenAI messages of one tenant store's exporter:
// its writers, group-commit queue, in-flight claims and marker cache are
// this exporter's; other exporters of the store dedup through MESSAGES_HASH.
type relMessageStore struct {
	store    *tenantStore
	fullText bool
	writers  messageWriters
	queue    messageQueue
	inflight sync.Map // messageDigest -> *inflightMessage
	markers  markerCache
	// hook, when set, runs at named stages of the message transactions;
	// tests use it to interleave failures and concurrent work.
	hook func(stage string, store *recordlayer.FDBRecordStore) error
}

// newRelMessageStore stores messages on s; fullText also indexes their text,
// writes trace markers, and sets the message pipeline sizer on every open of s.
func newRelMessageStore(s *tenantStore, fullText bool) *relMessageStore {
	s.fullText = fullText
	return &relMessageStore{store: s, fullText: fullText}
}

// close rejects new group commits and joins the queue's workers; it does
// not cancel the shared transactions in flight.
func (m *relMessageStore) close() { m.queue.close() }

func (m *relMessageStore) probe(stage string, store *recordlayer.FDBRecordStore) error {
	if m.hook != nil {
		return m.hook(stage, store)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Rows
// ---------------------------------------------------------------------------

// compiledRecord is a loaded record as its compiled otelv1pb type, which a
// store opened with the compiled metadata decodes it as.
func compiledRecord[T proto.Message](op string, rec *recordlayer.FDBStoredRecord[proto.Message]) (T, error) {
	out, ok := rec.Record.(T)
	if !ok {
		return out, failf("ownership", op, "record %v is %T, not the compiled OTEL_V1 type", rec.PrimaryKey, rec.Record)
	}
	return out, nil
}

// messagePK reads (writer, seq, part) from a MESSAGES primary key.
func messagePK(md *recordlayer.RecordMetaData, op string, pk tuple.Tuple) (messageID, int64, error) {
	bad := failf("corruption", op, "malformed message primary key %v", pk)
	rt := md.GetRecordType(messagesRecordType)
	if rt == nil {
		return messageID{}, 0, failf("ownership", op, "%s is not in the store's metadata", messagesRecordType)
	}
	if rt.PrimaryKeyHasRecordTypePrefix() {
		if len(pk) == 0 || pk[0] != rt.GetRecordTypeKey() {
			return messageID{}, 0, bad
		}
		pk = pk[1:]
	}
	if len(pk) != 3 {
		return messageID{}, 0, bad
	}
	w, wok := pk[0].(int64)
	s, sok := pk[1].(int64)
	part, pok := pk[2].(int64)
	id := messageID{w, s}
	if !wok || !sok || !pok || !id.valid() || part < 0 {
		return messageID{}, 0, bad
	}
	return id, part, nil
}

// planRelMessage plans an element's MESSAGES rows: raw chunk i and text
// segment i form part i, every text part repeats the role, and part 0
// carries the content hash and the whole message's columns. The rows carry
// a placeholder ID until setRelMessageID assigns the stored one.
func planRelMessage(el *messageElement, hash []byte, fullText bool, distinct int) (*messagePlan, error) {
	const op = "message records"
	mp, err := splitMessageParts(el, fullText, distinct)
	if err != nil {
		return nil, err
	}
	p := &messagePlan{element: el, unindexed: mp.unindexed}
	parts := max(len(mp.chunks), len(mp.segments), 1)
	for i := range parts {
		part := otelsql.MessagePart{Writer: 1, Seq: 1, Part: int64(i)}
		var seg *messageSegment
		if i < len(mp.segments) {
			seg = &mp.segments[i]
			part.Text = &otelsql.MessageText{Role: mp.role, Content: seg.text, TokenOffset: int64(seg.offset)}
		}
		if i < len(mp.chunks) {
			part.Raw = mp.chunks[i]
			p.raw += int64(len(mp.chunks[i]))
		}
		if i == 0 {
			part.ContentHash = hash
			part.Encoding = el.encoding
			part.RawBytes = int64(len(el.raw))
			part.Parts = int64(parts)
			part.UnindexedTokens = p.unindexed
			part.Large = fullText && len(mp.segments) > 1
		}
		rec, err := otelsql.BuildMessageCompiled(part)
		if err != nil {
			return nil, typedError("admission", op, "message row", err)
		}
		if seg != nil {
			n := int64(seg.postings)
			if rec.GetCONTENT() != seg.text {
				// The content holds OverlongTokenPlaceholder for overlong tokens,
				// which MESSAGES_TEXT indexes: count its postings as stored.
				if n, err = distinctTextTokens(rec.GetCONTENT()); err != nil {
					return nil, err
				}
			}
			p.postings += n
		}
		p.records = append(p.records, rec)
	}
	return p, nil
}

// distinctTextTokens counts the distinct tokens MESSAGES_TEXT (the default
// tokenizer) indexes for content.
func distinctTextTokens(content string) (int64, error) {
	m, err := recordlayer.DefaultTextTokenizerInstance().TokenizeToMap(content, recordlayer.GlobalMinVersion, recordlayer.TokenizerModeIndex)
	if err != nil {
		return 0, typedError("config", "message text segments", "tokenizer", err)
	}
	return int64(len(m)), nil
}

// setRelMessageID gives a planned row its stored ID and the writer's shard.
func setRelMessageID(m proto.Message, id messageID) {
	r := m.(*otelv1pb.MESSAGES)
	r.WRITER, r.SEQ, r.SHARD = proto.Int64(id.writer), proto.Int64(id.seq), proto.Int64(otelsql.MessageShard(id.writer))
}

// planHash is the content hash of a plan's element, held by its part 0.
func planHash(p *messagePlan) []byte {
	return p.records[0].(*otelv1pb.MESSAGES).GetCONTENT_HASH()
}

// ---------------------------------------------------------------------------
// Writers
// ---------------------------------------------------------------------------

// acquireWriter waits for a writer slot and reuses a free writer or
// allocates one in a free shard of this exporter; the store-wide counter
// keeps writer IDs unique across exporters.
func (m *relMessageStore) acquireWriter(ctx context.Context) (*messageWriter, error) {
	m.writers.once.Do(func() { m.writers.slots = make(chan struct{}, messageWriterLimit) })
	select {
	case m.writers.slots <- struct{}{}:
	case <-ctx.Done():
		return nil, wrap("canceled", "message writer", ctx.Err())
	}
	w, err := m.takeWriter(ctx)
	if err != nil {
		<-m.writers.slots
	}
	return w, err
}

func (m *relMessageStore) takeWriter(ctx context.Context) (*messageWriter, error) {
	const op = "message writer"
	m.writers.mu.Lock()
	if n := len(m.writers.free); n > 0 {
		w := m.writers.free[n-1]
		m.writers.free = m.writers.free[:n-1]
		m.writers.mu.Unlock()
		return w, nil
	}
	// The writer slots bound the writers to messageTextShards, so a shard is free.
	shard := int64(0)
	for m.writers.shards[shard] {
		shard++
	}
	m.writers.shards[shard] = true
	m.writers.mu.Unlock()
	var id int64
	err := m.store.run(ctx, op, func(store *recordlayer.FDBRecordStore) error {
		if err := m.probe("writer-before-write", store); err != nil {
			return err
		}
		// A read-modify-write in this transaction: the serializable read
		// conflicts with a concurrent allocator's, so IDs never repeat.
		row, ok, err := loadStoreMeta(store, otelsql.StoreMetaMessageWriter)
		if err != nil {
			return err
		}
		last := int64(0)
		if ok {
			if row.Int == nil || *row.Int < 1 {
				return fail("corruption", op, "malformed message writer counter")
			}
			last = *row.Int
		}
		id = nextWriterID(last, shard)
		return saveStoreMeta(store, otelsql.StoreMeta{Name: otelsql.StoreMetaMessageWriter, Int: &id})
	})
	if err != nil {
		m.writers.mu.Lock()
		m.writers.shards[shard] = false
		m.writers.mu.Unlock()
		return nil, err
	}
	return &messageWriter{id: id}, nil
}

func (m *relMessageStore) releaseWriter(w *messageWriter) {
	m.writers.mu.Lock()
	m.writers.free = append(m.writers.free, w)
	m.writers.mu.Unlock()
	<-m.writers.slots
}

// ---------------------------------------------------------------------------
// Dedup reads
// ---------------------------------------------------------------------------

// hashRows issues one MESSAGES_HASH range read per content hash, snapshot or
// serializable, so a concurrent writer of the same message conflicts with a
// serializable reader.
func hashRows(store *recordlayer.FDBRecordStore, op string, hashes [][]byte, snapshot bool) (func(i int) (messageID, error), error) {
	md := store.GetRecordMetaData()
	idx := md.GetIndex(messagesHashIndex)
	if idx == nil {
		return nil, failf("ownership", op, "index %s is not in the store's metadata", messagesHashIndex)
	}
	space := store.IndexSubspace(idx)
	var tx fdb.ReadTransaction = store.Context().Transaction()
	if snapshot {
		tx = store.Context().Transaction().Snapshot()
	}
	pending := make([]fdb.RangeResult, len(hashes))
	for i, h := range hashes {
		r, err := fdb.PrefixRange(space.Pack(tuple.Tuple{h}))
		if err != nil {
			return nil, err
		}
		pending[i] = tx.GetRange(r, fdb.RangeOptions{Limit: 1})
	}
	return func(i int) (messageID, error) {
		rows, err := pending[i].GetSliceWithError()
		if err != nil || len(rows) == 0 {
			return messageID{}, err
		}
		key, err := space.Unpack(rows[0].Key)
		if err != nil || len(key) == 0 || !bytes.Equal(asBytes(key[0]), hashes[i]) {
			return messageID{}, fail("corruption", op, "malformed message hash index entry")
		}
		id, part, err := messagePK(md, op, idx.EntryPrimaryKey(key))
		if err != nil {
			return messageID{}, err
		}
		if part != 0 {
			return messageID{}, fail("corruption", op, "message hash index entry names a part other than 0")
		}
		return id, nil
	}, nil
}

func asBytes(v tuple.TupleElement) []byte {
	b, _ := v.([]byte)
	return b
}

// readMessagePresence reads, in one snapshot transaction, which elements are
// already stored. It is a hint: writes recheck presence.
func (m *relMessageStore) readMessagePresence(ctx context.Context, elements []*messageElement) (map[messageDigest]messageID, error) {
	const op = "message presence"
	var found map[messageDigest]messageID
	err := m.store.read(ctx, op, func(store *recordlayer.FDBRecordStore) error {
		found = map[messageDigest]messageID{}
		hs := make([][]byte, len(elements))
		for i, el := range elements {
			hs[i] = el.digest[:]
		}
		get, err := hashRows(store, op, hs, true)
		if err != nil {
			return err
		}
		for i, el := range elements {
			id, err := get(i)
			if err != nil {
				return err
			}
			if id.valid() {
				found[el.digest] = id
			}
		}
		return nil
	})
	return found, err
}

// readPlanHashes is the serializable dedup read of plans' messages inside a
// write transaction.
func readPlanHashes(store *recordlayer.FDBRecordStore, plans []*messagePlan) ([]messageID, error) {
	const op = "message persist"
	hs := make([][]byte, len(plans))
	for i, p := range plans {
		hs[i] = planHash(p)
	}
	get, err := hashRows(store, op, hs, false)
	if err != nil {
		return nil, err
	}
	out := make([]messageID, len(plans))
	for i := range plans {
		if out[i], err = get(i); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Persistence
// ---------------------------------------------------------------------------

// persist stores d's unique elements, then (fulltext) their trace markers,
// before any span referencing them commits, and sets every element's ID.
// Elements already stored, or being stored by another call of this
// exporter, are not written again; other exporters' duplicates are resolved
// by the serializable MESSAGES_HASH read.
func (m *relMessageStore) persist(ctx context.Context, d *messageDecomposition) (stats MessageStoreStats, err error) {
	if d == nil || len(d.elements) == 0 {
		return stats, nil
	}
	started := time.Now()
	defer func() { stats.WallNs = time.Since(started).Nanoseconds() }()
	found, err := m.readMessagePresence(ctx, d.elements)
	if err != nil {
		return stats, err
	}
	stats.Transactions++
	var owned, awaited []*messageElement
	var waits, claims []*inflightMessage
	for _, el := range d.elements {
		if id, ok := found[el.digest]; ok {
			el.id = id
			stats.Present++
			continue
		}
		claim := &inflightMessage{done: make(chan struct{})}
		if other, loaded := m.inflight.LoadOrStore(el.digest, claim); loaded {
			if err := m.probe("message-await", nil); err != nil {
				return stats, err
			}
			awaited = append(awaited, el)
			waits = append(waits, other.(*inflightMessage))
			continue
		}
		owned = append(owned, el)
		claims = append(claims, claim)
	}
	written, err := m.storeMessages(ctx, owned)
	stats.Add(written)
	// Release claims before waiting, so no two calls wait on each other; a
	// failed claim leaves no ID, as its ID may name an uncommitted attempt.
	for i, el := range owned {
		if err == nil {
			claims[i].id = el.id
		}
		m.inflight.Delete(el.digest)
		close(claims[i].done)
	}
	if err != nil {
		return stats, err
	}
	var retry []*messageElement
	for i, el := range awaited {
		select {
		case <-waits[i].done:
		case <-ctx.Done():
			return stats, wrap("canceled", "message persist", ctx.Err())
		}
		if el.id = waits[i].id; el.id.valid() {
			stats.Present++
		} else {
			retry = append(retry, el) // the other call failed
		}
	}
	written, err = m.storeMessages(ctx, retry)
	stats.Add(written)
	if err != nil || !m.fullText {
		return stats, err
	}
	markers, err := m.persistTraceMarkers(ctx, d)
	stats.TraceMarkers += markers
	return stats, err
}

// storeMessages plans every element before the first write, so an admission
// failure leaves nothing behind, then writes them.
func (m *relMessageStore) storeMessages(ctx context.Context, elements []*messageElement) (MessageStoreStats, error) {
	if len(elements) == 0 {
		return MessageStoreStats{}, nil
	}
	plans := make([]*messagePlan, len(elements))
	if err := parallelMessageWork(len(elements), func(i int) error {
		var err error
		plans[i], err = planRelMessage(elements[i], elements[i].digest[:], m.fullText, messageSegmentTokens)
		return err
	}); err != nil {
		return MessageStoreStats{}, err
	}
	if err := canceled(ctx, "message persist"); err != nil {
		return MessageStoreStats{}, err
	}
	return m.writeMessages(ctx, plans)
}

// writeMessages stores single-part plans through the group-commit queue and
// multipart plans tails first, setting each element's ID. A committed part 0
// therefore denotes a complete message.
func (m *relMessageStore) writeMessages(ctx context.Context, plans []*messagePlan) (MessageStoreStats, error) {
	const op = "message persist"
	// A trace's messages queue together to share rare-token bunch reads.
	var large []*messagePlan
	var byTrace [][]*messagePlan
	index := map[string]int{}
	for _, p := range plans {
		if len(p.records) > 1 {
			large = append(large, p)
			continue
		}
		i, ok := index[p.element.trace]
		if !ok {
			i = len(byTrace)
			index[p.element.trace] = i
			byTrace = append(byTrace, nil)
		}
		byTrace[i] = append(byTrace[i], p)
	}
	var small []*messagePlan
	for _, unit := range byTrace {
		small = append(small, unit...)
	}
	var stats MessageStoreStats
	var smallErr error
	var wg sync.WaitGroup
	if len(small) > 0 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			stats, smallErr = m.enqueue(ctx, small)
		}()
	}
	var mu sync.Mutex
	largeStats := MessageStoreStats{}
	err := runMessageJobs(ctx, op, len(large), func(ctx context.Context, i int) error {
		w, err := m.acquireWriter(ctx)
		if err != nil {
			return err
		}
		defer m.releaseWriter(w)
		p := large[i]
		return m.writeWithFallback(ctx, w, []*messagePlan{p}, &largeStats, &mu, func() error {
			return m.writeLargeMessage(ctx, w, p, &largeStats, &mu)
		})
	})
	wg.Wait()
	stats.Add(largeStats)
	if err == nil {
		err = smallErr
	}
	return stats, err
}
