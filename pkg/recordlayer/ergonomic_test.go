package recordlayer

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"fdb.dev/internal/dst"
	"fdb.dev/internal/pb/demopb"
	"fdb.dev/internal/simfdb"
	"fdb.dev/pkg/fdbgo/fdb"
	"fdb.dev/pkg/fdbgo/fdb/subspace"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/dynamicpb"
)

func newErgonomicTestDB(seed uint64) *FDBDatabase {
	env := dst.NewSim(seed)
	env.Buggify = dst.DisabledBuggifier()
	return NewFDBDatabaseWithBackend(simfdb.New(env)).SetEnv(simEnv(env))
}

func testErgonomicMetaData(t *testing.T, opts ...MetaDataOption) *RecordMetaData {
	t.Helper()
	base := []MetaDataOption{
		WithRecordPrimaryKey("Order", Field("order_id")),
		WithRecordPrimaryKey("Customer", Field("customer_id")),
		WithRecordPrimaryKey("TypedRecord", Field("id")),
	}
	md, err := BuildMetaData(demopb.File_record_layer_demo_proto, append(base, opts...)...)
	if err != nil {
		t.Fatalf("BuildMetaData: %v", err)
	}
	return md
}

type failingCursor[T any] struct {
	items  []T
	pos    int
	failAt int
	err    error
	closed bool
}

func (c *failingCursor[T]) OnNext(_ context.Context) (RecordCursorResult[T], error) {
	if c.pos == c.failAt {
		return RecordCursorResult[T]{}, c.err
	}
	if c.pos >= len(c.items) {
		return NewResultNoNext[T](SourceExhausted, &EndContinuation{}), nil
	}
	v := c.items[c.pos]
	c.pos++
	return NewResultWithValue(v, NewBytesContinuation([]byte{byte(c.pos)})), nil
}

func (c *failingCursor[T]) Close() error   { c.closed = true; return nil }
func (c *failingCursor[T]) IsClosed() bool { return c.closed }

type spyMaintainerFactory struct {
	indexType string
	updates   atomic.Int64
}

func (f *spyMaintainerFactory) IndexTypes() []string              { return []string{f.indexType} }
func (f *spyMaintainerFactory) ValidateIndexOptions(*Index) error { return nil }
func (f *spyMaintainerFactory) ValidateChangedOptions(_, _ *Index, _ map[string]bool) error {
	return nil
}

func (f *spyMaintainerFactory) NewIndexMaintainer(state IndexMaintainerState) (IndexMaintainer, error) {
	return &spyMaintainer{
		IndexMaintainer: NewStandardIndexMaintainer(state),
		updates:         &f.updates,
	}, nil
}

type spyMaintainer struct {
	IndexMaintainer
	updates *atomic.Int64
}

func (m *spyMaintainer) Update(oldRec, newRec *FDBStoredRecord[proto.Message]) error {
	m.updates.Add(1)
	return m.IndexMaintainer.Update(oldRec, newRec)
}

