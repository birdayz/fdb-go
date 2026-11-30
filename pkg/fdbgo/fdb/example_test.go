package fdb_test

import (
	"context"
	"fmt"

	"fdb.dev/pkg/fdbgo/fdb"
)

func ExampleOpen() {
	ctx := context.Background()
	db, err := fdb.Open(ctx, fdb.Config{ClusterFile: "/etc/foundationdb/fdb.cluster"})
	if err != nil {
		fmt.Println("open:", err)
		return
	}
	defer db.Close()
}

func ExampleTransact() {
	ctx := context.Background()
	db, err := fdb.Open(ctx, fdb.Config{})
	if err != nil {
		fmt.Println("open:", err)
		return
	}
	defer db.Close()

	// The function may run more than once: keep it free of side effects
	// other than transaction operations.
	n, err := fdb.Transact(ctx, db, func(tr fdb.WritableTransaction) (int64, error) {
		key := fdb.Key("example/counter")
		tr.Add(key, []byte{1, 0, 0, 0, 0, 0, 0, 0})
		return 1, nil
	})
	if err != nil {
		fmt.Println("transact:", err)
		return
	}
	fmt.Println("incremented by", n)
}

func ExampleReadTransact() {
	ctx := context.Background()
	db, err := fdb.Open(ctx, fdb.Config{})
	if err != nil {
		fmt.Println("open:", err)
		return
	}
	defer db.Close()

	value, err := fdb.ReadTransact(ctx, db, func(tr fdb.ReadTransaction) ([]byte, error) {
		return tr.Get(fdb.Key("example/greeting")).Get()
	})
	if err != nil {
		fmt.Println("read:", err)
		return
	}
	fmt.Printf("%s\n", value)
}

func ExampleIsRetryable() {
	fmt.Println(fdb.IsRetryable(1020)) // not_committed (MVCC conflict)
	fmt.Println(fdb.IsRetryable(1031)) // transaction_timed_out
	// Output:
	// true
	// false
}

func ExampleKeyRange_FDBRangeKeys() {
	kr := fdb.KeyRange{
		Begin: fdb.Key("users/a"),
		End:   fdb.Key("users/z"),
	}
	begin, end := kr.FDBRangeKeys()
	fmt.Println(begin.FDBKey(), end.FDBKey())
	// Output:
	// users/a users/z
}
