package evidence_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/testutil"
)

func decodeProviderAndPersisted(t *testing.T, rawJSON string) (rawInMem, persisted map[string]any) {
	t.Helper()
	var buf strings.Builder
	buf.WriteString(rawJSON)
	calls := providerwire.CollectToolCalls(map[int]*providerwire.StreamTool{
		0: {ID: "call-1", Name: "recall", Args: buf},
	}, false, true)
	if len(calls) != 1 || calls[0].ArgsTruncated || calls[0].ArgsMalformed {
		t.Fatalf("CollectToolCalls(%s) = %+v", rawJSON, calls)
	}
	decoded := calls[0].Args
	if _, wrapped := decoded["record"].(interface{ RawJSONObject() (map[string]any, int) }); !wrapped && strings.Contains(rawJSON, `"record"`) {
		t.Fatalf("expected RawSizedJSONObject wrapper on decoded record, got %T", decoded["record"])
	}
	wireBytes, err := json.Marshal(decoded)
	testutil.FailErr(t, "marshal decoded args", err)
	testutil.FailErr(t, "unmarshal persisted args", json.Unmarshal(wireBytes, &persisted))
	return decoded, persisted
}

func TestRecallScanViewsClassifyIdenticallyInMemoryRawAndPostPersistence(t *testing.T) {
	b := evidence.ActiveBinding()
	dir := t.TempDir()

	for _, tc := range []struct {
		view    string
		rawArgs string
		body    string
		paths   []string
	}{
		{
			view:    "scan.list",
			rawArgs: `{"record":{"view":"scan.list","params":{"limit":10}}}`,
			body:    `{"record":{"view":"scan.list","status":"ok","data":{"count":1,"scans":[{"id":"scan-1"}]}}}`,
		},
		{
			view:    "scan.summary",
			rawArgs: `{"record":{"view":"scan.summary","params":{"scan_ids":["scan-1"],"view":"summary"}}}`,
			body:    `{"record":{"view":"scan.summary","status":"ok","data":{"id":"scan-1","guidance":[{"file":"pkg/server.go"}]}}}`,
			paths:   []string{"pkg/server.go"},
		},
		{
			view:    "scan.findings",
			rawArgs: `{"record":{"view":"scan.findings","params":{"scan_ids":["scan-1"],"view":"findings"}}}`,
			body:    `{"record":{"view":"scan.findings","status":"ok","data":{"findings":[{"locations":[{"uri":"pkg/handler.go"}]}]}}}`,
			paths:   []string{"pkg/handler.go"},
		},
		{
			view:    "scan.compare",
			rawArgs: `{"record":{"view":"scan.compare","params":{"new_scan_id":"scan-2"}}}`,
			body:    `{"record":{"view":"scan.compare","status":"ok","data":{"new_findings":[{"locations":[{"uri":"pkg/auth.go"}]}],"resolved_findings":[{"locations":[{"uri":"pkg/old.go"}]}]}}}`,
			paths:   []string{"pkg/auth.go", "pkg/old.go"},
		},
	} {
		t.Run(tc.view, func(t *testing.T) {
			rawInMem, persisted := decodeProviderAndPersisted(t, tc.rawArgs)
			for _, mode := range []struct {
				name string
				args map[string]any
			}{
				{"raw_in_memory", rawInMem},
				{"post_persistence", persisted},
			} {
				if got := b.ToolKindForArgs("recall", mode.args); got != "scan" {
					t.Fatalf("%s ToolKindForArgs = %q, want scan", mode.name, got)
				}
				if got := b.TranscriptDietForToolArgs("recall", mode.args); got != evidence.TranscriptDietSpillPointer {
					t.Fatalf("%s TranscriptDietForToolArgs = %q, want spill_pointer", mode.name, got)
				}
				rec := evidence.BuildEvidenceRecord(dir, "recall", mode.args, tc.body)
				if rec.Kind != "scan" || rec.Shape != evidence.ShapeArtifact || rec.Survey {
					t.Fatalf("%s record = {Kind:%q Shape:%q Survey:%v}, want {scan artifact false}", mode.name, rec.Kind, rec.Shape, rec.Survey)
				}
				indexed := evidence.IndexedPathsForRecord(rec)
				for _, wantPath := range tc.paths {
					if !slices.Contains(indexed, wantPath) {
						t.Fatalf("%s missing indexed path %q in %v", mode.name, wantPath, indexed)
					}
				}
			}
		})
	}
}

func TestGenericRecallAndMalformedSelectorsNeverClassifyAsScanEvidence(t *testing.T) {
	b := evidence.ActiveBinding()
	dir := t.TempDir()

	// Oversized raw record payload (>16 KiB) built through the real call builder must not classify as scan evidence.
	oversized := `{"record":{"view":"scan.summary","params":{"scan_ids":["` + strings.Repeat("a", 17*1024) + `"]}}}`
	oversizedInMem, _ := decodeProviderAndPersisted(t, oversized)

	negatives := []struct {
		name string
		args map[string]any
	}{
		{"generic query naming scan id", map[string]any{"query": "scan:sec-1"}},
		{"generic query naming scan_compare", map[string]any{"query": "scan_compare new_scan_id=sec-1"}},
		{"history search naming scan_summary", map[string]any{"history": map[string]any{"search": "scan_summary"}}},
		{"help for scan.summary", map[string]any{"record": map[string]any{"view": "help", "params": map[string]any{"view": "scan.summary"}}}},
		{"mixed record and query", map[string]any{"record": map[string]any{"view": "scan.compare"}, "query": "scan-1"}},
		{"unknown field inside record", map[string]any{"record": map[string]any{"view": "scan.summary", "extra": true}}},
		{"non-object params", map[string]any{"record": map[string]any{"view": "scan.summary", "params": "bad"}}},
		{"oversized raw record payload", oversizedInMem},
	}
	for _, tc := range negatives {
		t.Run(tc.name, func(t *testing.T) {
			if got := b.ToolKindForArgs("recall", tc.args); got != "recall" {
				t.Fatalf("ToolKindForArgs = %q, want recall (never scan)", got)
			}
			if got := b.TranscriptDietForToolArgs("recall", tc.args); got != evidence.TranscriptDietShapeBounded {
				t.Fatalf("TranscriptDietForToolArgs = %q, want shape_bounded", got)
			}
			rec := evidence.BuildEvidenceRecord(dir, "recall", tc.args, `{"hits":[{"path":"pkg/auth.go","snippet":"scan-2 complete"}]}`)
			if rec.Kind != "recall" || !rec.Survey {
				t.Fatalf("record = {Kind:%q Survey:%v}, want {recall true}", rec.Kind, rec.Survey)
			}
		})
	}
}
