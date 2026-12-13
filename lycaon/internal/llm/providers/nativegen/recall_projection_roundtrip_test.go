package nativegen

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestNativegenRecallProjectionRoundTrip(t *testing.T) {
	cfg, err := toolschema.LoadSchemaDir(filepath.Join("..", "..", "..", "..", "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	testutil.FailErr(t, "load recall schema", err)
	meta, ok := cfg.ToolMeta(recall.ToolName)
	if !ok {
		t.Fatal("recall schema missing")
	}
	projected := tools.ProjectProviderToolMeta(tools.ToolMeta{Name: recall.ToolName, Description: meta.Description, ArgsSchema: meta.ArgsSchema})
	render, err := prepareRender(modelcall.CompletionRequest{
		Tools:    []tools.ToolMeta{projected},
		Messages: []api.Message{{Role: api.MessageRoleUser, Content: "Check workflow review"}},
	})
	testutil.FailErr(t, "prepareRender", err)
	if len(render.Tools) != 1 {
		t.Fatalf("unexpected nativegen tools: %+v", render.Tools)
	}
	rawSchema, err := json.Marshal(render.Tools[0].Function.Parameters)
	testutil.FailErr(t, "marshal nativegen schema", err)
	var wireSchema map[string]any
	testutil.FailErr(t, "unmarshal nativegen schema", json.Unmarshal(rawSchema, &wireSchema))
	testutil.FailErr(t, "validate nativegen root", tools.ValidateFunctionParametersRoot(wireSchema))

	args := map[string]any{
		"record": map[string]any{
			"view":   "workflow.review",
			"params": map[string]any{"view": "subject", "assignment_id": "asg-1"},
		},
	}
	testutil.FailErr(t, "validate against nativegen schema", tools.ValidateToolArgs(wireSchema, args))
	recReq, err := recall.ParseAndValidateRecordArgs(args)
	testutil.FailErr(t, "parse record args", err)
	testutil.FailErr(t, "validate stock view", recall.NewStockRecordRegistry().ValidateRequest(*recReq))

	// Duplicate keys in nativegen tool arguments must be rejected before lossy decode.
	if _, err := parseArguments(`{"record":{"view":"workflow.review","params":{"view":"summary","view":"subject"}}}`); err == nil {
		t.Fatal("nativegen parseArguments accepted duplicate keys")
	}
}