func TestTransactAndRead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := newErgonomicTestDB(1)
	ss := subspace.FromBytes(tuple.Tuple{"ergonomic", "tx"}.Pack())
	md := testErgonomicMetaData(t)

	// Nil guards.
	if _, err := Transact[int](ctx, nil, func(*FDBRecordContext) (int, error) { return 1, nil }); err == nil {
		t.Fatal("Transact(nil db) succeeded, want error")
	}
	if _, err := Transact[int](ctx, db, nil); err == nil {
		t.Fatal("Transact(nil fn) succeeded, want error")
	}
	if _, err := Read[int](ctx, nil, func(*FDBRecordContext) (int, error) { return 1, nil }); err == nil {
		t.Fatal("Read(nil db) succeeded, want error")
	}
	if _, err := Read[int](ctx, db, nil); err == nil {
		t.Fatal("Read(nil fn) succeeded, want error")
	}

	// Transact success writes and returns typed value.
	savedID, err := Transact(ctx, db, func(rctx *FDBRecordContext) (int64, error) {
		store, err := CreateOrOpenStore(ctx, rctx, md, ss)
		if err != nil {
			return 0, err
		}
		_, err = store.SaveRecord(&demopb.Order{OrderId: proto.Int64(42), Price: proto.Int32(99)})
		return 42, err
	})
	if err != nil || savedID != 42 {
		t.Fatalf("Transact save = (%d, %v), want (42, nil)", savedID, err)
	}

	// Transact error rolls back and returns zero value.
	sentinel := errors.New("abort tx")
	gotErrVal, err := Transact(ctx, db, func(rctx *FDBRecordContext) (string, error) {
		store, err := OpenStore(ctx, rctx, md, ss)
		if err != nil {
			return "bad", err
		}
		if _, err := store.SaveRecord(&demopb.Order{OrderId: proto.Int64(43), Price: proto.Int32(10)}); err != nil {
			return "bad", err
		}
		return "should-not-return", sentinel
	})
	if !errors.Is(err, sentinel) || gotErrVal != "" {
		t.Fatalf("Transact error = (%q, %v), want (\"\", sentinel)", gotErrVal, err)
	}

	// Read observes committed state and not rolled-back state.
	price, err := Read(ctx, db, func(rctx *FDBRecordContext) (int32, error) {
		store, err := OpenStore(ctx, rctx, md, ss)
		if err != nil {
			return 0, err
		}
		rec, err := store.LoadRecord(tuple.Tuple{int64(42)})
		if err != nil || rec == nil {
			return 0, err
		}
		if absent, err := store.LoadRecord(tuple.Tuple{int64(43)}); err != nil || absent != nil {
			t.Fatalf("rolled-back record 43 = (%v, %v), want (nil, nil)", absent, err)
		}
		return rec.Record.(*demopb.Order).GetPrice(), nil
	})
	if err != nil || price != 99 {
		t.Fatalf("Read = (%d, %v), want (99, nil)", price, err)
	}

	// Read error propagation + zero return.
	if readVal, err := Read(ctx, db, func(*FDBRecordContext) (int64, error) { return 123, sentinel }); !errors.Is(err, sentinel) || readVal != 0 {
		t.Fatalf("Read error = (%d, %v), want (0, sentinel)", readVal, err)
	}

	// Explicit write inside Read returns ErrReadOnlyTransaction without panicking.
	if got, err := Read(ctx, db, func(rctx *FDBRecordContext) (int, error) {
		rctx.Transaction().Set(tuple.Tuple{"x"}, []byte("y"))
		return 77, nil
	}); !errors.Is(err, ErrReadOnlyTransaction) || got != 0 {
		t.Fatalf("Read write = (%d, %v), want (0, ErrReadOnlyTransaction)", got, err)
	}

	// Concurrent writes + callback error both preserved without panicking or racing.
	if got, err := Read(ctx, db, func(rctx *FDBRecordContext) (int, error) {
		var wg sync.WaitGroup
		for i := range 4 {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				rctx.Transaction().SetBytes([]byte{byte(i)}, []byte("v"))
				_ = rctx.Transaction().AddWriteConflictKey(tuple.Tuple{"c", i})
			}(i)
		}
		wg.Wait()
		return 88, sentinel
	}); !errors.Is(err, ErrReadOnlyTransaction) || !errors.Is(err, sentinel) || got != 0 {
		t.Fatalf("Read concurrent write + err = (%d, %v), want (0, ErrReadOnlyTransaction + sentinel)", got, err)
	}

	// Opening a store inside Read after a metadata version bump:
	// - with WithSkipPossiblyRebuild(), succeeds without writing;
	// - without WithSkipPossiblyRebuild(), returns ErrReadOnlyTransaction cleanly without panicking.
	mdV2 := testErgonomicMetaData(t,
		WithIndex("Order", NewIndex("Order$price", Field("price"))),
		WithMetaDataVersion(md.Version()+1),
	)
	gotPrice, err := Read(ctx, db, func(rctx *FDBRecordContext) (int32, error) {
		store, err := OpenStore(ctx, rctx, mdV2, ss, WithSkipPossiblyRebuild())
		if err != nil {
			return 0, err
		}
		rec, err := store.LoadRecord(tuple.Tuple{int64(42)})
		if err != nil || rec == nil {
			return 0, err
		}
		return rec.Record.(*demopb.Order).GetPrice(), nil
	})
	if err != nil || gotPrice != 99 {
		t.Fatalf("Read OpenStore WithSkipPossiblyRebuild = (%d, %v), want (99, nil)", gotPrice, err)
	}

	if got, err := Read(ctx, db, func(rctx *FDBRecordContext) (int32, error) {
		store, err := OpenStore(ctx, rctx, mdV2, ss)
		if err != nil {
			return 0, err
		}
		rec, err := store.LoadRecord(tuple.Tuple{int64(42)})
		if err != nil || rec == nil {
			return 0, err
		}
		return rec.Record.(*demopb.Order).GetPrice(), nil
	}); !errors.Is(err, ErrReadOnlyTransaction) || got != 0 {
		t.Fatalf("Read OpenStore after version bump = (%d, %v), want (0, ErrReadOnlyTransaction)", got, err)
	}
}

