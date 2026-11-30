package relexec

import (
	"errors"
	"fmt"
	"testing"

	"fdb.dev/internal/fdbwire"
	"fdb.dev/internal/relational/relapi"
	fdb "fdb.dev/pkg/fdbgo/fdb"
	"fdb.dev/pkg/fdbgo/fdb/tuple"
	"fdb.dev/pkg/recordlayer"
)

func TestTranslateFDBError(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name     string
		err      error
		wantCode api.ErrorCode
		passThru bool
	}{
		{"nil", nil, "", true},
		{"already api.Error", api.NewError(api.ErrCodeInternalError, "x"), api.ErrCodeInternalError, true},
		{"fdb_timeout_typed", &wire.FDBError{Code: 1031}, api.ErrCodeTransactionTimeout, false},
		{"fdb_conflict_typed", &wire.FDBError{Code: 1020}, api.ErrCodeSerializationFailure, false},
		{"fdb_too_old_typed", &wire.FDBError{Code: 1007}, api.ErrCodeSerializationFailure, false},
		{"fdb_during_commit_typed", &wire.FDBError{Code: 2017}, api.ErrCodeTransactionInactive, false},
		// RFC-198 Decision 7: 1021 is 40003 (STATEMENT COMPLETION UNKNOWN),
		// deliberately DISTINCT from 40001 — "may or may not have committed"
		// is not "definitely did not commit"; a blind retry double-applies on
		// the applied branch. 1025 is a cancelled transaction, 25F01.
		{"fdb_commit_unknown_typed", &wire.FDBError{Code: 1021}, api.ErrCodeStatementCompletionUnknown, false},
		{"fdb_cancelled_typed", &wire.FDBError{Code: 1025}, api.ErrCodeTransactionInactive, false},
		{"fdb_commit_unknown_fdb_error_value", fdb.Error{Code: 1021}, api.ErrCodeStatementCompletionUnknown, false},
		{"fdb_cancelled_fdb_error_value", fdb.Error{Code: 1025}, api.ErrCodeTransactionInactive, false},
		{"fdb_timeout_fdb_error_value", fdb.Error{Code: 1031}, api.ErrCodeTransactionTimeout, false},
		{"fdb_timeout_wrapped", fmt.Errorf("outer: %w", &wire.FDBError{Code: 1031}), api.ErrCodeTransactionTimeout, false},
		// RFC-180 F-4: rendered-text matching is GONE. An error whose typed
		// FDBError chain was severed passes through unmapped — the fix for a
		// severed chain is %w at the wrap site, never string matching here.
		// The typed lanes above these cases are the exhaustive mapping.
		{"fdb_timeout_severed_chain_passthrough", fmt.Errorf("wrapped: transaction_timed_out"), "", true},
		{"fdb_conflict_severed_chain_passthrough", fmt.Errorf("wrapped: not_committed"), "", true},
		{"fdb_too_old_severed_chain_passthrough", fmt.Errorf("wrapped: transaction_too_old"), "", true},
		{"fdb_during_commit_severed_chain_passthrough", fmt.Errorf("wrapped: used_during_commit"), "", true},
		{"metadata error", &recordlayer.MetaDataError{Message: "bad schema"}, api.ErrCodeSyntaxOrAccessViolation, false},
		{"record exists", &recordlayer.RecordAlreadyExistsError{PrimaryKey: tuple.Tuple{int64(1)}}, api.ErrCodeUniqueConstraintViolation, false},
		{"deserialization", &recordlayer.RecordDeserializationError{PrimaryKey: tuple.Tuple{int64(1)}, Cause: fmt.Errorf("bad proto")}, api.ErrCodeDeserializationFailure, false},
		// Java's order (ExceptionUtil.recordCoreToRelationalException): a
		// MetaDataException is tested on the exception thrown, not its causes,
		// and after a deserialization failure, which is tested on the thrown
		// exception and its cause.
		{"metadata error under a wrapper", fmt.Errorf("ctx: %w", &recordlayer.MetaDataError{Message: "bad schema"}), api.ErrCodeSyntaxOrAccessViolation, false},
		{"metadata error only as a cause", &recordlayer.RecordCoreError{Message: "outer", Cause: &recordlayer.MetaDataError{Message: "bad schema"}}, api.ErrCodeUnknown, false},
		{"deserialization as a metadata error's cause", &recordlayer.MetaDataError{Message: "m", Cause: &recordlayer.RecordDeserializationError{PrimaryKey: tuple.Tuple{int64(1)}, Cause: fmt.Errorf("bad proto")}}, api.ErrCodeDeserializationFailure, false},
		// ProtoUtils.InvalidNameException extends MetaDataException.
		{"invalid name", &recordlayer.InvalidNameError{Message: "name cannot be empty string"}, api.ErrCodeSyntaxOrAccessViolation, false},
		{"unknown error", fmt.Errorf("something else"), "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got := TranslateFDBError(tt.err)
			if tt.passThru {
				if got != tt.err {
					t.Fatalf("expected pass-through, got %v", got)
				}
				return
			}
			var apiErr *api.Error
			if !errors.As(got, &apiErr) {
				t.Fatalf("want *api.Error, got %T: %v", got, got)
			}
			if apiErr.Code != tt.wantCode {
				t.Errorf("code = %s, want %s", apiErr.Code, tt.wantCode)
			}
		})
	}
}
