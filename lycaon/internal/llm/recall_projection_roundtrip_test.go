package llm_test

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/llm/providers/openaicompat"
	"github.com/lycaon/lycaon/internal/llm/providers/vertexexpress"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
)

func loadRecallToolMeta(t *testing.T) tools.ToolMeta {
	t.Helper()
	cfg, err := toolschema.LoadSchemaDir(filepath.Join("..", "..", "config", "packs", "painted-wolf", "platform", "tools", "schemas"))
	testutil.FailErr(t, "load recall schema", err)
	meta, ok := cfg.ToolMeta(recall.ToolName)
	if !ok {
		t.Fatal("recall schema missing from catalog")
	}
	return tools.ToolMeta{Name: recall.ToolName, Description: meta.Description, ArgsSchema: meta.ArgsSchema}
}

func newRoundTripRegistry(t *testing.T) *recall.RecordRegistry {
	t.Helper()
	reg := recall.NewStockRecordRegistry()
	testutil.FailErr(t, "register scan.findings", reg.Register(recall.ViewSpec{
		Name:        "scan.findings",
		Description: "Compound filter view exercising nested objects, arrays, numbers, and booleans.",
		ParamsSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"run_id":     map[string]any{"type": "string", "minLength": 1},
				"severities": map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"open_only":  map[string]any{"type": "boolean"},
				"limit":      map[string]any{"type": "integer", "minimum": 1, "maximum": 100},
				"filter": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"paths":    map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
						"verified": map[string]any{"type": "boolean"},
						"min_rank": map[string]any{"type": "number"},
					},
					"additionalProperties": false,
				},
			},
			"required":             []any{"run_id"},
			"additionalProperties": false,
		},
		CanonicalExample: map[string]any{"run_id": "scan-1", "open_only": true},
	}))
	return reg
}

func sampleRecallPayloads() []struct {
	name     string
	args     map[string]any
	isRecord bool
} {
	return []struct {
		name     string
		args     map[string]any
		isRecord bool
	}{
		{
			name:     "help list",
			args:     map[string]any{"record": map[string]any{"view": "help"}},
			isRecord: true,
		},
		{
			name:     "scoped help",
			args:     map[string]any{"record": map[string]any{"view": "help", "params": map[string]any{"view": "source.history"}}},
			isRecord: true,
		},
		{
			name: "source.history lines",
			args: map[string]any{"record": map[string]any{
				"view": "source.history",
				"params": map[string]any{
					"mode": "lines", "path": "server.go", "start_line": 10, "end_line": 40,
				},
			}},
			isRecord: true,
		},
		{
			name: "compound nested scan filter",
			args: map[string]any{"record": map[string]any{
				"view": "scan.findings",
				"params": map[string]any{
					"run_id":     "scan-42",
					"severities": []any{"high", "critical"},
					"open_only":  true,
					"limit":      25,
					"filter": map[string]any{
						"paths":    []any{"internal/auth/**", "pkg/api/**"},
						"verified": false,
						"min_rank": 7.5,
					},
				},
			}},
			isRecord: true,
		},
		{
			name: "evidence window continuation",
			args: map[string]any{
				"query": "handle:read#1",
				"window": map[string]any{
					"start_line":  1,
					"end_line":    100,
					"terms":       []any{"alpha", "beta"},
					"context":     2,
					"start_rune":  128,
					"body_digest": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
				},
			},
			isRecord: false,
		},
	}
}

