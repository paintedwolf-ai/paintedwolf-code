package vertexexpress

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestVertexExpressRejectsDuplicateToolCallKeysBeforeLossyDecode(t *testing.T) {
	raw := `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"recall","args":{"record":{"view":"source.history","params":{"mode":"lines","mode":"diff"}}}}}]}}]}`
	var resp vertexExpressResponse
	testutil.FailErr(t, "unmarshal vertex response", json.Unmarshal([]byte(raw), &resp))
	comp := mapVertexExpressResponse(&resp)
	if comp == nil || len(comp.ToolCalls) != 1 {
		t.Fatalf("unexpected completion: %+v", comp)
	}
	if !comp.ToolCalls[0].ArgsMalformed || comp.ToolCalls[0].Args != nil {
		t.Fatalf("vertexexpress accepted duplicate JSON keys: %+v", comp.ToolCalls[0])
	}
}

func TestVertexExpressPreservesRawRecordWhitespaceAndEscapes(t *testing.T) {
	const limit = 16 * 1024
	const validRecord = `{"view":"source.history","params":{"mode":"lines","path":"a.go"}}`
	validArgs := `{"record":` + validRecord + `}`
	wsArgs := `{"record":{"view":"source.history","params":{` + strings.Repeat(" ", limit+128) + `"mode":"lines","path":"a.go"}}}`
	escArgs := `{"record":{"view":"source.history","params":{"mode":"lines","path":"` + strings.Repeat(`\u0061`, 3000) + `"}}}`

	for _, tc := range []struct {
		name     string
		args     string
		wantOver bool
	}{
		{"valid-control", validArgs, false},
		{"oversized-whitespace", wsArgs, true},
		{"oversized-escapes", escArgs, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw := `{"candidates":[{"content":{"role":"model","parts":[{"functionCall":{"name":"recall","args":` + tc.args + `}}]}}]}`
			var resp vertexExpressResponse
			testutil.FailErr(t, "unmarshal vertex response", json.Unmarshal([]byte(raw), &resp))
			comp := mapVertexExpressResponse(&resp)
			if comp == nil || len(comp.ToolCalls) != 1 || comp.ToolCalls[0].ArgsMalformed {
				t.Fatalf("unexpected completion: %+v", comp)
			}
			sized, ok := comp.ToolCalls[0].Args["record"].(providerwire.RawSizedJSONObject)
			if !ok {
				t.Fatalf("expected RawSizedJSONObject, got %T", comp.ToolCalls[0].Args["record"])
			}
			norm, err := json.Marshal(sized)
			testutil.FailErr(t, "marshal normalized", err)
			if len(norm) > limit {
				t.Fatalf("normalized len = %d, want <= %d", len(norm), limit)
			}
			if tc.wantOver && sized.RawBytes <= limit {
				t.Fatalf("RawBytes = %d, want > %d", sized.RawBytes, limit)
			}
			if !tc.wantOver && sized.RawBytes != len(validRecord) {
				t.Fatalf("RawBytes = %d, want exact %d", sized.RawBytes, len(validRecord))
			}
		})
	}
}
