package recordlayer_test

import (
	"context"
	"fmt"

	"fdb.dev/pkg/fdbgo/fdb"
	"fdb.dev/pkg/recordlayer"
)

func ExampleField() {
	expr := recordlayer.Field("email")
	fmt.Println(expr.FieldNames(), expr.ColumnSize())
	// Output:
	// [email] 1
}

func ExampleConcat() {
	expr := recordlayer.Concat(
		recordlayer.Field("tenant_id"),
		recordlayer.Field("user_id"),
	)
	fmt.Println(expr.FieldNames(), expr.ColumnSize())
	// Output:
	// [tenant_id user_id] 2
}

func ExampleNewFDBDatabase() {
	ctx := context.Background()
	raw, err := fdb.Open(ctx, fdb.Config{})
	if err != nil {
		fmt.Println("open:", err)
		return
	}
	defer raw.Close()

	db := recordlayer.NewFDBDatabase(raw)
	_ = db
}

func ExampleFDBDatabase_Run() {
	ctx := context.Background()
	raw, err := fdb.Open(ctx, fdb.Config{})
	if err != nil {
		fmt.Println("open:", err)
		return
	}
	defer raw.Close()
	db := recordlayer.NewFDBDatabase(raw)

	// Run retries fn on retryable errors and commits when it returns nil.
	_, err = db.Run(ctx, func(rtx *recordlayer.FDBRecordContext) (any, error) {
		rtx.Transaction().Set(fdb.Key("example/key"), []byte("value"))
		return nil, nil
	})
	if err != nil {
		fmt.Println("run:", err)
	}
}