func TestCollectPage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	if _, err := CollectPage[int](ctx, nil, 2); err == nil {
		t.Fatal("CollectPage(nil) succeeded, want error")
	}

	// Bounded drain with continuation + resume across pages.
	c1 := FromList([]int{10, 20, 30, 40, 50})
	p1, err := CollectPage(ctx, c1, 2)
	if err != nil {
		t.Fatalf("CollectPage page 1: %v", err)
	}
	if !c1.IsClosed() {
		t.Fatal("c1 was not closed")
	}
	if len(p1.Items) != 2 || p1.Items[0] != 10 || p1.Items[1] != 20 || !p1.HasMore || p1.NoNextReason != ReturnLimitReached || len(p1.Continuation) == 0 {
		t.Fatalf("unexpected page 1: %+v", p1)
	}

	c2 := FromListWithContinuation([]int{10, 20, 30, 40, 50}, p1.Continuation)
	p2, err := CollectPage(ctx, c2, 10)
	if err != nil {
		t.Fatalf("CollectPage page 2: %v", err)
	}
	if !c2.IsClosed() {
		t.Fatal("c2 was not closed")
	}
	if len(p2.Items) != 3 || p2.Items[0] != 30 || p2.Items[2] != 50 || p2.HasMore || p2.NoNextReason != SourceExhausted || p2.Continuation != nil {
		t.Fatalf("unexpected page 2: %+v", p2)
	}

	// Unbounded drain (limit <= 0).
	cAll := FromList([]int{1, 2, 3})
	pAll, err := CollectPage(ctx, cAll, 0)
	if err != nil {
		t.Fatalf("CollectPage unbounded: %v", err)
	}
	if !cAll.IsClosed() || len(pAll.Items) != 3 || pAll.HasMore || pAll.NoNextReason != SourceExhausted || pAll.Continuation != nil {
		t.Fatalf("unexpected unbounded page: %+v", pAll)
	}

	// Exact-limit boundary: HasMore is true on the full page because CollectPage
	// does not look ahead; resuming yields an empty exhausted final page.
	pExact, err := CollectPage(ctx, FromList([]int{10, 20}), 2)
	if err != nil {
		t.Fatalf("CollectPage exact-limit: %v", err)
	}
	if len(pExact.Items) != 2 || !pExact.HasMore || pExact.NoNextReason != ReturnLimitReached || len(pExact.Continuation) == 0 {
		t.Fatalf("unexpected exact-limit page: %+v", pExact)
	}
	pAfterExact, err := CollectPage(ctx, FromListWithContinuation([]int{10, 20}, pExact.Continuation), 2)
	if err != nil {
		t.Fatalf("CollectPage after exact-limit: %v", err)
	}
	if len(pAfterExact.Items) != 0 || pAfterExact.HasMore || pAfterExact.NoNextReason != SourceExhausted || pAfterExact.Continuation != nil {
		t.Fatalf("unexpected post-exact-limit page: %+v", pAfterExact)
	}

	// Out-of-band limit stop captures reason and continuation.
	cOOB := newLimitedListCursor([]int{7, 8, 9}, 2, ScanLimitReached)
	pOOB, err := CollectPage(ctx, cOOB, 5)
	if err != nil {
		t.Fatalf("CollectPage OOB: %v", err)
	}
	if !cOOB.IsClosed() || len(pOOB.Items) != 2 || !pOOB.HasMore || pOOB.NoNextReason != ScanLimitReached || len(pOOB.Continuation) == 0 {
		t.Fatalf("unexpected OOB page: %+v", pOOB)
	}

	// Out-of-band stop with nil continuation still reports HasMore == true.
	cOOBNil := &oobNilContCursor[int]{items: []int{11}, reason: TimeLimitReached}
	pOOBNil, err := CollectPage(ctx, cOOBNil, 5)
	if err != nil {
		t.Fatalf("CollectPage OOB nil cont: %v", err)
	}
	if !cOOBNil.IsClosed() || len(pOOBNil.Items) != 1 || !pOOBNil.HasMore || pOOBNil.NoNextReason != TimeLimitReached || pOOBNil.Continuation != nil {
		t.Fatalf("unexpected OOB nil-cont page: %+v", pOOBNil)
	}

	// Error propagation closes cursor.
	boom := errors.New("cursor boom")
	cErr := &failingCursor[int]{items: []int{1, 2, 3}, failAt: 1, err: boom}
	if _, err := CollectPage(ctx, cErr, 5); !errors.Is(err, boom) || !cErr.IsClosed() {
		t.Fatalf("CollectPage error: err=%v closed=%v", err, cErr.IsClosed())
	}
}

