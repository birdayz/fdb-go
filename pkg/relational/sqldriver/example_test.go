package sqldriver_test

import (
	"fmt"

	"fdb.dev/pkg/relational/sqldriver"
)

func ExampleParseDSN() {
	dsn, err := sqldriver.ParseDSN("fdbsql:///app/db?schema=PUBLIC&read_only=true")
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	ro, err := dsn.ReadOnly()
	if err != nil {
		fmt.Println("error:", err)
		return
	}
	fmt.Println("embedded:", dsn.Mode == sqldriver.ModeEmbedded)
	fmt.Println("path:", dsn.Path)
	fmt.Println("schema:", dsn.Schema)
	fmt.Println("read_only:", ro)
	fmt.Println("canonical:", dsn.String())
	// Output:
	// embedded: true
	// path: /app/db
	// schema: PUBLIC
	// read_only: true
	// canonical: fdbsql:///app/db?read_only=true&schema=PUBLIC
}
