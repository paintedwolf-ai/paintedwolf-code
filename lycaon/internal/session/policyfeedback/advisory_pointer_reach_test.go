package policyfeedback

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

type pointerPair struct{ long, short string }

func pointerReaches() map[string]toolreach.Request {
	queryField := map[string]any{"type": "object", "properties": map[string]any{"query": map[string]any{"type": "string"}}}
	otherField := map[string]any{"type": "object", "properties": map[string]any{"widen": map[string]any{"type": "string"}}}
	reaches := map[string]toolreach.Request{}
	for _, offered := range [][]string{nil, {"read"}, {"python"}, {"recall"}, {"read", "recall"}, {"command"}, {"command", "recall"}} {
		for _, cat := range []bool{false, true} {
			for schemaName, schema := range map[string]map[string]any{"none": nil, "other": otherField, "query": queryField} {
				req := toolreach.Offered(offered).WithPrograms(func(name string) bool { return cat && name == "cat" })
				if schema != nil {
					req = req.WithSchemas(map[string]map[string]any{"recall": schema})
				}
				reaches[fmt.Sprintf("%v cat=%v recall=%s", offered, cat, schemaName)] = req
			}
		}
	}
	return reaches
}

// Over every reader reach and retention outcome, a pointer names only a
// location the reader can open, names the recall handle beside the file only
// when one recall read returns the whole detail, and changes with the
// completeness of the location it names.
func TestAdvisoryPointersNameOnlyReachableCompleteLocations(t *testing.T) {
	const path, handle = "@output/advisories/a.txt", "advisory#3"
	for name, reach := range pointerReaches() {
		canFile, canRecall := reach.CanReadOutputFile(), canRecallHandle(reach)
		for _, out := range []string{"", path} {
			for _, h := range []string{"", handle} {
				hasFile, hasRecall := canFile && out != "", canRecall && h != ""
				for _, reason := range []string{"", "unavailable", "quota_exceeded"} {
					seen := map[[2]bool]pointerPair{}
					for _, complete := range []bool{false, true} {
						for _, recallComplete := range []bool{false, complete} {
							ret := advisoryRetentionResult{outputPath: out, evidenceHandle: h, complete: complete, recallComplete: recallComplete, unavailableReason: reason}
							long, short := buildAdvisoryPointers(reach, ret)
							seen[[2]bool{complete, recallComplete}] = pointerPair{long, short}
							wantHandle := hasRecall && (!hasFile || recallComplete)
							if strings.Contains(long, path) != hasFile || strings.Contains(long, handle) != wantHandle {
								t.Fatalf("%s %+v: long pointer %q (path %v, handle %v)", name, ret, long, hasFile, wantHandle)
							}
							if strings.Contains(short, path) != hasFile || strings.Contains(short, handle) && !wantHandle {
								t.Fatalf("%s %+v: short pointer %q", name, ret, short)
							}
							if (long == "") != (!hasFile && !hasRecall && reason == "") || (short == "") != (long == "") {
								t.Fatalf("%s %+v: pointers %q / %q", name, ret, long, short)
							}
						}
					}
					if hasFile && seen[[2]bool{true, false}] == seen[[2]bool{false, false}] {
						t.Fatalf("%s: file pointer ignores completeness: %+v", name, seen[[2]bool{true, false}])
					}
					if !hasFile && hasRecall && seen[[2]bool{true, true}] == seen[[2]bool{true, false}] {
						t.Fatalf("%s: recall pointer ignores one-read completeness: %+v", name, seen[[2]bool{true, true}])
					}
				}
			}
		}
	}
}

