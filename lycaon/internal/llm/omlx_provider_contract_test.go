package llm_test

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/hostos"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/credentials/credentialstest"
	"github.com/lycaon/lycaon/internal/llm/providers/anthropic"
	"github.com/lycaon/lycaon/internal/llm/providers/openaicompat"
	"github.com/lycaon/lycaon/internal/llm/providers/vertexexpress"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/internal/recall"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
)

// oMLX is a keyless local provider with typed model discovery.
func TestBundledProvidersIncludeOMLX(t *testing.T) {

	cfg, err := llm.LoadProviderConfig()
	testutil.FailErr(t, "llm.LoadProviderConfig failed", err)
	var omlx *llm.ProviderEntry
	for i := range cfg.Providers {
		if cfg.Providers[i].ID == "omlx" {
			omlx = &cfg.Providers[i]
			break
		}
	}
	if omlx == nil {
		t.Fatal("bundled providers missing omlx")
	}
	if omlx.BaseURL != "http://localhost:8000/v1" {
		t.Fatalf("base_url = %q, want http://localhost:8000/v1", omlx.BaseURL)
	}
	if omlx.APIKeyEnv != "" {
		t.Fatalf("api_key_env = %q, want keyless", omlx.APIKeyEnv)
	}
	if len(omlx.Platforms) != 1 || omlx.Platforms[0] != string(hostos.CatalogMacOS) {
		t.Fatalf("platforms = %#v, want [macos]", omlx.Platforms)
	}

	t.Setenv("LYCAON_TEST", "1")
	t.Cleanup(llm.SetHostProductPlatformForTest(string(hostos.CatalogMacOS)))

	catalog, err := llm.NewProviderCatalogAt(filepath.Join(t.TempDir(), "providers.local.yaml"))
	testutil.FailErr(t, "create provider catalog", err)
	testutil.FailErr(t, "add omlx provider", catalog.Put(*omlx))
	testutil.FailErr(t, "reload provider catalog", catalog.Reload())
	registry, err := llm.NewRegistry(t.Context(), catalog, credentialstest.Open(t, filepath.Join(t.TempDir(), "credential-vault.age")), nil)
	if err == nil {
		registry.SetOutboundSecretScreen(llm.NewModelSecretScreen(nil, nil))
	}
	testutil.FailErr(t, "llm.NewRegistry failed", err)

	if !registry.IsConfigured("omlx") {
		t.Fatal("expected keyless omlx to be configured without a key")
	}

	var meta *struct {
		toolCalls    bool
		requiresAuth bool
		platforms    []string
	}
	for _, p := range registry.List(t.Context()) {
		if p.ID == "omlx" {
			meta = &struct {
				toolCalls    bool
				requiresAuth bool
				platforms    []string
			}{toolCalls: p.Features.ToolCalls, requiresAuth: p.RequiresAPIKey, platforms: p.Platforms}
			break
		}
	}
	if meta == nil {
		t.Fatal("registry.List missing omlx on macos")
	}
	if meta.requiresAuth {
		t.Fatal("omlx should be keyless (requires_api_key=false)")
	}
	if !meta.toolCalls {
		t.Fatal("omlx should report tool-call capability (OpenAI-compatible driver)")
	}
	if len(meta.platforms) != 1 || meta.platforms[0] != string(hostos.CatalogMacOS) {
		t.Fatalf("list platforms = %#v, want [macos]", meta.platforms)
	}

	kinds := catalog.KindTemplates()
	foundKind := false
	for _, k := range kinds {
		if k.Kind == "omlx" {
			foundKind = true
			if len(k.Platforms) != 1 || k.Platforms[0] != string(hostos.CatalogMacOS) {
				t.Fatalf("kind platforms = %#v, want [macos]", k.Platforms)
			}
			break
		}
	}
	if !foundKind {
		t.Fatal("KindTemplates missing omlx on macos")
	}

	t.Cleanup(llm.SetHostProductPlatformForTest(string(hostos.CatalogLinux)))
	catalogLinux, err := llm.NewProviderCatalogAt(filepath.Join(t.TempDir(), "providers.local.yaml"))
	testutil.FailErr(t, "linux catalog", err)
	for _, k := range catalogLinux.KindTemplates() {
		if k.Kind == "omlx" {
			t.Fatal("KindTemplates must hide omlx on linux")
		}
	}
	regLinux, err := llm.NewRegistry(t.Context(), catalogLinux, credentialstest.Open(t, filepath.Join(t.TempDir(), "credential-vault.age")), nil)
	if err == nil {
		regLinux.SetOutboundSecretScreen(llm.NewModelSecretScreen(nil, nil))
	}
	testutil.FailErr(t, "linux registry", err)
	for _, p := range regLinux.List(t.Context()) {
		if p.ID == "omlx" {
			t.Fatal("List must hide omlx on linux")
		}
	}
}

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
	testutil.FailErr(t, "register fixture.compound_filter", reg.Register(recall.ViewSpec{
		Name:        "fixture.compound_filter",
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
			name: "stock scan.findings query",
			args: map[string]any{"record": map[string]any{
				"view": "scan.findings",
				"params": map[string]any{
					"scan_ids": []any{"scan-42"},
					"level":    "high",
					"limit":    25,
					"offset":   0,
				},
			}},
			isRecord: true,
		},
		{
			name: "compound nested fixture filter",
			args: map[string]any{"record": map[string]any{
				"view": "fixture.compound_filter",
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

					decodedArgs, truncated, malformed, outcome := providerwire.DecodeToolCallArguments(string(rawArgs), false, true)
					if truncated || malformed || outcome != providerwire.ToolArgsOutcomeObject {
						t.Fatalf("DecodeToolCallArguments failed: truncated=%v malformed=%v outcome=%s", truncated, malformed, outcome)
					}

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

			dupRaw := `{"record":{"view":"source.history","params":{"mode":"lines","mode":"diff"}}}`
			_, _, malformed, _ := providerwire.DecodeToolCallArguments(dupRaw, false, true)
			if !malformed {
				t.Fatal("providerwire.DecodeToolCallArguments accepted duplicate JSON keys")
			}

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
