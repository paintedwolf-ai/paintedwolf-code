package ollama

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
)

func TestOllamaRecallProjectionRoundTrip(t *testing.T) {
	cfg, err := toolschema.LoadSchemaDir(filepath.Join("..", "..", "..", "..", "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	testutil.FailErr(t, "load recall schema", err)
	meta, ok := cfg.ToolMeta("recall")
	if !ok {
		t.Fatal("recall schema missing")
	}
	projected := tools.ProjectProviderToolMeta(tools.ToolMeta{Name: "recall", Description: meta.Description, ArgsSchema: meta.ArgsSchema})
	wireTools := toolsToOllama([]tools.ToolMeta{projected})
	if len(wireTools) != 1 {
		t.Fatalf("unexpected ollama tools: %+v", wireTools)
	}
	rawSchema, err := json.Marshal(wireTools[0].Function.Parameters)
	testutil.FailErr(t, "marshal ollama schema", err)
	var wireSchema map[string]any
	testutil.FailErr(t, "unmarshal ollama schema", json.Unmarshal(rawSchema, &wireSchema))
	testutil.FailErr(t, "validate ollama root", tools.ValidateFunctionParametersRoot(wireSchema))

	calls := ollamaToolCallsToAPI([]ollamaToolCall{{
		Function: ollamaToolCallFunction{
			Name: "recall",
			Arguments: map[string]any{
				"record": map[string]any{
					"view":   "worker.history",
					"params": map[string]any{"worker": "scout", "limit": 10},
				},
			},
		},
	}})
	if len(calls) != 1 {
		t.Fatalf("unexpected calls: %+v", calls)
	}
	testutil.FailErr(t, "validate against ollama schema", tools.ValidateToolArgs(wireSchema, calls[0].Args))
	testutil.FailErr(t, "validate against host schema", tools.ValidateToolArgs(meta.ArgsSchema, calls[0].Args))

	// Duplicate keys in wire JSON must be rejected before lossy map decode.
	var dupCall ollamaToolCall
	testutil.FailErr(t, "unmarshal dup ollama call", json.Unmarshal([]byte(`{"function":{"name":"recall","arguments":{"record":{"view":"worker.history","view":"held.call"}}}}`), &dupCall))
	dupAPI := ollamaToolCallsToAPI([]ollamaToolCall{dupCall})
	if len(dupAPI) != 1 || !dupAPI[0].ArgsMalformed || dupAPI[0].Args != nil {
		t.Fatalf("ollama accepted duplicate keys: %+v", dupAPI)
	}
}

func TestOllamaPreservesRawRecordWhitespaceAndEscapes(t *testing.T) {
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
			raw := `{"function":{"name":"recall","arguments":` + tc.args + `}}`
			var wireCall ollamaToolCall
			testutil.FailErr(t, "unmarshal ollama call", json.Unmarshal([]byte(raw), &wireCall))
			calls := ollamaToolCallsToAPI([]ollamaToolCall{wireCall})
			if len(calls) != 1 || calls[0].ArgsMalformed {
				t.Fatalf("unexpected ollama calls: %+v", calls)
			}
			sized, ok := calls[0].Args["record"].(providerwire.RawSizedJSONObject)
			if !ok {
				t.Fatalf("expected RawSizedJSONObject, got %T", calls[0].Args["record"])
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
