package tooloutput

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/testutil"
)

// Over budget, every declared body field is shortened and marked; a string
// field outside the declaration keeps its value.
func TestOnlyDeclaredBodyFieldsAreShortened(t *testing.T) {
	long := strings.Repeat("x", 4096)
	for _, field := range wireBodyFields() {
		out := budgetObject(map[string]any{field: long, "identity": long}, 1, 64, 0)
		if got, _ := out[field].(string); len(got) > 64 || out[field+"_truncated"] != true || out[field+"_bytes"] != len(long) {
			t.Fatalf("%s was not shortened: %d bytes", field, len(got))
		}
		if out["identity"] != long {
			t.Fatalf("undeclared field changed beside %s", field)
		}
	}
	for name, raw := range map[string]string{
		"repeated": "body_fields: [diff, diff]\n",
		"reserved": "body_fields: [page_contract]\n",
		"empty":    "body_fields: []\n",
		"field":    "body_fields: [diff]\nextra: 1\n",
	} {
		read := func(config.Rel) ([]byte, error) { return []byte(raw), nil }
		if _, err := loadWireBodyFields(read); err == nil {
			t.Fatalf("%s declaration accepted", name)
		}
	}
}

// TestGitDiffCompactionOracleRetainsRowIdentitiesAndShrinksBodies checks a real
// nested Git diff wire response against an independent oracle (not derived from
// wireBodyFields) and proves the control fails if "path" is declared as a body.
func TestGitDiffCompactionOracleRetainsRowIdentitiesAndShrinksBodies(t *testing.T) {
	t.Parallel()
	wantPaths := []string{
		"services/inventory/internal/reconciliation/adapters/alpha_row_00_long_distinct_identity_path_segment.go",
		"services/inventory/internal/reconciliation/adapters/beta_row_01_long_distinct_identity_path_segment.go",
		"services/inventory/internal/reconciliation/adapters/gamma_row_02_long_distinct_identity_path_segment.go",
	}
	const (
		wantBaseOID = "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b"
		wantCursor  = "cursor:diff:page=2:after=gamma_row_02"
		wantSpill   = "tool-output/0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef.txt"
	)
	oversizedDiff := strings.Repeat("+added observation line in unified diff hunk\n", 120)
	files := make([]any, len(wantPaths))
	for i, p := range wantPaths {
		files[i] = map[string]any{
			"path":   p,
			"status": "modified",
			"diff":   oversizedDiff,
		}
	}
	raw, err := json.Marshal(map[string]any{
		"available":       true,
		"base_oid":        wantBaseOID,
		"next_cursor":     wantCursor,
		"next_offset":     3,
		"files_total":     12,
		"files_truncated": true,
		"wire_spill_path": wantSpill,
		"files":           files,
	})
	testutil.FailErr(t, "marshal nested git diff response", err)
	wire := "[git_diff#1]\n" + string(raw)

	// Budget fits all three rows with full long paths, cursor, and shrunk diff
	// bodies while forcing real compaction (len(wire) > 16 KB).
	const maxBytes = 1500

	checkOracle := func(out string, changed bool) error {
		if !changed || len(out) > maxBytes {
			return fmt.Errorf("compaction failed budget: changed=%v len=%d max=%d", changed, len(out), maxBytes)
		}
		_, body, _, ok := hostmarker.SplitToolJSONBody(out)
		if !ok {
			return fmt.Errorf("compacted wire lost JSON envelope")
		}
		var got map[string]any
		if err := json.Unmarshal([]byte(body), &got); err != nil {
			return fmt.Errorf("decode compacted JSON: %w", err)
		}
		if got["base_oid"] != wantBaseOID || got["next_cursor"] != wantCursor || got["wire_spill_path"] != wantSpill {
			return fmt.Errorf("lost top-level identity or cursor: base_oid=%v next_cursor=%v wire_spill_path=%v", got["base_oid"], got["next_cursor"], got["wire_spill_path"])
		}
		if got["next_offset"] != float64(3) || got["files_total"] != float64(12) || got["files_truncated"] != true {
			return fmt.Errorf("lost pagination scalars: next_offset=%v files_total=%v files_truncated=%v", got["next_offset"], got["files_total"], got["files_truncated"])
		}
		gotFiles, ok := got["files"].([]any)
		if !ok || len(gotFiles) != len(wantPaths) {
			return fmt.Errorf("retained rows = %d, want %d", len(gotFiles), len(wantPaths))
		}
		for i, wantPath := range wantPaths {
			row, ok := gotFiles[i].(map[string]any)
			if !ok {
				return fmt.Errorf("row %d is not an object", i)
			}
			if row["path"] != wantPath {
				return fmt.Errorf("row %d path = %q, want %q", i, row["path"], wantPath)
			}
			if _, truncated := row["path_truncated"]; truncated {
				return fmt.Errorf("row %d path was unexpectedly marked truncated", i)
			}
			if row["status"] != "modified" {
				return fmt.Errorf("row %d status = %v, want modified", i, row["status"])
			}
			gotDiff, _ := row["diff"].(string)
			if len(gotDiff) >= len(oversizedDiff) || row["diff_truncated"] != true || row["diff_bytes"] != float64(len(oversizedDiff)) {
				return fmt.Errorf("row %d diff did not shrink cleanly: len=%d truncated=%v bytes=%v", i, len(gotDiff), row["diff_truncated"], row["diff_bytes"])
			}
		}
		return nil
	}

	out, changed := FitWireJSON(wire, maxBytes)
	if err := checkOracle(out, changed); err != nil {
		t.Fatalf("production FitWireJSON failed independent oracle: %v", err)
	}

	// Control: adding "path" to body declarations must trip the oracle because
	// the long distinct row paths are truncated under budget.
	poisonedBodyFields := append(slices.Clone(wireBodyFields()), "path")
	poisonedOut, poisonedChanged := fitWireJSONWithBodyFields(wire, maxBytes, poisonedBodyFields)
	if err := checkOracle(poisonedOut, poisonedChanged); err == nil {
		t.Fatal("control failed: adding \"path\" to body declarations was not caught by oracle")
	}
}
