package recordlayer

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"fdb.dev/pkg/fdbgo/fdb"
	"fdb.dev/pkg/fdbgo/fdb/subspace"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
	"google.golang.org/protobuf/proto"

	"fdb.dev/internal/pb/demopb"
	foundationdbtc "fdb.dev/pkg/testcontainers/foundationdb"
)

var benchDBOnce sync.Once

// ensureBenchDB initializes sharedDB if Ginkgo's SynchronizedBeforeSuite hasn't
// run (e.g., when running benchmarks standalone). Starts its own FDB testcontainer.
func ensureBenchDB(b *testing.B) {
	b.Helper()
	benchDBOnce.Do(func() {
		if sharedDB != nil {
			return
		}
		// FDB_BENCH_CLUSTER_FILE names an existing benchmark cluster; no
		// container is started. Unset, the benchmarks behave as before.
		if external := os.Getenv("FDB_BENCH_CLUSTER_FILE"); external != "" {
			fdb.MustAPIVersion(730)
			dbConn, err := fdb.OpenDatabase(external)
			if err != nil {
				b.Fatalf("failed to open FDB_BENCH_CLUSTER_FILE %q: %v", external, err)
			}
			sharedDB = NewFDBDatabase(dbConn)
			return
		}
		// Container startup is BOUNDED. An unbounded context here blocks
		// forever when Docker is slow — a pull, a busy host, an
		// oversubscribed daemon — and a benchmark that hangs reports
		// nothing at all: no failure, no timing, just a run that never
		// ends. A deadline converts that into a loud, attributable error.
		// Two minutes is the same budget every other container-starting
		// test in this repo uses.
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		container, err := foundationdbtc.Run(ctx, "",
			foundationdbtc.WithAPIVersion(730),
		)
		if err != nil {
			b.Fatalf("failed to start FDB container: %v", err)
		}
		clusterFile, err := container.ClusterFile(ctx)
		if err != nil {
			b.Fatalf("failed to get cluster file: %v", err)
		}
		tmpFile, err := os.CreateTemp("", "fdb_bench_*.txt")
		if err != nil {
			b.Fatalf("failed to create temp file: %v", err)
		}
		tmpFile.WriteString(clusterFile)
		tmpFile.Close()
		fdb.MustAPIVersion(730)
		dbConn, err := fdb.OpenDatabase(tmpFile.Name())
		if err != nil {
			b.Fatalf("failed to open FDB: %v", err)
		}
		sharedDB = NewFDBDatabase(dbConn)
	})
	if sharedDB == nil {
		b.Fatal("sharedDB initialization failed")
	}
}

// benchSubspace returns a unique subspace for the given benchmark, ensuring
// isolation across concurrent benchmarks. Uses b.Name() as the key prefix.
// This is separate from specSubspace() which relies on Ginkgo's CurrentSpecReport.
//
// The subspace is cleared on every call, outside any timer: Go runs a benchmark
// body more than once to size b.N, and each run must start from an empty store,
// so write benchmarks always insert fresh records. Call after ensureBenchDB.
func benchSubspace(b *testing.B) subspace.Subspace {
	b.Helper()
	ss := subspace.FromBytes(tuple.Tuple{b.Name()}.Pack())
	if _, err := sharedDB.Run(context.Background(), func(rtx *FDBRecordContext) (any, error) {
		rtx.Transaction().ClearRange(ss)
		return nil, nil
	}); err != nil {
		b.Fatalf("clear benchmark subspace: %v", err)
	}
	return ss
}

// verifyOrders checks, outside the timer, that Orders first..first+count-1
// exist (present) or do not, and that Order first+count does not exist when
// present, so a write benchmark wrote exactly the IDs it claims. It logs one
// FDB_BENCH_AUDIT line.
func verifyOrders(b *testing.B, md *RecordMetaData, ss subspace.Subspace, first, count int64, present bool) {
	b.Helper()
	b.StopTimer()
	ctx := context.Background()
	end := first + count
	if present {
		end++ // the next ID must be absent
	}
	const batch = 20
	for lo := first; lo < end; lo += batch {
		if _, err := sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
			store, err := NewStoreBuilder().SetContext(rtx).SetMetaDataProvider(md).SetSubspace(ss).Open()
			if err != nil {
				return nil, err
			}
			for id := lo; id < min(end, lo+batch); id++ {
				record, err := store.LoadRecord(tuple.Tuple{id})
				if err != nil {
					return nil, err
				}
				want := present && id < first+count
				if (record != nil) != want {
					return nil, fmt.Errorf("order %d exists=%v, want %v", id, record != nil, want)
				}
				if record != nil {
					if order, ok := record.Record.(*demopb.Order); !ok || order.GetOrderId() != id {
						return nil, fmt.Errorf("order %d: got %v", id, record.Record)
					}
				}
			}
			return nil, nil
		}); err != nil {
			b.Fatalf("verify orders: %v", err)
		}
	}
	b.Logf("FDB_BENCH_AUDIT {\"case\":%q,\"first_id\":%d,\"count\":%d,\"present\":%v,\"n\":%d,\"prefix_bytes\":%d}",
		b.Name(), first, count, present, b.N, len(ss.Bytes()))
}

// benchMetaData builds metadata with Order/Customer/TypedRecord primary keys.
func benchMetaData(b *testing.B) *RecordMetaData {
	b.Helper()
	builder := NewRecordMetaDataBuilder().SetRecords(demopb.File_record_layer_demo_proto)
	builder.GetRecordType("Order").SetPrimaryKey(Field("order_id"))
	builder.GetRecordType("Customer").SetPrimaryKey(Field("customer_id"))
	builder.GetRecordType("TypedRecord").SetPrimaryKey(Field("id"))
	md, err := builder.Build()
	if err != nil {
		b.Fatalf("failed to build metadata: %v", err)
	}
	return md
}

