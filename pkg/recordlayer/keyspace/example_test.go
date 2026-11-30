package keyspace_test

import (
	"context"
	"fmt"

	"fdb.dev/pkg/recordlayer/keyspace"
)

func ExampleKeySpace() {
	root := keyspace.NewDirectory("root", keyspace.KeyTypeNull)
	app := keyspace.NewConstantDirectory("app", keyspace.KeyTypeString, "myapp")
	tenant := keyspace.NewDirectory("tenant", keyspace.KeyTypeString)
	if err := root.AddSubdirectory(app); err != nil {
		fmt.Println("error:", err)
		return
	}
	if err := app.AddSubdirectory(tenant); err != nil {
		fmt.Println("error:", err)
		return
	}

	ks := keyspace.NewKeySpace(root)
	if err := ks.Validate(); err != nil {
		fmt.Println("error:", err)
		return
	}

	ctx := context.Background()
	path, err := ks.Path(ctx, "app", nil)
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	tenantPath, err := path.Add(ctx, "tenant", "acme")
	if err != nil {
		fmt.Println("error:", err)
		return
	}

	fmt.Println(tenantPath.ToTuple())
	fmt.Print(ks)
	// Output:
	// ("myapp", "acme")
	// root (NULL)
	//     +-app (STRING=myapp)
	//        +-tenant (STRING)
}
