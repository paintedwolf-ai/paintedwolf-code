package tooloutput

import (
	"encoding/json"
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
// wireBodyFields).
func TestGitDiffCompactionOracleRetainsRowIdentitiesAndShrinksBodies(t *testing.T) {
	t.Parallel()
	prefix := strings.Repeat("nested_package_segment/", 44)
	wantPaths := []string{
		prefix + "alpha_row_00_long_distinct_identity_path_segment.go",
		prefix + "beta_row_01_long_distinct_identity_path_segment.go",
		prefix + "gamma_row_02_long_distinct_identity_path_segment.go",
	}
	const (
		wantBaseOID = "9f86d081884c7d659a2feaa0c55ad015a3bf4f1b"
		wantCursor  = "cursor:diff:page=2:after=gamma_row_02"
		wantSpill   = "tool-output/0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef.txt"
	)
	oversizedDiff := strings.Repeat("+added observation line in unified diff hunk\n", 200)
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

	// Budget fits all three rows with full >1024-byte paths, cursor, and shrunk
	// 1024-byte diff bodies while forcing real compaction (len(wire) > 30 KB).
	const maxBytes = 7500

	out, changed := FitWireJSON(wire, maxBytes)
	if !changed || len(out) > maxBytes {
		t.Fatalf("compaction failed budget: changed=%v len=%d max=%d", changed, len(out), maxBytes)
	}
	_, body, _, ok := hostmarker.SplitToolJSONBody(out)
	if !ok {
		t.Fatal("compacted wire lost JSON envelope")
	}
	var got map[string]any
	testutil.FailErr(t, "decode compacted JSON", json.Unmarshal([]byte(body), &got))
	if got["base_oid"] != wantBaseOID || got["next_cursor"] != wantCursor || got["wire_spill_path"] != wantSpill {
		t.Fatalf("lost top-level identity or cursor: base_oid=%v next_cursor=%v wire_spill_path=%v", got["base_oid"], got["next_cursor"], got["wire_spill_path"])
	}
	if got["next_offset"] != float64(3) || got["files_total"] != float64(12) || got["files_truncated"] != true {
		t.Fatalf("lost pagination scalars: next_offset=%v files_total=%v files_truncated=%v", got["next_offset"], got["files_total"], got["files_truncated"])
	}
	gotFiles, ok := got["files"].([]any)
	if !ok || len(gotFiles) != len(wantPaths) {
		t.Fatalf("retained rows = %d, want %d", len(gotFiles), len(wantPaths))
	}
	for i, wantPath := range wantPaths {
		row, ok := gotFiles[i].(map[string]any)
		if !ok {
			t.Fatalf("row %d is not an object", i)
		}
		if row["path"] != wantPath {
			t.Fatalf("row %d path = %q, want %q", i, row["path"], wantPath)
		}
		if _, truncated := row["path_truncated"]; truncated {
			t.Fatalf("row %d path was unexpectedly marked truncated", i)
		}
		if row["status"] != "modified" {
			t.Fatalf("row %d status = %v, want modified", i, row["status"])
		}
		rawDiff, exists := row["diff"]
		if !exists {
			t.Fatalf("row %d missing diff field", i)
		}
		gotDiff, ok := rawDiff.(string)
		if !ok {
			t.Fatalf("row %d diff has type %T, want string", i, rawDiff)
		}
		if len(gotDiff) == 0 || len(gotDiff) >= len(oversizedDiff) || !strings.HasPrefix(oversizedDiff, gotDiff) {
			t.Fatalf("row %d diff = %d bytes (prefix=%v), want non-empty prefix shorter than %d", i, len(gotDiff), strings.HasPrefix(oversizedDiff, gotDiff), len(oversizedDiff))
		}
		if row["diff_truncated"] != true || row["diff_bytes"] != float64(len(oversizedDiff)) {
			t.Fatalf("row %d diff truncation metadata: truncated=%v bytes=%v, want true/%d", i, row["diff_truncated"], row["diff_bytes"], len(oversizedDiff))
		}
	}
}
