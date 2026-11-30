package relexec

import (
	"testing"

	"fdb.dev/internal/relational/relapi"
)

// A statement reads the options it executed with on every page: a SetOption
// between two pages does not change the rest of the result.
func TestPaginatingRows_OptionsCapturedAtExecution(t *testing.T) {
	t.Parallel()
	current := api.NewOptionsBuilder().Set(api.OptExecutionScannedRowsLimit, 7).Build()
	hooks := stubHooks(nil)
	hooks.Options = func() *api.Options { return current }
	rows := &PaginatingRows{hooks: hooks, opts: hooks.Options()}
	current = api.NewOptionsBuilder().Set(api.OptExecutionScannedRowsLimit, 9).Build()
	if got := rows.executeProps().ScannedRecordsLimit; got != 7 {
		t.Fatalf("page scan limit %d, want the executed statement's 7", got)
	}
}
