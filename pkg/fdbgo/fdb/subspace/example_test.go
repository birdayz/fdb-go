package subspace_test

import (
	"fmt"

	"fdb.dev/pkg/fdbgo/fdb"
	"fdb.dev/pkg/fdbgo/fdb/subspace"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
)

func ExampleSub() {
	users := subspace.Sub("app", "users")
	key := users.Pack(tuple.Tuple{"alice"})
	fmt.Println(users.Contains(key))
	fmt.Println(fdb.Printable(key))
	// Output:
	// true
	// \x02app\x00\x02users\x00\x02alice\x00
}

func ExampleSubspace_Unpack() {
	users := subspace.Sub("app", "users")
	key := users.Pack(tuple.Tuple{int64(42), "active"})
	t, err := users.Unpack(key)
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	fmt.Println(t)
	// Output:
	// (42, "active")
}
