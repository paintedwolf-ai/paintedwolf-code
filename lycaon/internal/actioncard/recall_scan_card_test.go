package actioncard_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/actioncard"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestRecallScanActionCardSurvivesRawInMemoryAndPostPersistence(t *testing.T) {
	cases := []struct {
		rawArgs   string
		wantLabel string
		wantNoun  string
	}{
		{`{"record":{"view":"scan.list","params":{"limit":10}}}`, "Scan list", "scan"},
		{`{"record":{"view":"scan.summary","params":{"scan_ids":["scan-1"]}}}`, "Scan results", "scan"},
		{`{"record":{"view":"scan.findings","params":{"scan_ids":["scan-1"]}}}`, "Scan findings", "scan"},
		{`{"record":{"view":"scan.compare","params":{"new_scan_id":"scan-2"}}}`, "Compare scans", "scan"},
	}

	for _, tc := range cases {
		var buf strings.Builder
		buf.WriteString(tc.rawArgs)
		calls := providerwire.CollectToolCalls(map[int]*providerwire.StreamTool{
			0: {ID: "call-1", Name: "recall", Args: buf},
		}, false, true)
		if len(calls) != 1 || calls[0].ArgsTruncated || calls[0].ArgsMalformed {
			t.Fatalf("CollectToolCalls(%s) = %+v", tc.rawArgs, calls)
		}
		rawInMem := calls[0].Args
		if _, wrapped := rawInMem["record"].(interface{ RawJSONObject() (map[string]any, int) }); !wrapped {
			t.Fatalf("expected RawSizedJSONObject wrapper on %s, got %T", tc.rawArgs, rawInMem["record"])
		}
		wireBytes, err := json.Marshal(rawInMem)
		testutil.FailErr(t, "marshal args", err)
		var persisted map[string]any
		testutil.FailErr(t, "unmarshal args", json.Unmarshal(wireBytes, &persisted))

		for _, mode := range []struct {
			name string
			args map[string]any
		}{
			{"raw_in_memory", rawInMem},
			{"post_persistence", persisted},
		} {
			callCard := actioncard.ForCall(api.ToolCall{Name: "recall", Args: mode.args})
			if callCard == nil || callCard.Label != tc.wantLabel || callCard.Ran.Noun != tc.wantNoun {
				t.Fatalf("%s ForCall(%s) = %+v, want label=%q noun=%q", mode.name, tc.rawArgs, callCard, tc.wantLabel, tc.wantNoun)
			}
			resCard := actioncard.ForResult(actioncard.ResultInput{
				Result: api.ToolResult{Tool: "recall", ToolArgs: mode.args},
			})
			if resCard == nil || resCard.Label != tc.wantLabel || resCard.Ran.Noun != tc.wantNoun {
				t.Fatalf("%s ForResult(%s) = %+v, want label=%q noun=%q", mode.name, tc.rawArgs, resCard, tc.wantLabel, tc.wantNoun)
			}
		}
	}

	// Negative control: mixed/malformed selector keeps ordinary recall query noun.
	mixed := map[string]any{"record": map[string]any{"view": "scan.compare"}, "query": "scan-1"}
	mixedCard := actioncard.ForCall(api.ToolCall{Name: "recall", Args: mixed})
	if mixedCard == nil || mixedCard.Ran.Noun != "query" {
		t.Fatalf("mixed selector card = %+v, want noun=query", mixedCard)
	}
}
