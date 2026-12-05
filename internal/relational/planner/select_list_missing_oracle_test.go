package planner

import (
	"errors"
	"fmt"
	"testing"

	antlrgen "fdb.dev/internal/relational/parser/gen"
)

func TestListOracleRecordsMissingClassifications(t *testing.T) {
	t.Parallel()
	const sql = "SELECT f FROM w"
	block, key := onlyOracleBlock(t, sql), oracleFixtureKey(t, sql)
	valid, err := legacyClassifyBlock(block, nil)
	if err != nil || valid == nil {
		t.Fatalf("positive fixture has no classification: %v", err)
	}

	legacyErr := errors.New("injected legacy classifier failure")
	for _, tc := range []struct {
		name         string
		got          *selectClassification
		overrideOld  bool
		oldErr       error
		wantMismatch string
	}{
		{"both_present", valid, false, nil, ""},
		{"missing_actual", nil, false, nil, "missing classification (got: true, want: false)"},
		{"missing_legacy", valid, true, nil, "missing classification (got: false, want: true)"},
		{"both_missing", nil, true, nil, "missing classification (got: true, want: true)"},
		{"legacy_error", valid, true, legacyErr, "error <nil> against injected legacy classifier failure"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := &listOracle{shapes: map[string]int{}}
			if tc.overrideOld {
				o.legacy = func(*antlrgen.SimpleTableContext, starExpander) (*selectClassification, error) {
					return nil, tc.oldErr
				}
			}
			sample, err := o.capture(key, func() error {
				got, err := o.observe(block, nil, func(starExpander) (*selectClassification, error) {
					return tc.got, nil
				})
				if got != tc.got || err != nil {
					t.Errorf("observe = (%p, %v), want (%p, nil)", got, err, tc.got)
				}
				return err
			})
			if o.blocks != 1 || o.unlocated != 0 {
				t.Errorf("observed %d blocks and %d unlocated exemptions, want 1 block and no exemptions", o.blocks, o.unlocated)
			}
			if tc.wantMismatch == "" {
				if err != nil || sample == nil || sample.simpleTable != block || sample.got == nil || sample.want == nil {
					t.Fatalf("valid comparison did not return a paired sample: %+v, %v", sample, err)
				}
				if len(o.mismatches) != 0 || o.shapes["a plain item"] != 1 {
					t.Fatalf("valid comparison recorded mismatches %v and shapes %v", o.mismatches, o.shapes)
				}
				return
			}
			if want := sql + ": " + tc.wantMismatch; len(o.mismatches) != 1 || o.mismatches[0] != want {
				t.Errorf("recorded mismatches %q, want [%q]", o.mismatches, want)
			}
			if sample != nil {
				t.Errorf("rejected comparison returned a sample: %+v", sample)
			}
			if tc.oldErr != nil {
				if !errors.Is(err, tc.oldErr) {
					t.Errorf("capture returned %v, want the legacy error %v", err, tc.oldErr)
				}
				if len(o.shapes) != 1 || o.shapes["an error"] != 1 {
					t.Errorf("legacy error counted as shapes %v, want only an error", o.shapes)
				}
				return
			}
			if want := fmt.Sprintf("%q: missing successful list classification: actual=%t, legacy=%t", sql, tc.got != nil, !tc.overrideOld); err == nil || err.Error() != want {
				t.Errorf("capture returned %v, want %q", err, want)
			}
			if len(o.shapes) != 0 {
				t.Errorf("missing classification counted as shapes: %v", o.shapes)
			}
		})
	}
}
