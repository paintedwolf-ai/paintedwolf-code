package openaicompat

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/providerwire"
)

func TestOpenAICompatPreservesRawRecordWhitespaceAndEscapes(t *testing.T) {
	const limit = 16 * 1024
	const validRecord = `{"view":"source.history","params":{"mode":"lines","path":"a.go"}}`
	validRaw := `{"record":` + validRecord + `}`
	wsRaw := `{"record":{"view":"source.history","params":{` + strings.Repeat(" ", limit+128) + `"mode":"lines","path":"a.go"}}}`
	escRaw := `{"record":{"view":"source.history","params":{"mode":"lines","path":"` + strings.Repeat(`\u0061`, 3000) + `"}}}`

	for _, tc := range []struct {
		name     string
		raw      string
		wantOver bool
	}{
		{"valid-control", validRaw, false},
		{"oversized-whitespace", wsRaw, true},
		{"oversized-escapes", escRaw, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			call, _ := toolCallFromWireWithDiag(toolCallWire{
				ID:       "wire-" + tc.name,
				Type:     "function",
				Function: functionCallWire{Name: "recall", Arguments: tc.raw},
			}, false)
			if call.ArgsMalformed {
				t.Fatalf("unexpected malformed call: %+v", call)
			}
			sized, ok := call.Args["record"].(providerwire.RawSizedJSONObject)
			if !ok {
				t.Fatalf("expected RawSizedJSONObject, got %T", call.Args["record"])
			}
			norm, err := json.Marshal(sized)
			if err != nil {
				t.Fatalf("marshal normalized: %v", err)
			}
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