// benchMetaDataWithValueIndex builds metadata with a VALUE index on price.
func benchMetaDataWithValueIndex(b *testing.B) *RecordMetaData {
	b.Helper()
	builder := NewRecordMetaDataBuilder().SetRecords(demopb.File_record_layer_demo_proto)
	builder.GetRecordType("Order").SetPrimaryKey(Field("order_id"))
	builder.GetRecordType("Customer").SetPrimaryKey(Field("customer_id"))
	builder.GetRecordType("TypedRecord").SetPrimaryKey(Field("id"))
	builder.AddIndex("Order", NewIndex("price_idx", Field("price")))
	md, err := builder.Build()
	if err != nil {
		b.Fatalf("failed to build metadata: %v", err)
	}
	return md
}

// benchMetaDataWithCountKey builds metadata with ungrouped record counting enabled.
func benchMetaDataWithCountKey(b *testing.B) *RecordMetaData {
	b.Helper()
	builder := NewRecordMetaDataBuilder().SetRecords(demopb.File_record_layer_demo_proto)
	builder.GetRecordType("Order").SetPrimaryKey(Field("order_id"))
	builder.GetRecordType("Customer").SetPrimaryKey(Field("customer_id"))
	builder.GetRecordType("TypedRecord").SetPrimaryKey(Field("id"))
	builder.SetRecordCountKey(EmptyKey())
	md, err := builder.Build()
	if err != nil {
		b.Fatalf("failed to build metadata: %v", err)
	}
	return md
}

// benchMetaDataSplit builds metadata with split long records enabled.
func benchMetaDataSplit(b *testing.B) *RecordMetaData {
	b.Helper()
	builder := NewRecordMetaDataBuilder().
		SetRecords(demopb.File_record_layer_demo_proto).
		SetSplitLongRecords(true)
	builder.GetRecordType("Order").SetPrimaryKey(Field("order_id"))
	builder.GetRecordType("Customer").SetPrimaryKey(Field("customer_id"))
	builder.GetRecordType("TypedRecord").SetPrimaryKey(Field("id"))
	md, err := builder.Build()
	if err != nil {
		b.Fatalf("failed to build metadata: %v", err)
	}
	return md
}

// benchOrder creates a simple Order record for benchmarking.
func benchOrder(id int64, price int32) *demopb.Order {
	return &demopb.Order{
		OrderId: proto.Int64(id),
		Price:   proto.Int32(price),
		Flower: &demopb.Flower{
			Type:  proto.String("Rose"),
			Color: demopb.Color_RED.Enum(),
		},
	}
}

// BenchmarkSaveRecord measures the cost of saving a single Order record in a
// fresh store, including transaction commit.
func BenchmarkSaveRecord(b *testing.B) {
	ensureBenchDB(b)

	md := benchMetaData(b)
	ss := benchSubspace(b)
	ctx := context.Background()

	// Pre-create the store.
	_, err := sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
		_, err := NewStoreBuilder().
			SetContext(rtx).
			SetMetaDataProvider(md).
			SetSubspace(ss).
			CreateOrOpen()
		return nil, err
	})
	if err != nil {
		b.Fatalf("setup: %v", err)
	}

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, err := sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
			store, err := NewStoreBuilder().
				SetContext(rtx).
				SetMetaDataProvider(md).
				SetSubspace(ss).
				Open()
			if err != nil {
				return nil, err
			}
			return store.SaveRecord(benchOrder(int64(i), 100))
		})
		if err != nil {
			b.Fatalf("iteration %d: %v", i, err)
		}
	}
	verifyOrders(b, md, ss, 0, int64(b.N), true)
}

// BenchmarkSaveRecordBuild measures SaveRecord with Build() instead of Open().
// Build() skips the store state read — state is lazy-loaded on first index
// operation. This matches Java's build() + preloadRecordStoreStateAsync().
func BenchmarkSaveRecordBuild(b *testing.B) {
	ensureBenchDB(b)

	md := benchMetaData(b)
	ss := benchSubspace(b)
	ctx := context.Background()

	// Pre-create the store.
	_, err := sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
		_, err := NewStoreBuilder().
			SetContext(rtx).
			SetMetaDataProvider(md).
			SetSubspace(ss).
			CreateOrOpen()
		return nil, err
	})
	if err != nil {
		b.Fatalf("setup: %v", err)
	}

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, err := sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
			store, err := NewStoreBuilder().
				SetContext(rtx).
				SetMetaDataProvider(md).
				SetSubspace(ss).
				SetAssumeAllIndexesReadable(true).
				Build()
			if err != nil {
				return nil, err
			}
			return store.SaveRecord(benchOrder(int64(i), 100))
		})
		if err != nil {
			b.Fatalf("iteration %d: %v", i, err)
		}
	}
	verifyOrders(b, md, ss, 0, int64(b.N), true)
}

// BenchmarkLoadRecord measures the cost of loading a previously saved Order by
// primary key, including transaction overhead.
func BenchmarkLoadRecord(b *testing.B) {
	ensureBenchDB(b)

	md := benchMetaData(b)
	ss := benchSubspace(b)
	ctx := context.Background()

	// Pre-create the store and save a record to load.
	_, err := sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
		store, err := NewStoreBuilder().
			SetContext(rtx).
			SetMetaDataProvider(md).
			SetSubspace(ss).
			CreateOrOpen()
		if err != nil {
			return nil, err
		}
		return store.SaveRecord(benchOrder(1, 100))
	})
	if err != nil {
		b.Fatalf("setup: %v", err)
	}

	pk := tuple.Tuple{int64(1)}

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, err := sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
			store, err := NewStoreBuilder().
				SetContext(rtx).
				SetMetaDataProvider(md).
				SetSubspace(ss).
				Open()
			if err != nil {
				return nil, err
			}
			return store.LoadRecord(pk)
		})
		if err != nil {
			b.Fatalf("iteration %d: %v", i, err)
		}
	}
}