func TestSeq(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Nil cursor yields error once.
	var nilErrs []error
	for _, err := range Seq[int](ctx, nil) {
		nilErrs = append(nilErrs, err)
	}
	if len(nilErrs) != 1 || nilErrs[0] == nil {
		t.Fatalf("Seq(nil) errors = %v, want 1 error", nilErrs)
	}

	// Full drain closes cursor.
	cFull := FromList([]int{1, 2, 3})
	var got []int
	for v, err := range Seq(ctx, cFull) {
		if err != nil {
			t.Fatalf("Seq full unexpected err: %v", err)
		}
		got = append(got, v)
	}
	if !cFull.IsClosed() || len(got) != 3 || got[0] != 1 || got[2] != 3 {
		t.Fatalf("Seq full got=%v closed=%v", got, cFull.IsClosed())
	}

	// Early break closes cursor.
	cBreak := FromList([]int{10, 20, 30})
	var partial []int
	for v, err := range Seq(ctx, cBreak) {
		if err != nil {
			t.Fatalf("Seq break unexpected err: %v", err)
		}
		partial = append(partial, v)
		break
	}
	if !cBreak.IsClosed() || len(partial) != 1 || partial[0] != 10 {
		t.Fatalf("Seq break partial=%v closed=%v", partial, cBreak.IsClosed())
	}

	// Error yields (zero, err) once and closes cursor.
	boom := errors.New("seq boom")
	cErr := &failingCursor[int]{items: []int{1, 2, 3}, failAt: 1, err: boom}
	var items []int
	var errs []error
	for v, err := range Seq(ctx, cErr) {
		if err != nil {
			errs = append(errs, err)
			if v != 0 {
				t.Fatalf("Seq error yielded non-zero item %d", v)
			}
			continue
		}
		items = append(items, v)
	}
	if !cErr.IsClosed() || len(items) != 1 || items[0] != 1 || len(errs) != 1 || !errors.Is(errs[0], boom) {
		t.Fatalf("Seq error items=%v errs=%v closed=%v", items, errs, cErr.IsClosed())
	}
}

