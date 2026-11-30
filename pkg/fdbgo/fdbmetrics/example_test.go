package fdbmetrics_test

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"

	"fdb.dev/pkg/fdbgo/fdb"
	"fdb.dev/pkg/fdbgo/fdbmetrics"
)

// The live integration is one line next to any fdb.Database:
//
//	http.Handle("/metrics", fdbmetrics.Handler(db))
//
// WriteText renders a single snapshot wherever an io.Writer goes.
func ExampleWriteText() {
	var buf bytes.Buffer
	_ = fdbmetrics.WriteText(&buf, fdb.MetricsSnapshot{TransactionsNotCommitted: 2})
	for _, line := range strings.Split(buf.String(), "\n") {
		if strings.HasPrefix(line, "fdb_client_transactions_not_committed_total") {
			fmt.Println(line)
		}
	}
	// Output: fdb_client_transactions_not_committed_total 2
}

type fixedSource struct{ snap fdb.MetricsSnapshot }

func (f fixedSource) Metrics() fdb.MetricsSnapshot { return f.snap }

func ExampleHandler() {
	src := fixedSource{snap: fdb.MetricsSnapshot{TransactionsCommitCompleted: 4}}
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	fdbmetrics.Handler(src).ServeHTTP(rec, req)

	fmt.Println(rec.Code)
	fmt.Println(rec.Header().Get("Content-Type"))
	for _, line := range strings.Split(rec.Body.String(), "\n") {
		if strings.HasPrefix(line, "fdb_client_transactions_commit_completed_total") {
			fmt.Println(line)
		}
	}
	// Output:
	// 200
	// text/plain; version=0.0.4; charset=utf-8
	// fdb_client_transactions_commit_completed_total 4
}