// BenchmarkLoadRecordBuild measures LoadRecord with Build() instead of Open().
// Build() skips the store state read — no lazy load needed for reads.
func BenchmarkLoadRecordBuild(b *testing.B) {
	ensureBenchDB(b)

	md := benchMetaData(b)
	ss := benchSubspace(b)
	ctx := context.Background()

	// Pre-create the store and save a record to load.
	_, err := sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
		store, err := NewStoreBuilder().
			SetContext(rtx).
			SetMetaDataProvider(md).
			SetSubspace(ss).
			CreateOrOpen()
		if err != nil {
			return nil, err
		}
		return store.SaveRecord(benchOrder(1, 100))
	})
	if err != nil {
		b.Fatalf("setup: %v", err)
	}

	pk := tuple.Tuple{int64(1)}

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, err := sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
			store, err := NewStoreBuilder().
				SetContext(rtx).
				SetMetaDataProvider(md).
				SetSubspace(ss).
				SetAssumeAllIndexesReadable(true).
				Build()
			if err != nil {
				return nil, err
			}
			return store.LoadRecord(pk)
		})
		if err != nil {
			b.Fatalf("iteration %d: %v", i, err)
		}
	}
}

// BenchmarkScanRecords measures scanning 100 records with a forward scan,
// including cursor iteration and deserialization.
func BenchmarkScanRecords(b *testing.B) {
	benchScanRecords(b, benchMetaData(b))
}

// BenchmarkScanRecordsSplitVersioned scans the SQL default layout: split long
// records with inline versions, two key-values per record.
func BenchmarkScanRecordsSplitVersioned(b *testing.B) {
	builder := NewRecordMetaDataBuilder().SetRecords(demopb.File_record_layer_demo_proto).
		SetSplitLongRecords(true).SetStoreRecordVersions(true)
	builder.GetRecordType("Order").SetPrimaryKey(Field("order_id"))
	builder.GetRecordType("Customer").SetPrimaryKey(Field("customer_id"))
	builder.GetRecordType("TypedRecord").SetPrimaryKey(Field("id"))
	md, err := builder.Build()
	if err != nil {
		b.Fatalf("failed to build metadata: %v", err)
	}
	benchScanRecords(b, md)
}

func benchScanRecords(b *testing.B, md *RecordMetaData) {
	ensureBenchDB(b)

	ss := benchSubspace(b)
	ctx := context.Background()

	// Pre-populate 100 records.
	_, err := sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
		store, err := NewStoreBuilder().
			SetContext(rtx).
			SetMetaDataProvider(md).
			SetSubspace(ss).
			CreateOrOpen()
		if err != nil {
			return nil, err
		}
		for i := int64(1); i <= 100; i++ {
			if _, err := store.SaveRecord(benchOrder(i, int32(i*10))); err != nil {
				return nil, err
			}
		}
		return nil, nil
	})
	if err != nil {
		b.Fatalf("setup: %v", err)
	}

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, err := sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
			store, err := NewStoreBuilder().
				SetContext(rtx).
				SetMetaDataProvider(md).
				SetSubspace(ss).
				Open()
			if err != nil {
				return nil, err
			}
			records, err := AsList(ctx, store.ScanRecords(nil, ForwardScan()))
			if err != nil {
				return nil, err
			}
			if len(records) != 100 {
				return nil, fmt.Errorf("expected 100 records, got %d", len(records))
			}
			return nil, nil
		})
		if err != nil {
			b.Fatalf("iteration %d: %v", i, err)
		}
	}
}

// BenchmarkSaveRecordWithIndex measures saving an Order with a VALUE index on
// the price field.
func BenchmarkSaveRecordWithIndex(b *testing.B) {
	ensureBenchDB(b)

	priceIndex := NewIndex("bench_price", Field("price"))
	builder := NewRecordMetaDataBuilder().SetRecords(demopb.File_record_layer_demo_proto)
	builder.GetRecordType("Order").SetPrimaryKey(Field("order_id"))
	builder.GetRecordType("Customer").SetPrimaryKey(Field("customer_id"))
	builder.GetRecordType("TypedRecord").SetPrimaryKey(Field("id"))
	builder.AddIndex("Order", priceIndex)
	md, err := builder.Build()
	if err != nil {
		b.Fatalf("metadata: %v", err)
	}

	ss := benchSubspace(b)
	ctx := context.Background()

	// Pre-create the store.
	_, err = sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
		_, err := NewStoreBuilder().
			SetContext(rtx).
			SetMetaDataProvider(md).
			SetSubspace(ss).
			CreateOrOpen()
		return nil, err
	})
	if err != nil {
		b.Fatalf("setup: %v", err)
	}

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, err := sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
			store, err := NewStoreBuilder().
				SetContext(rtx).
				SetMetaDataProvider(md).
				SetSubspace(ss).
				Open()
			if err != nil {
				return nil, err
			}
			return store.SaveRecord(benchOrder(int64(i), int32(i*10)))
		})
		if err != nil {
			b.Fatalf("iteration %d: %v", i, err)
		}
	}
	verifyOrders(b, md, ss, 0, int64(b.N), true)
}

