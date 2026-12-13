package ollama

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
)

func TestOllamaRecallProjectionRoundTrip(t *testing.T) {
	cfg, err := toolschema.LoadSchemaDir(filepath.Join("..", "..", "..", "..", "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	testutil.FailErr(t, "load recall schema", err)
	meta, ok := cfg.ToolMeta(recall.ToolName)
	if !ok {
		t.Fatal("recall schema missing")
	}
	projected := tools.ProjectProviderToolMeta(tools.ToolMeta{Name: recall.ToolName, Description: meta.Description, ArgsSchema: meta.ArgsSchema})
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
			Name: recall.ToolName,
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
	recReq, err := recall.ParseAndValidateRecordArgs(calls[0].Args)
	testutil.FailErr(t, "parse record args", err)
	testutil.FailErr(t, "validate stock view", recall.NewStockRecordRegistry().ValidateRequest(*recReq))

	// Duplicate keys in wire JSON must be rejected before lossy map decode.
	var dupCall ollamaToolCall
	testutil.FailErr(t, "unmarshal dup ollama call", json.Unmarshal([]byte(`{"function":{"name":"recall","arguments":{"record":{"view":"worker.history","view":"held.call"}}}}`), &dupCall))
	dupAPI := ollamaToolCallsToAPI([]ollamaToolCall{dupCall})
	if len(dupAPI) != 1 || !dupAPI[0].ArgsMalformed || dupAPI[0].Args != nil {
		t.Fatalf("ollama accepted duplicate keys: %+v", dupAPI)
	}
}