func TestBuildMetaDataAndStoreOptions(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := newErgonomicTestDB(2)
	ss := subspace.FromBytes(tuple.Tuple{"ergonomic", "store_opts"}.Pack())

	if _, err := BuildMetaData(nil); err == nil {
		t.Fatal("BuildMetaData(nil) succeeded, want error")
	}
	if _, err := BuildMetaData(demopb.File_record_layer_demo_proto, WithRecordPrimaryKey("MissingType", Field("id"))); err == nil {
		t.Fatal("BuildMetaData(unknown type) succeeded, want error")
	}

	md := testErgonomicMetaData(t, WithIndex("Order", NewIndex("Order$price", Field("price"))), WithStoreRecordVersions(true), WithSplitLongRecords(true), WithMetaDataVersion(7))
	if md.Version() != 7 || !md.IsStoreRecordVersions() || !md.IsSplitLongRecords() || md.GetIndex("Order$price") == nil {
		t.Fatalf("unexpected BuildMetaData result: v=%d versions=%v split=%v idx=%v",
			md.Version(), md.IsStoreRecordVersions(), md.IsSplitLongRecords(), md.GetIndex("Order$price"))
	}

	serializer, err := NewTransformedRecordSerializerBuilder().SetCompressWhenSerializing(true).Build()
	if err != nil {
		t.Fatalf("serializer build: %v", err)
	}

	// OpenStore on non-existent store fails.
	if _, err := Transact(ctx, db, func(rctx *FDBRecordContext) (*FDBRecordStore, error) {
		return OpenStore(ctx, rctx, md, ss)
	}); err == nil {
		t.Fatal("OpenStore on missing store succeeded, want error")
	}

	// CreateOrOpenStore creates with options.
	_, err = Transact(ctx, db, func(rctx *FDBRecordContext) (struct{}, error) {
		store, err := CreateOrOpenStore(ctx, rctx, md, ss, WithSerializer(serializer), WithFormatVersion(14), WithIndexRebuildPolicy(AlwaysRebuildPolicy))
		if err != nil {
			return struct{}{}, err
		}
		_, err = store.SaveRecord(&demopb.Order{OrderId: proto.Int64(1), Price: proto.Int32(55)})
		return struct{}{}, err
	})
	if err != nil {
		t.Fatalf("CreateOrOpenStore: %v", err)
	}

	// ExistenceCheckErrorIfExists rejects existing store.
	if _, err := Transact(ctx, db, func(rctx *FDBRecordContext) (*FDBRecordStore, error) {
		return CreateOrOpenStore(ctx, rctx, md, ss, WithExistenceCheck(ExistenceCheckErrorIfExists))
	}); err == nil {
		t.Fatal("CreateOrOpenStore with ExistenceCheckErrorIfExists succeeded, want error")
	}

	// Upgrade metadata with WithSkipPossiblyRebuild leaves new index disabled/unrebuilt check skipped.
	mdV8 := testErgonomicMetaData(t, WithIndex("Order", NewIndex("Order$price", Field("price"))), WithIndex("Order", NewIndex("Order$qty", Field("quantity"))), WithStoreRecordVersions(true), WithSplitLongRecords(true), WithMetaDataVersion(8))
	versionChanged, err := Transact(ctx, db, func(rctx *FDBRecordContext) (bool, error) {
		store, err := OpenStore(ctx, rctx, mdV8, ss, WithSerializer(serializer), WithSkipPossiblyRebuild())
		if err != nil {
			return false, err
		}
		return store.IsVersionChanged(), nil
	})
	if err != nil || versionChanged {
		t.Fatalf("OpenStore WithSkipPossiblyRebuild = (%v, %v), want (false, nil)", versionChanged, err)
	}
}

func TestOpenTypedStore(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := newErgonomicTestDB(3)
	ss := subspace.FromBytes(tuple.Tuple{"ergonomic", "typed"}.Pack())
	md := testErgonomicMetaData(t)

	// CreateOrOpenTypedStore resolves *demopb.Order automatically.
	_, err := Transact(ctx, db, func(rctx *FDBRecordContext) (struct{}, error) {
		orders, err := CreateOrOpenTypedStore[*demopb.Order](ctx, rctx, md, ss)
		if err != nil {
			return struct{}{}, err
		}
		_, err = orders.SaveRecord(&demopb.Order{OrderId: proto.Int64(7), Price: proto.Int32(250)})
		return struct{}{}, err
	})
	if err != nil {
		t.Fatalf("CreateOrOpenTypedStore: %v", err)
	}

	// OpenTypedStore reads back as *demopb.Order.
	got, err := Read(ctx, db, func(rctx *FDBRecordContext) (*demopb.Order, error) {
		orders, err := OpenTypedStore[*demopb.Order](ctx, rctx, md, ss)
		if err != nil {
			return nil, err
		}
		rec, err := orders.LoadRecord(tuple.Tuple{int64(7)})
		if err != nil || rec == nil {
			return nil, err
		}
		return rec.Record, nil
	})
	if err != nil || got == nil || got.GetPrice() != 250 {
		t.Fatalf("OpenTypedStore LoadRecord = (%v, %v)", got, err)
	}

	// Unknown protobuf message (0 matches).
	if _, err := resolveRecordTypeForMessage[*demopb.Flower](md); err == nil || !strings.Contains(err.Error(), "no record type") {
		t.Fatalf("expected 0-match error for *demopb.Flower, got %v", err)
	}

	// Interface / dynamicpb type parameters fail clearly.
	if _, err := resolveRecordTypeForMessage[proto.Message](md); err == nil {
		t.Fatal("expected error for proto.Message interface")
	}
	if _, err := resolveRecordTypeForMessage[*dynamicpb.Message](md); err == nil {
		t.Fatal("expected error for *dynamicpb.Message")
	}

	// Ambiguous (>1) record types matching the same descriptor full name.
	orderRT := md.GetRecordType("Order")
	ambigMD := &RecordMetaData{
		recordTypes: map[string]*RecordType{
			"OrderA": {Name: "OrderA", Descriptor: orderRT.Descriptor},
			"OrderB": {Name: "OrderB", Descriptor: orderRT.Descriptor},
		},
	}
	if _, err := resolveRecordTypeForMessage[*demopb.Order](ambigMD); err == nil || !strings.Contains(err.Error(), "2 record types") {
		t.Fatalf("expected >1 match error, got %v", err)
	}
}