// BenchmarkScanIndex measures scanning all entries from a VALUE index.
func BenchmarkScanIndex(b *testing.B) {
	ensureBenchDB(b)

	priceIndex := NewIndex("bench_price_scan", Field("price"))
	builder := NewRecordMetaDataBuilder().SetRecords(demopb.File_record_layer_demo_proto)
	builder.GetRecordType("Order").SetPrimaryKey(Field("order_id"))
	builder.GetRecordType("Customer").SetPrimaryKey(Field("customer_id"))
	builder.GetRecordType("TypedRecord").SetPrimaryKey(Field("id"))
	builder.AddIndex("Order", priceIndex)
	md, err := builder.Build()
	if err != nil {
		b.Fatalf("metadata: %v", err)
	}

	ss := benchSubspace(b)
	ctx := context.Background()

	// Pre-populate 100 records with the index.
	_, err = sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
		store, err := NewStoreBuilder().
			SetContext(rtx).
			SetMetaDataProvider(md).
			SetSubspace(ss).
			CreateOrOpen()
		if err != nil {
			return nil, err
		}
		for i := int64(1); i <= 100; i++ {
			if _, err := store.SaveRecord(benchOrder(i, int32(i*10))); err != nil {
				return nil, err
			}
		}
		return nil, nil
	})
	if err != nil {
		b.Fatalf("setup: %v", err)
	}

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, err := sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
			store, err := NewStoreBuilder().
				SetContext(rtx).
				SetMetaDataProvider(md).
				SetSubspace(ss).
				Open()
			if err != nil {
				return nil, err
			}
			entries, err := AsList(ctx, store.ScanIndex(priceIndex, TupleRangeAll, nil, ForwardScan()))
			if err != nil {
				return nil, err
			}
			if len(entries) != 100 {
				return nil, fmt.Errorf("expected 100 index entries, got %d", len(entries))
			}
			return nil, nil
		})
		if err != nil {
			b.Fatalf("iteration %d: %v", i, err)
		}
	}
}

// BenchmarkScanIndexRecords compares ordered serial fetching with the production
// pipeline over the same committed records and index range.
func BenchmarkScanIndexRecords(b *testing.B) {
	ensureBenchDB(b)
	ctx := context.Background()
	md := benchMetaDataWithValueIndex(b)
	ks := benchSubspace(b)
	const count = 1000
	_, err := sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
		rtx.Transaction().ClearRange(ks)
		store, err := NewStoreBuilder().SetContext(rtx).SetMetaDataProvider(md).SetSubspace(ks).CreateOrOpen()
		if err != nil {
			return nil, err
		}
		for i := range count {
			if _, err := store.SaveRecord(&demopb.Order{OrderId: proto.Int64(int64(i)), Price: proto.Int32(int32(i))}); err != nil {
				return nil, err
			}
		}
		return nil, nil
	})
	if err != nil {
		b.Fatal(err)
	}
	for _, pipeline := range []bool{false, true} {
		name := "serial"
		if pipeline {
			name = "pipelined"
		}
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for range b.N {
				_, err := sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
					store, err := NewStoreBuilder().SetContext(rtx).SetMetaDataProvider(md).SetSubspace(ks).Open()
					if err != nil {
						return nil, err
					}
					var cursor RecordCursor[*FDBIndexedRecord]
					if pipeline {
						cursor = store.ScanIndexRecords("price_idx", TupleRangeAll, nil, ForwardScan())
					} else {
						cursor = MapErrCursor(store.ScanIndex(md.GetIndex("price_idx"), TupleRangeAll, nil, ForwardScan()), func(entry *IndexEntry) (*FDBIndexedRecord, error) {
							record, err := store.LoadRecord(entry.PrimaryKey())
							return &FDBIndexedRecord{IndexEntry: entry, Record: record}, err
						})
					}
					defer cursor.Close()
					seen := 0
					for {
						row, err := cursor.OnNext(ctx)
						if err != nil {
							return nil, err
						}
						if !row.HasNext() {
							break
						}
						if row.GetValue().Record == nil || row.GetValue().Record.PrimaryKey[0] != int64(seen) {
							return nil, fmt.Errorf("unexpected record at position %d", seen)
						}
						seen++
					}
					if seen != count {
						return nil, fmt.Errorf("fetched %d records, want %d", seen, count)
					}
					return nil, nil
				})
				if err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}

const (
	benchMultiPriceIndex = "bench_multi_price"
	benchMultiCountIndex = "bench_multi_count"
	benchMultiSumIndex   = "bench_multi_sum"
	benchMultiPrices     = 100
)

func benchMultiIndexMetadata(tb testing.TB) *RecordMetaData {
	tb.Helper()
	builder := NewRecordMetaDataBuilder().SetRecords(demopb.File_record_layer_demo_proto)
	builder.GetRecordType("Order").SetPrimaryKey(Field("order_id"))
	builder.GetRecordType("Customer").SetPrimaryKey(Field("customer_id"))
	builder.GetRecordType("TypedRecord").SetPrimaryKey(Field("id"))
	builder.AddIndex("Order", NewIndex(benchMultiPriceIndex, Field("price")))
	builder.AddIndex("Order", NewCountIndex(benchMultiCountIndex, GroupAll(Field("price"))))
	builder.AddIndex("Order", NewSumIndex(benchMultiSumIndex, GroupBy(Field("price"), Field("price"))))
	md, err := builder.Build()
	if err != nil {
		tb.Fatalf("metadata: %v", err)
	}
	return md
}

