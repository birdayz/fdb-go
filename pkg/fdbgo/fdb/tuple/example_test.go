package tuple_test

import (
	"fmt"

	"fdb.dev/pkg/fdbgo/fdb/tuple"
)

func ExampleTuple_Pack() {
	t := tuple.Tuple{"users", int64(42), true}
	packed := t.Pack()
	fmt.Printf("%x\n", packed)
	// Output:
	// 02757365727300152a27
}

func ExampleUnpack() {
	packed := tuple.Tuple{"users", int64(42), true}.Pack()
	t, err := tuple.Unpack(packed)
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	fmt.Println(t)
	// Output:
	// ("users", 42, true)
}
