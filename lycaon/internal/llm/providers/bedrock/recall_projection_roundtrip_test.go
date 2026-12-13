package bedrock

import (
	"encoding/json"
	"path/filepath"
	"testing"

	brtypes "github.com/aws/aws-sdk-go-v2/service/bedrockruntime/types"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
)

func TestBedrockRecallProjectionRoundTrip(t *testing.T) {
	cfg, err := toolschema.LoadSchemaDir(filepath.Join("..", "..", "..", "..", "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	testutil.FailErr(t, "load recall schema", err)
	meta, ok := cfg.ToolMeta(recall.ToolName)
	if !ok {
		t.Fatal("recall schema missing")
	}
	projected := tools.ProjectProviderToolMeta(tools.ToolMeta{Name: recall.ToolName, Description: meta.Description, ArgsSchema: meta.ArgsSchema})
	tcfg := bedrockToolConfig([]tools.ToolMeta{projected})
	if tcfg == nil || len(tcfg.Tools) != 1 {
		t.Fatalf("unexpected bedrock tool config: %+v", tcfg)
	}
	spec, ok := tcfg.Tools[0].(*brtypes.ToolMemberToolSpec)
	if !ok {
		t.Fatalf("unexpected bedrock tool type: %T", tcfg.Tools[0])
	}
	inputSchema, ok := spec.Value.InputSchema.(*brtypes.ToolInputSchemaMemberJson)
	if !ok {
		t.Fatalf("unexpected input schema type: %T", spec.Value.InputSchema)
	}
	rawSchema, err := inputSchema.Value.MarshalSmithyDocument()
	testutil.FailErr(t, "marshal bedrock schema", err)
	var wireSchema map[string]any
	testutil.FailErr(t, "unmarshal bedrock schema", json.Unmarshal(rawSchema, &wireSchema))
	testutil.FailErr(t, "validate bedrock root", tools.ValidateFunctionParametersRoot(wireSchema))

	args := map[string]any{
		"record": map[string]any{
			"view": "source.history",
			"params": map[string]any{
				"mode": "lines", "path": "server.go", "start_line": 1, "end_line": 20,
			},
		},
	}
	testutil.FailErr(t, "validate against bedrock schema", tools.ValidateToolArgs(wireSchema, args))
	recReq, err := recall.ParseAndValidateRecordArgs(args)
	testutil.FailErr(t, "parse record args", err)
	testutil.FailErr(t, "validate stock view", recall.NewStockRecordRegistry().ValidateRequest(*recReq))

	// Duplicate keys in a raw Smithy document must be rejected before lossy map decode.
	rawDup := rawJSONDocument(`{"record":{"view":"source.history","params":{"mode":"lines","mode":"diff"}}}`)
	dupArgs, malformed := decodeDocumentArgs(rawDup)
	if !malformed || dupArgs != nil {
		t.Fatalf("bedrock accepted duplicate keys: args=%v malformed=%v", dupArgs, malformed)
	}
}

type rawJSONDocument string

func (d rawJSONDocument) UnmarshalSmithyDocument(v any) error { return json.Unmarshal([]byte(d), v) }
func (d rawJSONDocument) MarshalSmithyDocument() ([]byte, error) { return []byte(d), nil }