func TestBenchmarkMultiIndexMetadata(t *testing.T) {
	t.Parallel()
	md := benchMultiIndexMetadata(t)
	indexes := md.GetIndexesForRecordType("Order")
	if len(indexes) != 3 {
		t.Fatalf("Order has %d indexes; want VALUE, COUNT, SUM", len(indexes))
	}
	for _, want := range []struct {
		name, typ         string
		grouping, grouped int
	}{
		{benchMultiPriceIndex, IndexTypeValue, 0, 0},
		{benchMultiCountIndex, IndexTypeCount, 1, 0},
		{benchMultiSumIndex, IndexTypeSum, 1, 1},
	} {
		idx := md.GetIndex(want.name)
		if idx == nil || !slices.Contains(indexes, idx) || idx.Type != want.typ {
			t.Fatalf("Order index %q = %+v; want type %s", want.name, idx, want.typ)
		}
		fields := []string{"price"}
		if want.typ == IndexTypeSum {
			fields = append(fields, "price") // grouping key, then SUM operand
		}
		if got := idx.RootExpression.FieldNames(); !slices.Equal(got, fields) {
			t.Fatalf("%s fields = %v; want %v", want.name, got, fields)
		}
		grouping, ok := idx.RootExpression.(*GroupingKeyExpression)
		if ok != (want.typ != IndexTypeValue) || ok &&
			(grouping.GetGroupingCount() != want.grouping || grouping.GetGroupedCount() != want.grouped) {
			t.Fatalf("%s key = %v; want grouping=%d grouped=%d", want.name, idx.RootExpression, want.grouping, want.grouped)
		}
	}
}

// BenchmarkSaveRecordWithMultipleIndexes measures saving an Order with a price
// VALUE index, a COUNT per price, and a SUM of prices per price bucket.
func BenchmarkSaveRecordWithMultipleIndexes(b *testing.B) {
	ensureBenchDB(b)

	md := benchMultiIndexMetadata(b)
	ss := benchSubspace(b)
	ctx := context.Background()

	// Pre-create the store.
	_, err := sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
		_, err := NewStoreBuilder().
			SetContext(rtx).
			SetMetaDataProvider(md).
			SetSubspace(ss).
			CreateOrOpen()
		return nil, err
	})
	if err != nil {
		b.Fatalf("setup: %v", err)
	}

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, err := sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
			store, err := NewStoreBuilder().
				SetContext(rtx).
				SetMetaDataProvider(md).
				SetSubspace(ss).
				Open()
			if err != nil {
				return nil, err
			}
			return store.SaveRecord(benchMultiOrder(i))
		})
		if err != nil {
			b.Fatalf("iteration %d: %v", i, err)
		}
	}
	verifyOrders(b, md, ss, 0, int64(b.N), true) // stops the timer
	if err := verifyBenchMultiIndexes(ctx, md, ss, int64(b.N)); err != nil {
		b.Fatalf("verify indexes: %v", err)
	}
}

// benchMultiOrder is the i-th record of the multiple-index benchmark. Prices
// start at one so even the single-iteration calibration writes a nonzero SUM.
func benchMultiOrder(i int) *demopb.Order {
	return benchOrder(int64(i), int32(i%benchMultiPrices+1))
}

// benchMultiEntry is one expected or observed index entry.
type benchMultiEntry struct {
	index string
	key   tuple.Tuple
	value tuple.Tuple
}

// benchMultiExpectedEntries lists the exact entries after n saves (order IDs
// 0..n-1, price id%100+1) for prices 1 and 2: price 1 always, price 2 once
// n >= 2, so both a first and a second bucket are pinned. Price p holds
// 1+(n-p)/100 orders, so COUNT is that and SUM is p times it. The VALUE probe is
// the full key (p, p-1) of the first order in the bucket.
func benchMultiExpectedEntries(n int64) []benchMultiEntry {
	var want []benchMultiEntry
	for price := int64(1); price <= min(n, 2); price++ {
		count := 1 + (n-price)/benchMultiPrices
		want = append(want,
			benchMultiEntry{benchMultiPriceIndex, tuple.Tuple{price, price - 1}, nil},
			benchMultiEntry{benchMultiCountIndex, tuple.Tuple{price}, tuple.Tuple{count}},
			benchMultiEntry{benchMultiSumIndex, tuple.Tuple{price}, tuple.Tuple{price * count}},
		)
	}
	return want
}

// checkBenchMultiEntries requires got to be exactly the expected entries for n
// saves, in order, so a missing bucket, a wrong value or an extra entry fails.
func checkBenchMultiEntries(n int64, got []benchMultiEntry) error {
	want := benchMultiExpectedEntries(n)
	for i := 0; i < max(len(got), len(want)); i++ {
		switch {
		case i >= len(got):
			return fmt.Errorf("n=%d: missing %s %v => %v", n, want[i].index, want[i].key, want[i].value)
		case i >= len(want):
			return fmt.Errorf("n=%d: unexpected %s %v => %v", n, got[i].index, got[i].key, got[i].value)
		case got[i].index != want[i].index || !slices.Equal(got[i].key, want[i].key) || !slices.Equal(got[i].value, want[i].value):
			return fmt.Errorf("n=%d: got %s %v => %v; want %s %v => %v", n,
				got[i].index, got[i].key, got[i].value, want[i].index, want[i].key, want[i].value)
		}
	}
	return nil
}