func TestRecallProviderProjectionRoundTrips(t *testing.T) {
	fullMeta := loadRecallToolMeta(t)
	projectedMeta := tools.ProjectProviderToolMeta(fullMeta)
	testutil.FailErr(t, "projected root schema", tools.ValidateFunctionParametersRoot(projectedMeta.ArgsSchema))

	reg := newRoundTripRegistry(t)

	// Project through OpenAI-compatible, Anthropic, and Vertex Express adapters
	// after the mandatory tools.ProjectProviderToolMeta gate.
	openaiTools := openaicompat.ProjectTools([]tools.ToolMeta{projectedMeta})
	if len(openaiTools) != 1 || openaiTools[0].Function == nil {
		t.Fatalf("openaicompat.ProjectTools returned %+v", openaiTools)
	}
	anthropicTools := anthropic.ProjectTools([]tools.ToolMeta{projectedMeta})
	if len(anthropicTools) != 1 {
		t.Fatalf("anthropic.ProjectTools returned %+v", anthropicTools)
	}
	vertexTools := vertexexpress.ProjectTools([]tools.ToolMeta{projectedMeta})
	if len(vertexTools) != 1 {
		t.Fatalf("vertexexpress.ProjectTools returned %+v", vertexTools)
	}

	// Extract wire-serialized parameter schemas from each adapter to verify
	// strict-schema JSON round-trip preserves nested types and closed record envelope.
	adapterSchemas := map[string]map[string]any{
		"provider_projection": projectedMeta.ArgsSchema,
		"openaicompat":        mustRoundTripSchemaMap(t, openaiTools[0].Function.Parameters),
		"anthropic":           mustExtractFieldMap(t, anthropicTools[0], "input_schema"),
		"vertexexpress":       mustExtractVertexParameters(t, vertexTools[0]),
	}

	for adapter, wireSchema := range adapterSchemas {
		t.Run(adapter, func(t *testing.T) {
			testutil.FailErr(t, "wire root schema", tools.ValidateFunctionParametersRoot(wireSchema))
			for _, tc := range sampleRecallPayloads() {
				t.Run(tc.name, func(t *testing.T) {
					rawArgs, err := json.Marshal(tc.args)
					testutil.FailErr(t, "marshal args", err)

					// Round-trip through providerwire tool call decoder.
					decodedArgs, truncated, malformed, outcome := providerwire.DecodeToolCallArguments(string(rawArgs), false, true)
					if truncated || malformed || outcome != providerwire.ToolArgsOutcomeObject {
						t.Fatalf("DecodeToolCallArguments failed: truncated=%v malformed=%v outcome=%s", truncated, malformed, outcome)
					}

					// Validate against provider wire schema AND full host schema.
					testutil.FailErr(t, "validate against wire schema", tools.ValidateToolArgs(wireSchema, decodedArgs))
					testutil.FailErr(t, "validate against host schema", tools.ValidateToolArgs(fullMeta.ArgsSchema, decodedArgs))

					if tc.isRecord {
						recReq, err := recall.ParseAndValidateRecordArgs(decodedArgs)
						testutil.FailErr(t, "parse record args", err)
						testutil.FailErr(t, "validate record view", reg.ValidateRequest(*recReq))
					} else {
						testutil.FailErr(t, "validate selector exclusivity", recall.ValidateSelectorExclusivity(decodedArgs))
					}
				})
			}

			// Verify duplicate JSON keys are rejected at the providerwire decoder boundary.
			dupRaw := `{"record":{"view":"source.history","params":{"mode":"lines","mode":"diff"}}}`
			_, _, malformed, _ := providerwire.DecodeToolCallArguments(dupRaw, false, true)
			if !malformed {
				t.Fatal("providerwire.DecodeToolCallArguments accepted duplicate JSON keys")
			}

			// Verify Anthropic ContentBlock rejects duplicate JSON keys before lossy map decode.
			var block anthropic.ContentBlock
			testutil.FailErr(t, "unmarshal anthropic dup tool_use", json.Unmarshal([]byte(`{"type":"tool_use","id":"tu_1","name":"recall","input":`+dupRaw+`}`), &block))
			if !block.InputMalformed || block.Input != nil {
				t.Fatalf("anthropic ContentBlock accepted duplicate JSON keys: %+v", block)
			}
		})
	}
}

func mustRoundTripSchemaMap(t *testing.T, v any) map[string]any {
	t.Helper()
	b, err := json.Marshal(v)
	testutil.FailErr(t, "marshal schema", err)
	var out map[string]any
	testutil.FailErr(t, "unmarshal schema", json.Unmarshal(b, &out))
	return out
}

func mustExtractFieldMap(t *testing.T, v any, field string) map[string]any {
	t.Helper()
	m := mustRoundTripSchemaMap(t, v)
	sub, ok := m[field].(map[string]any)
	if !ok {
		t.Fatalf("missing map field %q in %v", field, m)
	}
	return sub
}

func mustExtractVertexParameters(t *testing.T, v any) map[string]any {
	t.Helper()
	m := mustRoundTripSchemaMap(t, v)
	decls, ok := m["functionDeclarations"].([]any)
	if !ok || len(decls) != 1 {
		t.Fatalf("unexpected vertex declarations: %v", m)
	}
	decl, ok := decls[0].(map[string]any)
	if !ok {
		t.Fatalf("unexpected vertex declaration entry: %v", decls[0])
	}
	params, ok := decl["parameters"].(map[string]any)
	if !ok {
		t.Fatalf("missing vertex parameters: %v", decl)
	}
	return params
}
