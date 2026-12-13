package anthropic

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestAnthropicPreservesRawRecordWhitespaceAndEscapes(t *testing.T) {
	const limit = 16 * 1024
	const validRecord = `{"view":"source.history","params":{"mode":"lines","path":"a.go"}}`
	validInput := `{"record":` + validRecord + `}`
	wsInput := `{"record":{"view":"source.history","params":{` + strings.Repeat(" ", limit+128) + `"mode":"lines","path":"a.go"}}}`
	escInput := `{"record":{"view":"source.history","params":{"mode":"lines","path":"` + strings.Repeat(`\u0061`, 3000) + `"}}}`

	for _, tc := range []struct {
		name     string
		input    string
		wantOver bool
	}{
		{"valid-control", validInput, false},
		{"oversized-whitespace", wsInput, true},
		{"oversized-escapes", escInput, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rawResp := `{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"recall","input":` + tc.input + `}]}`
			var resp Response
			testutil.FailErr(t, "unmarshal anthropic response", json.Unmarshal([]byte(rawResp), &resp))
			comp, err := mapAnthropicResponse(&resp)
			testutil.FailErr(t, "map anthropic response", err)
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