func TestExtractAdvisoryListEditorConfigStructuredAndLegacyOpaque(t *testing.T) {
	hostile := []string{
		"a, b; c.py:3 trim_trailing_whitespace",
		" lead; space, name.py:3 indent_style",
		"日本語/x; y, z.py:3 indent_style",
		"ctrl\x1b[31m;x,y.py:4 end_of_line",
	}
	cases := []struct {
		name         string
		data         map[string]any
		wantItems    []string
		wantTotal    int
		wantComplete bool
	}{
		{
			name: "structured-complete-hostile-names",
			data: map[string]any{
				"editorconfig_entries":          hostile,
				"editorconfig_entries_total":    len(hostile),
				"editorconfig_entries_complete": true,
				"editorconfig_files_total":      2,
				"editorconfig_lines":            strings.Join(hostile, "; "),
			},
			wantItems:    hostile,
			wantTotal:    len(hostile),
			wantComplete: true,
		},
		{
			name: "structured-capped-partial",
			data: map[string]any{
				"editorconfig_entries":          hostile[:2],
				"editorconfig_entries_total":    5,
				"editorconfig_entries_complete": false,
			},
			wantItems:    hostile[:2],
			wantTotal:    5,
			wantComplete: false,
		},
		{
			name: "structured-flag-true-but-total-exceeds-retained",
			data: map[string]any{
				"editorconfig_entries":          hostile[:2],
				"editorconfig_entries_total":    3,
				"editorconfig_entries_complete": true,
			},
			wantItems:    hostile[:2],
			wantTotal:    3,
			wantComplete: false,
		},
		{
			name: "legacy-display-only-opaque-never-split",
			data: map[string]any{
				"editorconfig_lines": strings.Join(hostile, "; "),
			},
			wantItems:    nil,
			wantTotal:    0,
			wantComplete: false,
		},
		{
			name:         "empty-data",
			data:         map[string]any{},
			wantItems:    nil,
			wantTotal:    0,
			wantComplete: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, complete := extractAdvisoryList(policycode.EditorConfigMismatch.String(), tc.data)
			if !slices.Equal(got.items, tc.wantItems) {
				t.Fatalf("items = %#v, want %#v", got.items, tc.wantItems)
			}
			if got.total != tc.wantTotal {
				t.Fatalf("total = %d, want %d", got.total, tc.wantTotal)
			}
			if complete != tc.wantComplete {
				t.Fatalf("complete = %v, want %v", complete, tc.wantComplete)
			}
		})
	}
}

func TestExtractAdvisoryListHostileDelimitersAllCodes(t *testing.T) {
	hostile := []string{
		"a; b, c | d.go",
		" leading; space, tab\tname.py",
		"日本語/x; y, z.ts",
	}
	places := make([]map[string]any, len(hostile))
	for i, name := range hostile {
		places[i] = map[string]any{"kind": "file", "path": name, "count": 2}
	}
	cases := []struct {
		code string
		data map[string]any
	}{
		{policycode.GrepStoppedFiles.String(), map[string]any{
			"grep_stopped_inputs": hostile, "grep_stopped_count": len(hostile), "grep_stopped_inputs_complete": true,
		}},
		{"OPTIONAL_PROTECTED_READ_WITHHELD", map[string]any{
			"paths": hostile, "optional_read_paths_complete": true,
		}},
		{"SYNTAX_CHECK_OVERRIDDEN", map[string]any{
			"paths": hostile, "paths_total": len(hostile), "paths_complete": true,
		}},
		{policycode.SourceAnalysisUnavailable.String(), map[string]any{
			"parse_paths": hostile, "parse_failure_count": len(hostile),
		}},
		{policycode.EditorConfigMismatch.String(), map[string]any{
			"editorconfig_entries": hostile, "editorconfig_entries_total": len(hostile), "editorconfig_entries_complete": true,
			"editorconfig_lines": strings.Join(hostile, "; "),
		}},
		{policycode.SecretReferenceNotResolved.String(), map[string]any{
			"secret_unresolved_places": places, "secret_unresolved_places_total": len(hostile), "secret_unresolved_places_omitted": 0,
		}},
	}
	for _, tc := range cases {
		t.Run(tc.code, func(t *testing.T) {
			got, complete := extractAdvisoryList(tc.code, tc.data)
			if !complete || len(got.items) != len(hostile) || got.total != len(hostile) {
				t.Fatalf("items=%d total=%d complete=%v, want %d/%d/true", len(got.items), got.total, complete, len(hostile), len(hostile))
			}
			for i, want := range hostile {
				if !strings.Contains(got.items[i], want) {
					t.Fatalf("item %d mangled: got %q want containing %q", i, got.items[i], want)
				}
			}
		})
	}
}
