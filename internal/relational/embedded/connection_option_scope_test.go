package embedded

import (
	"context"
	"errors"
	"math"
	"testing"

	"fdb.dev/internal/relational/relapi"
	"fdb.dev/internal/relational/session"
)

// SetOption merges one checked option into the connection's set, keeping the
// connector's (the DSN's restrict_ddl_to_session_database among them), and
// ResetSession restores the connector's set when the pooled connection is
// returned, so a DRY_RUN set through Conn.Raw never reaches the next borrower
// (RFC-257 WS-E 6.2).
func TestSetOption_MergesAndLastsOneBorrow(t *testing.T) {
	t.Parallel()
	c := &EmbeddedConnection{sess: &session.Session{Schema: "S", DefaultSchema: "S"}}
	c.SetOptions(api.NoOptions().With(api.OptRestrictDDLToSessionDatabase, true))

	if err := c.SetOption(api.OptDryRun, true); err != nil {
		t.Fatal(err)
	}
	if !api.OptBool(c.Options(), api.OptDryRun, false) || !api.OptBool(c.Options(), api.OptRestrictDDLToSessionDatabase, false) {
		t.Fatalf("after SetOption: %v; want DRY_RUN and the connector's restriction", c.Options().AllEntries())
	}
	// A value outside the option's contract is refused and changes nothing.
	err := c.SetOption(api.OptExecutionScannedRowsLimit, -1)
	var apiErr *api.Error
	if !errors.As(err, &apiErr) || apiErr.Code != api.ErrCodeInvalidParameter {
		t.Fatalf("SetOption(EXECUTION_SCANNED_ROWS_LIMIT, -1) = %v, want 22023", err)
	}
	if _, set := c.Options().AllEntries()[api.OptExecutionScannedRowsLimit]; set {
		t.Fatal("a refused option was stored")
	}

	if err := c.ResetSession(context.Background()); err != nil {
		t.Fatal(err)
	}
	if api.OptBool(c.Options(), api.OptDryRun, false) {
		t.Fatal("DRY_RUN outlived the borrow: the next borrower's DML would store nothing")
	}
	if !api.OptBool(c.Options(), api.OptRestrictDDLToSessionDatabase, false) {
		t.Fatal("ResetSession dropped the connector's option")
	}
}

// The planner budgets go through their 0..MaxInt32 contract and, once set,
// are what the connection reports for the planner to read.
func TestSetOption_PlannerBudgetsValidated(t *testing.T) {
	t.Parallel()
	for _, name := range []api.OptionName{api.OptMaxTotalTaskCount, api.OptMaxTaskQueueSize, api.OptMaxNumMatchesPerRuleCall} {
		c := &EmbeddedConnection{sess: &session.Session{Schema: "S", DefaultSchema: "S"}}
		for _, bad := range []any{-1, math.MaxInt32 + 1} {
			err := c.SetOption(name, bad)
			var apiErr *api.Error
			if !errors.As(err, &apiErr) || apiErr.Code != api.ErrCodeInvalidParameter {
				t.Fatalf("SetOption(%s, %v) = %v, want 22023", name, bad, err)
			}
			if _, set := c.Options().AllEntries()[name]; set {
				t.Fatalf("refused %s = %v was stored", name, bad)
			}
		}
		if err := c.SetOption(name, 5); err != nil {
			t.Fatalf("SetOption(%s, 5): %v", name, err)
		}
		if got := api.OptInt64(c.Options(), name, -1); got != 5 {
			t.Fatalf("%s reads back as %d, want 5", name, got)
		}
	}
}