// verifyBenchMultiIndexes point-reads the expected entries in one transaction
// after the timer stops. Each read is capped at two rows, so an unexpected
// extra entry under a probed key is observed and fails the check.
func verifyBenchMultiIndexes(ctx context.Context, md *RecordMetaData, ss subspace.Subspace, n int64) error {
	props := ForwardScan()
	props.ExecuteProperties.ReturnedRowLimit = 2
	_, err := sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
		store, err := NewStoreBuilder().SetContext(rtx).SetMetaDataProvider(md).SetSubspace(ss).Open()
		if err != nil {
			return nil, err
		}
		var got []benchMultiEntry
		for _, probe := range benchMultiExpectedEntries(n) {
			entries, err := AsList(ctx, store.ScanIndex(md.GetIndex(probe.index), TupleRangeAllOf(probe.key), nil, props))
			if err != nil {
				return nil, fmt.Errorf("%s %v: %w", probe.index, probe.key, err)
			}
			for _, e := range entries {
				got = append(got, benchMultiEntry{probe.index, e.Key, e.Value})
			}
		}
		return nil, checkBenchMultiEntries(n, got)
	})
	return err
}

func TestBenchmarkMultiIndexExpectedEntries(t *testing.T) {
	t.Parallel()
	// Written out by hand from the workload (order id i has price i%100+1), not
	// from benchMultiExpectedEntries. Rows: price 1 count/sum, price 2 count/sum.
	for _, tc := range []struct {
		n                          int64
		count1, sum1, count2, sum2 int64 // count2 == 0: no price-2 bucket yet
	}{
		{1, 1, 1, 0, 0},
		{2, 1, 1, 1, 2},
		{100, 1, 1, 1, 2},
		{101, 2, 2, 1, 2}, // order 100 joins price 1
		{102, 2, 2, 2, 4}, // order 101 joins price 2
		{203, 3, 3, 3, 6}, // orders 0,100,200 and 1,101,201
	} {
		want := []benchMultiEntry{
			{benchMultiPriceIndex, tuple.Tuple{int64(1), int64(0)}, nil},
			{benchMultiCountIndex, tuple.Tuple{int64(1)}, tuple.Tuple{tc.count1}},
			{benchMultiSumIndex, tuple.Tuple{int64(1)}, tuple.Tuple{tc.sum1}},
		}
		if tc.count2 != 0 {
			want = append(want,
				benchMultiEntry{benchMultiPriceIndex, tuple.Tuple{int64(2), int64(1)}, nil},
				benchMultiEntry{benchMultiCountIndex, tuple.Tuple{int64(2)}, tuple.Tuple{tc.count2}},
				benchMultiEntry{benchMultiSumIndex, tuple.Tuple{int64(2)}, tuple.Tuple{tc.sum2}},
			)
		}
		got := benchMultiExpectedEntries(tc.n)
		if len(got) != len(want) {
			t.Fatalf("n=%d: %d entries %v; want %d %v", tc.n, len(got), got, len(want), want)
		}
		if err := checkBenchMultiEntries(tc.n, want); err != nil {
			t.Errorf("hand-written entries rejected: %v", err)
		}
		if tc.sum1 == 0 {
			t.Errorf("n=%d: price-1 SUM must be nonzero", tc.n)
		}
	}
}

// A fixture that keeps only one price bucket must fail the check once a second
// bucket exists, and a lost bucket must not be masked by the surviving one.
func TestBenchmarkMultiIndexReadbackRejectsOneBucket(t *testing.T) {
	t.Parallel()
	for _, n := range []int64{2, 101, 203} {
		full := benchMultiExpectedEntries(n)
		if err := checkBenchMultiEntries(n, full); err != nil {
			t.Fatalf("n=%d: complete entries rejected: %v", n, err)
		}
		if err := checkBenchMultiEntries(n, full[:3]); err == nil { // price 1 only
			t.Errorf("n=%d: price-1-only entries accepted", n)
		}
		if err := checkBenchMultiEntries(n, full[3:]); err == nil { // price 2 only
			t.Errorf("n=%d: price-2-only entries accepted", n)
		}
		noSum := append(slices.Clone(full[:2]), full[3:]...) // price-1 SUM lost
		if err := checkBenchMultiEntries(n, noSum); err == nil {
			t.Errorf("n=%d: missing price-1 SUM accepted", n)
		}
	}
	if err := checkBenchMultiEntries(1, benchMultiExpectedEntries(1)); err != nil {
		t.Errorf("n=1: %v", err)
	}
	if err := checkBenchMultiEntries(1, nil); err == nil {
		t.Error("n=1: empty readback accepted")
	}
}

// BenchmarkGetRecordCount measures reading the atomic record count.
func BenchmarkGetRecordCount(b *testing.B) {
	ensureBenchDB(b)

	md := benchMetaDataWithCountKey(b)
	ss := benchSubspace(b)
	ctx := context.Background()

	// Pre-create store and save some records so the count is non-zero.
	_, err := sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
		store, err := NewStoreBuilder().
			SetContext(rtx).
			SetMetaDataProvider(md).
			SetSubspace(ss).
			CreateOrOpen()
		if err != nil {
			return nil, err
		}
		for i := int64(1); i <= 50; i++ {
			if _, err := store.SaveRecord(benchOrder(i, 100)); err != nil {
				return nil, err
			}
		}
		return nil, nil
	})
	if err != nil {
		b.Fatalf("setup: %v", err)
	}

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, err := sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
			store, err := NewStoreBuilder().
				SetContext(rtx).
				SetMetaDataProvider(md).
				SetSubspace(ss).
				Open()
			if err != nil {
				return nil, err
			}
			count, err := store.GetRecordCount()
			if err != nil {
				return nil, err
			}
			if count != 50 {
				return nil, fmt.Errorf("expected count 50, got %d", count)
			}
			return nil, nil
		})
		if err != nil {
			b.Fatalf("iteration %d: %v", i, err)
		}
	}
}