func TestWithMaintainers(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	db := newErgonomicTestDB(4)

	const localType = "ergonomic_local_only_v1"
	mdLocal := testErgonomicMetaData(t,
		WithIndex("Order", &Index{Name: "Order$local", Type: localType, RootExpression: Field("price")}),
	)

	// Without WithMaintainers, unregistered custom index type fails closed.
	ssNoOpt := subspace.FromBytes(tuple.Tuple{"ergonomic", "maint", "noopt"}.Pack())
	_, err := Transact(ctx, db, func(rctx *FDBRecordContext) (struct{}, error) {
		store, err := CreateOrOpenStore(ctx, rctx, mdLocal, ssNoOpt)
		if err != nil {
			return struct{}{}, err
		}
		_, err = store.SaveRecord(&demopb.Order{OrderId: proto.Int64(1), Price: proto.Int32(10)})
		return struct{}{}, err
	})
	var unknownErr *UnknownIndexTypeError
	if !errors.As(err, &unknownErr) {
		t.Fatalf("expected UnknownIndexTypeError without WithMaintainers, got %v", err)
	}

	// With WithMaintainers, instance-scoped factory handles the custom index without global registration.
	localFactory := &spyMaintainerFactory{indexType: localType}
	ssOpt := subspace.FromBytes(tuple.Tuple{"ergonomic", "maint", "opt"}.Pack())
	_, err = Transact(ctx, db, func(rctx *FDBRecordContext) (struct{}, error) {
		store, err := CreateOrOpenStore(ctx, rctx, mdLocal, ssOpt, WithMaintainers(localFactory))
		if err != nil {
			return struct{}{}, err
		}
		if _, err := store.SaveRecord(&demopb.Order{OrderId: proto.Int64(1), Price: proto.Int32(10)}); err != nil {
			return struct{}{}, err
		}
		reopened, err := store.AsBuilder().Open()
		if err != nil {
			return struct{}{}, err
		}
		_, err = reopened.SaveRecord(&demopb.Order{OrderId: proto.Int64(2), Price: proto.Int32(20)})
		return struct{}{}, err
	})
	if err != nil {
		t.Fatalf("SaveRecord with WithMaintainers: %v", err)
	}
	if localFactory.updates.Load() != 2 {
		t.Fatalf("localFactory updates = %d, want 2", localFactory.updates.Load())
	}

	// Instance-scoped factory takes precedence over globally registered factory.
	overrideFactory := &spyMaintainerFactory{indexType: seamValidatedIndexType}
	mdGlobal := testErgonomicMetaData(t,
		WithIndex("Order", &Index{Name: "Order$seam_override", Type: seamValidatedIndexType, RootExpression: Field("price"), Options: map[string]string{"mode": "a"}}),
	)
	ssOverride := subspace.FromBytes(tuple.Tuple{"ergonomic", "maint", "override"}.Pack())
	_, err = Transact(ctx, db, func(rctx *FDBRecordContext) (struct{}, error) {
		store, err := CreateOrOpenStore(ctx, rctx, mdGlobal, ssOverride, WithMaintainers(overrideFactory))
		if err != nil {
			return struct{}{}, err
		}
		_, err = store.SaveRecord(&demopb.Order{OrderId: proto.Int64(5), Price: proto.Int32(50)})
		return struct{}{}, err
	})
	if err != nil {
		t.Fatalf("SaveRecord with override WithMaintainers: %v", err)
	}
	if overrideFactory.updates.Load() != 1 {
		t.Fatalf("overrideFactory updates = %d, want 1", overrideFactory.updates.Load())
	}

	// Built-in index types are NOT overridden by WithMaintainers.
	builtinSpy := &spyMaintainerFactory{indexType: IndexTypeValue}
	mdBuiltin := testErgonomicMetaData(t, WithIndex("Order", NewIndex("Order$price_builtin", Field("price"))))
	ssBuiltin := subspace.FromBytes(tuple.Tuple{"ergonomic", "maint", "builtin"}.Pack())
	_, err = Transact(ctx, db, func(rctx *FDBRecordContext) (struct{}, error) {
		store, err := CreateOrOpenStore(ctx, rctx, mdBuiltin, ssBuiltin, WithMaintainers(builtinSpy))
		if err != nil {
			return struct{}{}, err
		}
		_, err = store.SaveRecord(&demopb.Order{OrderId: proto.Int64(9), Price: proto.Int32(90)})
		return struct{}{}, err
	})
	if err != nil {
		t.Fatalf("SaveRecord built-in index with WithMaintainers: %v", err)
	}
	if builtinSpy.updates.Load() != 0 {
		t.Fatalf("builtinSpy updates = %d, want 0 (built-in types must not be overridden)", builtinSpy.updates.Load())
	}

	// Typed-nil factory pointers are safely ignored.
	var typedNilFactory *spyMaintainerFactory
	if _, err := Transact(ctx, db, func(rctx *FDBRecordContext) (*FDBRecordStore, error) {
		return OpenStore(ctx, rctx, mdBuiltin, ssBuiltin, WithMaintainers(nil, typedNilFactory))
	}); err != nil {
		t.Fatalf("OpenStore with typed-nil factory: %v", err)
	}

	// SetMaintainerFactories replaces prior factories on StoreBuilder, and mutating
	// the builder after Open does not affect an already-open store.
	firstFactory := &spyMaintainerFactory{indexType: localType}
	secondFactory := &spyMaintainerFactory{indexType: localType}
	thirdFactory := &spyMaintainerFactory{indexType: localType}
	_, err = Transact(ctx, db, func(rctx *FDBRecordContext) (struct{}, error) {
		b := NewStoreBuilder().
			SetContext(rctx).
			SetMetaDataProvider(mdLocal).
			SetSubspace(ssOpt).
			SetMaintainerFactories(firstFactory).
			SetMaintainerFactories(secondFactory)
		store, err := b.Open()
		if err != nil {
			return struct{}{}, err
		}
		b.SetMaintainerFactories(thirdFactory)
		_, err = store.SaveRecord(&demopb.Order{OrderId: proto.Int64(3), Price: proto.Int32(30)})
		return struct{}{}, err
	})
	if err != nil {
		t.Fatalf("builder SetMaintainerFactories / post-Open mutation: %v", err)
	}
	if firstFactory.updates.Load() != 0 || secondFactory.updates.Load() != 1 || thirdFactory.updates.Load() != 0 {
		t.Fatalf("factory updates first=%d second=%d third=%d, want 0/1/0",
			firstFactory.updates.Load(), secondFactory.updates.Load(), thirdFactory.updates.Load())
	}

	// OnlineIndexer consults store.lookupIndexMaintainerFactory when a store template
	// carries instance-scoped maintainer factories.
	onlineIdempFactory := &idempotentSpyMaintainerFactory{spyMaintainerFactory: spyMaintainerFactory{indexType: localType}, idempotent: true}
	ssOnline := subspace.FromBytes(tuple.Tuple{"ergonomic", "maint", "online"}.Pack())
	_, err = Transact(ctx, db, func(rctx *FDBRecordContext) (struct{}, error) {
		store, err := CreateOrOpenStore(ctx, rctx, mdLocal, ssOnline, WithMaintainers(onlineIdempFactory), WithIndexRebuildPolicy(func(*Index, int64, bool) IndexState {
			return IndexStateDisabled
		}))
		if err != nil {
			return struct{}{}, err
		}
		_, err = store.SaveRecord(&demopb.Order{OrderId: proto.Int64(11), Price: proto.Int32(110)})
		return struct{}{}, err
	})
	if err != nil {
		t.Fatalf("seed store for online indexer: %v", err)
	}
	onlineTemplate := NewStoreBuilder().SetMaintainerFactories(onlineIdempFactory)
	oi, err := NewOnlineIndexerBuilder().
		SetDatabase(db).
		SetMetaData(mdLocal).
		SetSubspace(ssOnline).
		SetIndex(mdLocal.GetIndex("Order$local")).
		SetRecordStoreBuilder(onlineTemplate).
		Build()
	if err != nil {
		t.Fatalf("NewOnlineIndexerBuilder: %v", err)
	}
	if built, err := oi.BuildIndex(ctx); err != nil || built != 1 {
		t.Fatalf("OnlineIndexer.BuildIndex with instance-scoped factory = (%d, %v), want (1, nil)", built, err)
	}
	if onlineIdempFactory.idempotentCalls.Load() == 0 || onlineIdempFactory.updates.Load() != 1 {
		t.Fatalf("onlineIdempFactory idempotentCalls=%d updates=%d, want >0 and 1",
			onlineIdempFactory.idempotentCalls.Load(), onlineIdempFactory.updates.Load())
	}
}

