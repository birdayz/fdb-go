package rlmetrics_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"

	"fdb.dev/pkg/recordlayer"
	"fdb.dev/pkg/recordlayer/rlmetrics"
)

func ExampleHandler() {
	timer := recordlayer.NewStoreTimer()
	timer.Increment(recordlayer.CountSaveRecordKey)
	timer.IncrementBy(recordlayer.CountSaveRecordKeyBytes, 128)

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rlmetrics.Handler(timer).ServeHTTP(rec, req)

	fmt.Println(rec.Code)
	fmt.Println(rec.Header().Get("Content-Type"))
	fmt.Print(rec.Body.String())
	// Output:
	// 200
	// text/plain; version=0.0.4; charset=utf-8
	// # HELP fdb_recordlayer_save_record_key_total Save Record Key: total (record-layer count event).
	// # TYPE fdb_recordlayer_save_record_key_total counter
	// fdb_recordlayer_save_record_key_total 1
	// # HELP fdb_recordlayer_save_record_key_bytes_total Save Record Key Bytes: cumulative bytes (record-layer size event).
	// # TYPE fdb_recordlayer_save_record_key_bytes_total counter
	// fdb_recordlayer_save_record_key_bytes_total 128
}