// BenchmarkSaveLargeRecord measures saving a ~50KB record (below the 100KB split
// threshold), stressing serialization and FDB value write.
func BenchmarkSaveLargeRecord(b *testing.B) {
	ensureBenchDB(b)

	md := benchMetaData(b)
	ss := benchSubspace(b)
	ctx := context.Background()

	// Pre-create the store.
	_, err := sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
		_, err := NewStoreBuilder().
			SetContext(rtx).
			SetMetaDataProvider(md).
			SetSubspace(ss).
			CreateOrOpen()
		return nil, err
	})
	if err != nil {
		b.Fatalf("setup: %v", err)
	}

	// Build a 50KB payload once and reuse it.
	padding := strings.Repeat("X", 50_000)

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, err := sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
			store, err := NewStoreBuilder().
				SetContext(rtx).
				SetMetaDataProvider(md).
				SetSubspace(ss).
				Open()
			if err != nil {
				return nil, err
			}
			order := &demopb.Order{
				OrderId: proto.Int64(int64(i)),
				Price:   proto.Int32(42),
				Flower:  &demopb.Flower{Type: proto.String(padding), Color: demopb.Color_RED.Enum()},
			}
			return store.SaveRecord(order)
		})
		if err != nil {
			b.Fatalf("iteration %d: %v", i, err)
		}
	}
	verifyOrders(b, md, ss, 0, int64(b.N), true)
}

// BenchmarkSaveSplitRecord measures saving a ~250KB record that triggers the
// split record path (3 x 100KB chunks). Includes serialize, split into 3
// chunks, and commit.
func BenchmarkSaveSplitRecord(b *testing.B) {
	ensureBenchDB(b)

	md := benchMetaDataSplit(b)
	ss := benchSubspace(b)
	ctx := context.Background()

	// Pre-create the store.
	_, err := sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
		_, err := NewStoreBuilder().
			SetContext(rtx).
			SetMetaDataProvider(md).
			SetSubspace(ss).
			CreateOrOpen()
		return nil, err
	})
	if err != nil {
		b.Fatalf("setup: %v", err)
	}

	// Build a 250KB payload once and reuse it.
	padding := strings.Repeat("X", 250_000)

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, err := sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
			store, err := NewStoreBuilder().
				SetContext(rtx).
				SetMetaDataProvider(md).
				SetSubspace(ss).
				Open()
			if err != nil {
				return nil, err
			}
			order := &demopb.Order{
				OrderId: proto.Int64(int64(i)),
				Price:   proto.Int32(42),
				Flower:  &demopb.Flower{Type: proto.String(padding), Color: demopb.Color_RED.Enum()},
			}
			return store.SaveRecord(order)
		})
		if err != nil {
			b.Fatalf("split-save %d: %v", i, err)
		}
	}
	verifyOrders(b, md, ss, 0, int64(b.N), true)
}

// BenchmarkStoreOpen measures the cost of opening an existing store in a new
// transaction. This is the hot path for every request in a typical application.
func BenchmarkStoreOpen(b *testing.B) {
	ensureBenchDB(b)

	md := benchMetaData(b)
	ss := benchSubspace(b)
	ctx := context.Background()

	_, err := sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
		_, err := NewStoreBuilder().
			SetContext(rtx).SetMetaDataProvider(md).SetSubspace(ss).CreateOrOpen()
		return nil, err
	})
	if err != nil {
		b.Fatalf("setup: %v", err)
	}

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, err := sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
			return NewStoreBuilder().
				SetContext(rtx).SetMetaDataProvider(md).SetSubspace(ss).Open()
		})
		if err != nil {
			b.Fatalf("open %d: %v", i, err)
		}
	}
}

// BenchmarkStoreOpenCached measures store open with state caching enabled.
func BenchmarkStoreOpenCached(b *testing.B) {
	ensureBenchDB(b)

	builder := NewRecordMetaDataBuilder().SetRecords(demopb.File_record_layer_demo_proto)
	builder.GetRecordType("Order").SetPrimaryKey(Field("order_id"))
	builder.GetRecordType("Customer").SetPrimaryKey(Field("customer_id"))
	builder.GetRecordType("TypedRecord").SetPrimaryKey(Field("id"))
	md, err := builder.Build()
	if err != nil {
		b.Fatalf("metadata: %v", err)
	}

	ss := benchSubspace(b)
	ctx := context.Background()

	cache := NewMetaDataVersionStampStoreStateCache()
	sharedDB.SetStoreStateCache(cache)
	defer sharedDB.SetStoreStateCache(PassThroughStoreStateCache())

	_, err = sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
		store, err := NewStoreBuilder().
			SetContext(rtx).SetMetaDataProvider(md).SetSubspace(ss).CreateOrOpen()
		if err != nil {
			return nil, err
		}
		_, err = store.SetStateCacheability(true)
		return nil, err
	})
	if err != nil {
		b.Fatalf("setup: %v", err)
	}

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, err := sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
			return NewStoreBuilder().
				SetContext(rtx).SetMetaDataProvider(md).SetSubspace(ss).Open()
		})
		if err != nil {
			b.Fatalf("open-cached %d: %v", i, err)
		}
	}
}