type oobNilContCursor[T any] struct {
	items  []T
	pos    int
	reason NoNextReason
	closed bool
}

func (c *oobNilContCursor[T]) OnNext(_ context.Context) (RecordCursorResult[T], error) {
	if c.pos < len(c.items) {
		v := c.items[c.pos]
		c.pos++
		return NewResultWithValue(v, &StartContinuation{}), nil
	}
	return NewResultNoNext[T](c.reason, nil), nil
}

func (c *oobNilContCursor[T]) Close() error   { c.closed = true; return nil }
func (c *oobNilContCursor[T]) IsClosed() bool { return c.closed }

type idempotentSpyMaintainerFactory struct {
	spyMaintainerFactory
	idempotent      bool
	idempotentCalls atomic.Int64
}

func (f *idempotentSpyMaintainerFactory) IsIdempotent(*Index) bool {
	f.idempotentCalls.Add(1)
	return f.idempotent
}

type plainReadTxStub struct{ fdb.ReadTransaction }

type fullOptReadTxStub struct {
	fdb.ReadTransaction
	mappedCalled     bool
	mappedSkipCalled bool
	instantCalled    bool
}

func (s *fullOptReadTxStub) GetMappedRange(fdb.ExactRange, []byte, fdb.RangeOptions) fdb.MappedRangeResult {
	s.mappedCalled = true
	return nil
}

func (s *fullOptReadTxStub) GetMappedRangeWithSkip(fdb.ExactRange, []byte, fdb.RangeOptions, int32) fdb.MappedRangeResult {
	s.mappedSkipCalled = true
	return nil
}

func (s *fullOptReadTxStub) ReadVersionInstant() (time.Time, bool) {
	s.instantCalled = true
	return time.Unix(123, 0), true
}

func TestWrapReadOnlyTxOptionalInterfaces(t *testing.T) {
	t.Parallel()

	plainWrapped, _ := wrapReadOnlyTx(&plainReadTxStub{})
	if _, ok := plainWrapped.(fdb.MappedRangeReader); ok {
		t.Fatal("plain wrapper unexpectedly implements MappedRangeReader")
	}
	if _, ok := plainWrapped.(fdb.MappedRangeSkipReader); ok {
		t.Fatal("plain wrapper unexpectedly implements MappedRangeSkipReader")
	}
	if _, ok := plainWrapped.(fdb.ReadVersionInstantReporter); ok {
		t.Fatal("plain wrapper unexpectedly implements ReadVersionInstantReporter")
	}

	stub := &fullOptReadTxStub{}
	fullWrapped, _ := wrapReadOnlyTx(stub)
	mr, ok := fullWrapped.(fdb.MappedRangeReader)
	if !ok {
		t.Fatal("full wrapper missing MappedRangeReader")
	}
	mr.GetMappedRange(fdb.KeyRange{}, nil, fdb.RangeOptions{})

	mrs, ok := fullWrapped.(fdb.MappedRangeSkipReader)
	if !ok {
		t.Fatal("full wrapper missing MappedRangeSkipReader")
	}
	mrs.GetMappedRangeWithSkip(fdb.KeyRange{}, nil, fdb.RangeOptions{}, 1)

	rvi, ok := fullWrapped.(fdb.ReadVersionInstantReporter)
	if !ok {
		t.Fatal("full wrapper missing ReadVersionInstantReporter")
	}
	ts, okInstant := rvi.ReadVersionInstant()
	if !okInstant || !ts.Equal(time.Unix(123, 0)) {
		t.Fatalf("ReadVersionInstant = (%v, %v), want (123, true)", ts, okInstant)
	}
	if !stub.mappedCalled || !stub.mappedSkipCalled || !stub.instantCalled {
		t.Fatalf("expected all optional interfaces forwarded: mapped=%v skip=%v instant=%v",
			stub.mappedCalled, stub.mappedSkipCalled, stub.instantCalled)
	}
}