// BenchmarkDeleteRecord measures the cost of deleting a single record by PK.
func BenchmarkDeleteRecord(b *testing.B) {
	ensureBenchDB(b)

	md := benchMetaData(b)
	ss := benchSubspace(b)
	ctx := context.Background()

	_, err := sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
		store, err := NewStoreBuilder().
			SetContext(rtx).SetMetaDataProvider(md).SetSubspace(ss).CreateOrOpen()
		if err != nil {
			return nil, err
		}
		for i := int64(0); i < int64(b.N)+100; i++ {
			if _, err := store.SaveRecord(benchOrder(i, int32(i))); err != nil {
				return nil, err
			}
		}
		return nil, nil
	})
	if err != nil {
		b.Fatalf("setup: %v", err)
	}

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, err := sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
			store, err := NewStoreBuilder().
				SetContext(rtx).SetMetaDataProvider(md).SetSubspace(ss).Open()
			if err != nil {
				return nil, err
			}
			return store.DeleteRecord(tuple.Tuple{int64(i)})
		})
		if err != nil {
			b.Fatalf("delete %d: %v", i, err)
		}
	}
	verifyOrders(b, md, ss, 0, int64(b.N), false)
	verifyOrders(b, md, ss, int64(b.N), 100, true)
}

// BenchmarkSaveRecordWithCountAndIndex measures saving with both record counting
// and a VALUE index — the common production configuration.
func BenchmarkSaveRecordWithCountAndIndex(b *testing.B) {
	ensureBenchDB(b)

	builder := NewRecordMetaDataBuilder().SetRecords(demopb.File_record_layer_demo_proto)
	builder.GetRecordType("Order").SetPrimaryKey(Field("order_id"))
	builder.GetRecordType("Customer").SetPrimaryKey(Field("customer_id"))
	builder.GetRecordType("TypedRecord").SetPrimaryKey(Field("id"))
	builder.SetRecordCountKey(EmptyKey())
	builder.AddIndex("Order", NewIndex("Order$price", Field("price")))
	md, err := builder.Build()
	if err != nil {
		b.Fatalf("metadata: %v", err)
	}

	ss := benchSubspace(b)
	ctx := context.Background()

	_, err = sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
		_, err := NewStoreBuilder().
			SetContext(rtx).SetMetaDataProvider(md).SetSubspace(ss).CreateOrOpen()
		return nil, err
	})
	if err != nil {
		b.Fatalf("setup: %v", err)
	}

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_, err := sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
			store, err := NewStoreBuilder().
				SetContext(rtx).SetMetaDataProvider(md).SetSubspace(ss).Open()
			if err != nil {
				return nil, err
			}
			return store.SaveRecord(benchOrder(int64(i), int32(i%1000)))
		})
		if err != nil {
			b.Fatalf("save %d: %v", i, err)
		}
	}
	verifyOrders(b, md, ss, 0, int64(b.N), true)
}

// BenchmarkSaveRecordBatch measures saving 10 records in a single transaction.
// This is a common real-world pattern: batch inserts amortize tx overhead.
func BenchmarkSaveRecordBatch(b *testing.B) {
	ensureBenchDB(b)

	md := benchMetaDataWithValueIndex(b)
	ss := benchSubspace(b)
	ctx := context.Background()

	_, err := sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
		_, err := NewStoreBuilder().
			SetContext(rtx).SetMetaDataProvider(md).SetSubspace(ss).CreateOrOpen()
		return nil, err
	})
	if err != nil {
		b.Fatalf("setup: %v", err)
	}

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		base := int64(i * 10)
		_, err := sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
			store, err := NewStoreBuilder().
				SetContext(rtx).SetMetaDataProvider(md).SetSubspace(ss).Open()
			if err != nil {
				return nil, err
			}
			for j := int64(0); j < 10; j++ {
				if _, err := store.SaveRecord(benchOrder(base+j, int32((base+j)%100))); err != nil {
					return nil, err
				}
			}
			return nil, nil
		})
		if err != nil {
			b.Fatalf("batch %d: %v", i, err)
		}
	}
	verifyOrders(b, md, ss, 0, 10*int64(b.N), true)
}

// BenchmarkScanWithContinuation measures paged scanning with continuation tokens.
// Scans 100 records in pages of 10, resuming from continuation each time.
func BenchmarkScanWithContinuation(b *testing.B) {
	ensureBenchDB(b)

	md := benchMetaData(b)
	ss := benchSubspace(b)
	ctx := context.Background()

	// Pre-populate with 100 records.
	_, err := sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
		store, err := NewStoreBuilder().
			SetContext(rtx).SetMetaDataProvider(md).SetSubspace(ss).CreateOrOpen()
		if err != nil {
			return nil, err
		}
		for i := int64(1); i <= 100; i++ {
			if _, err := store.SaveRecord(benchOrder(i, int32(i%50))); err != nil {
				return nil, err
			}
		}
		return nil, nil
	})
	if err != nil {
		b.Fatalf("setup: %v", err)
	}

	b.ResetTimer()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		var continuation []byte
		totalScanned := 0
		for {
			result, err := sharedDB.Run(ctx, func(rtx *FDBRecordContext) (any, error) {
				store, err := NewStoreBuilder().
					SetContext(rtx).SetMetaDataProvider(md).SetSubspace(ss).Open()
				if err != nil {
					return nil, err
				}
				cursor := store.ScanRecords(continuation, ScanProperties{
					ExecuteProperties: ExecuteProperties{
						ReturnedRowLimit: 10,
					},
					CursorStreamingMode: StreamingModeWantAll,
				})
				records, cont, err := AsListWithContinuation(ctx, cursor)
				if err != nil {
					return nil, err
				}
				return []any{len(records), cont}, nil
			})
			if err != nil {
				b.Fatalf("scan page: %v", err)
			}
			page := result.([]any)
			pageCount := page[0].(int)
			pageCont := page[1].([]byte)
			totalScanned += pageCount
			continuation = pageCont
			if len(continuation) == 0 || pageCount == 0 {
				break
			}
		}
		if totalScanned != 100 {
			b.Fatalf("expected 100 records, got %d", totalScanned)
		}
	}
}
