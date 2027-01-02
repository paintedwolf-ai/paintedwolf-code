package toolreach_test

import (
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/toolvocab"
	"github.com/lycaon/lycaon/internal/toolvocab/toolvocabtest"
)

// probeSchemas declares a schema with nested arguments and a narrowed enum.
func probeSchemas(t *testing.T) (*toolvocab.Catalog, map[string]any) {
	t.Helper()
	text := map[string]any{"type": "string"}
	number := map[string]any{"type": "integer"}
	flag := map[string]any{"type": "boolean"}
	schemas := toolschema.ConfigFromEntries(map[string]toolschema.Entry{
		"command": {
			Description: "Run command",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"capability_request": map[string]any{"type": "object", "properties": map[string]any{
						"loopback_connect": map[string]any{"type": "object", "properties": map[string]any{
							"ports": map[string]any{"type": "array", "items": number},
						}},
					}},
					"conditions": map[string]any{"type": "array", "items": map[string]any{"type": "object", "properties": map[string]any{
						"handles":    map[string]any{"type": "array", "items": text},
						"kind":       map[string]any{"type": "string", "enum": []any{"process_done", "http_ready"}},
						"method":     text,
						"port":       number,
						"status_max": number,
						"status_min": number,
						"url":        text,
					}}},
					"reason":         text,
					"resume":         flag,
					"timeout_ms":     number,
					"until_complete": flag,
				},
			},
		},
	})
	cat, err := toolvocab.NewCatalog(schemas, []sandbox.ToolProfile{{ID: "p", Tools: map[string]bool{"command": true}}}, toolvocab.Provenance{})
	testutil.FailErr(t, "catalog", err)
	return cat, toolschema.ProjectArgsSchema(schemas.Tools["command"].Schema)
}

func TestCallTextPreservesExactTypesAndRoundTripsAgainstProjectedSchema(t *testing.T) {
	catalog, projected := probeSchemas(t)
	origArgs := map[string]any{
		"capability_request": map[string]any{
			"loopback_connect": map[string]any{
				"ports": []any{int64(8080)},
			},
		},
		"conditions": []any{
			map[string]any{
				"handles": []any{"cmd-docker-1", "cmd-docker-2"},
				"kind":    "process_done",
			},
			map[string]any{
				"kind":       "http_ready",
				"method":     "GET",
				"port":       int64(8080),
				"status_max": int64(299),
				"status_min": int64(200),
				"url":        "http://127.0.0.1:8080/health",
			},
		},
		"reason":         "awaiting \"api\"\nstage 1\\2\t`ok`",
		"resume":         false,
		"timeout_ms":     int64(1800000),
		"until_complete": true,
	}

	complete := toolreach.Call{Tool: "command", Args: origArgs}
	rendered := complete.Text()
	wantText := "`command(" +
		"capability_request.loopback_connect.ports=[8080], " +
		"conditions=[{\"handles\": [\"cmd-docker-1\", \"cmd-docker-2\"], \"kind\": \"process_done\"}, {\"kind\": \"http_ready\", \"method\": \"GET\", \"port\": 8080, \"status_max\": 299, \"status_min\": 200, \"url\": \"http://127.0.0.1:8080/health\"}], " +
		"reason=\"awaiting \\\"api\\\"\\nstage 1\\\\2\\t\\u0060ok\\u0060\", " +
		"resume=false, " +
		"timeout_ms=1800000, " +
		"until_complete=true" +
		")`"
	if rendered != wantText {
		t.Fatalf("Call.Text() =\n%s\nwant:\n%s", rendered, wantText)
	}

	parsed := toolvocabtest.ParseCallExamples(catalog, rendered)
	if len(parsed) != 1 {
		t.Fatalf("expected 1 parsed call example, got %d (%+v)", len(parsed), parsed)
	}
	ex := parsed[0]
	if ex.HasEllipsis || ex.HasPlaceholder {
		t.Fatalf("complete call example unexpectedly marked partial/placeholder: %+v", ex)
	}
	if !reflect.DeepEqual(ex.Args, origArgs) {
		t.Fatalf("parsed args =\n%#v\nwant:\n%#v", ex.Args, origArgs)
	}
	if issues := toolvocabtest.ValidateCallExample(ex, projected); len(issues) > 0 {
		t.Fatalf("ValidateCallExample issues: %+v", issues)
	}
	if err := tools.ValidateToolArgs(projected, ex.Args); err != nil {
		t.Fatalf("ValidateToolArgs failed on round-tripped args: %v", err)
	}

	req := toolreach.Offered([]string{"command"}).WithSchemas(map[string]map[string]any{"command": projected})
	if _, ok := req.Sequence(t.Context(), complete); !ok {
		t.Fatal("expected admitted condition call to succeed in Sequence")
	}
	prunedCondCall := toolreach.Call{
		Tool: "command",
		Args: map[string]any{"conditions": []any{map[string]any{"kind": "port_ready", "port": 8080}}},
	}
	if _, ok := req.Sequence(t.Context(), prunedCondCall); ok {
		t.Fatal("expected pruned port_ready condition kind to fail closed in Sequence")
	}
}

func TestCallTextDeterministicEmptyContainersNumericVariantsAndPartialCalls(t *testing.T) {
	customSchemas := toolschema.ConfigFromEntries(map[string]toolschema.Entry{
		"command": {
			Description: "Run command",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command":            map[string]any{"type": "string"},
					"capability_request": map[string]any{"type": "object", "properties": map[string]any{"process_control": map[string]any{"type": "object"}}},
					"env":                map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}},
					"tags":               map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
					"timeout_ms":         map[string]any{"type": "integer"},
					"verification":       map[string]any{"type": "boolean"},
				},
				"required": []any{"command"},
			},
		},
	})
	projSchema := toolschema.ProjectArgsSchema(customSchemas.Tools["command"].Schema)
	cat, err := toolvocab.NewCatalog(customSchemas, []sandbox.ToolProfile{{ID: "p", Tools: map[string]bool{"command": true}}}, toolvocab.Provenance{})
	testutil.FailErr(t, "catalog", err)

	completeEmptyContainers := toolreach.Call{
		Tool: "command",
		Args: map[string]any{
			"capability_request": map[string]any{"process_control": map[string]any{}},
			"command":            "ls \"a b\"",
			"env":                map[string]any{"Z_VAR": "last", "A_VAR": "first"},
			"tags":               []any{},
			"timeout_ms":         float64(1000000),
			"verification":       true,
		},
	}
	gotText := completeEmptyContainers.Text()
	wantText := "`command(capability_request.process_control={}, command=\"ls \\\"a b\\\"\", env={\"A_VAR\": \"first\", \"Z_VAR\": \"last\"}, tags=[], timeout_ms=1000000, verification=true)`"
	if gotText != wantText {
		t.Fatalf("Call.Text() =\n%s\nwant:\n%s", gotText, wantText)
	}

	parsed := toolvocabtest.ParseCallExamples(cat, gotText)
	if len(parsed) != 1 || parsed[0].HasEllipsis {
		t.Fatalf("parsed = %+v, want 1 complete call", parsed)
	}
	wantNormalized := map[string]any{
		"capability_request": map[string]any{"process_control": map[string]any{}},
		"command":            "ls \"a b\"",
		"env":                map[string]any{"A_VAR": "first", "Z_VAR": "last"},
		"tags":               []any{},
		"timeout_ms":         int64(1000000),
		"verification":       true,
	}
	if !reflect.DeepEqual(parsed[0].Args, wantNormalized) {
		t.Fatalf("round-tripped args = %#v, want %#v", parsed[0].Args, wantNormalized)
	}
	if issues := toolvocabtest.ValidateCallExample(parsed[0], projSchema); len(issues) > 0 {
		t.Fatalf("ValidateCallExample issues: %+v", issues)
	}

	typedVariants := toolreach.Call{
		Tool:    "command",
		Partial: true,
		Args: map[string]any{
			"a_int":     42,
			"b_uint":    uint64(99),
			"c_num":     json.Number("12345"),
			"d_float":   1.5,
			"e_strs":    []string{"x", "y"},
			"f_ints":    []int{1, 2},
			"g_str_map": map[string]string{"b": "2", "a": "1"},
			"h_nil":     nil,
		},
	}
	partialText := typedVariants.Text()
	wantPartial := "`command(a_int=42, b_uint=99, c_num=12345, d_float=1.5, e_strs=[\"x\", \"y\"], f_ints=[1, 2], g_str_map.a=\"1\", g_str_map.b=\"2\", h_nil=null, …)`"
	if partialText != wantPartial {
		t.Fatalf("partial Call.Text() =\n%s\nwant:\n%s", partialText, wantPartial)
	}
	parsedPartial := toolvocabtest.ParseCallExamples(cat, partialText)
	if len(parsedPartial) != 1 || !parsedPartial[0].HasEllipsis {
		t.Fatalf("expected partial call to preserve ellipsis marker, got %+v", parsedPartial)
	}

	barePartial := (toolreach.Call{Tool: "command", Partial: true}).Text()
	if barePartial != "`command(…)`" || !strings.Contains(barePartial, "…") {
		t.Fatalf("bare partial = %q, want `command(…)`", barePartial)
	}
}

func TestCallTextPreservesTypedSlicesMapsStructsAndExactInt64(t *testing.T) {
	stockCat, projected := probeSchemas(t)

	typed := toolreach.Call{
		Tool: "command",
		Args: map[string]any{
			"capability_request": map[string]any{
				"loopback_connect": map[string]any{"ports": [1]int32{8080}},
			},
			"conditions": []map[string]any{
				{"kind": "process_done", "handles": []string{"cmd-1"}},
				{"kind": "http_ready", "url": "http://127.0.0.1:8080/ready", "port": uint16(8080)},
			},
			"timeout_ms":     int64(60000),
			"until_complete": true,
		},
	}
	typedText := typed.Text()
	wantTyped := "`command(capability_request.loopback_connect.ports=[8080], conditions=[{\"handles\": [\"cmd-1\"], \"kind\": \"process_done\"}, {\"kind\": \"http_ready\", \"port\": 8080, \"url\": \"http://127.0.0.1:8080/ready\"}], timeout_ms=60000, until_complete=true)`"
	if typedText != wantTyped {
		t.Fatalf("typed call Call.Text() =\n%s\nwant:\n%s", typedText, wantTyped)
	}
	parsedTyped := toolvocabtest.ParseCallExamples(stockCat, typedText)
	if len(parsedTyped) != 1 || parsedTyped[0].HasEllipsis {
		t.Fatalf("parsed typed call = %+v", parsedTyped)
	}
	if issues := toolvocabtest.ValidateCallExample(parsedTyped[0], projected); len(issues) > 0 {
		t.Fatalf("ValidateCallExample on typed call failed: %+v", issues)
	}
	typedReq := toolreach.Offered([]string{"command"}).WithSchemas(map[string]map[string]any{"command": projected})
	if _, ok := typedReq.Sequence(t.Context(), typed); !ok {
		t.Fatal("Sequence rejected admitted []map[string]any conditions")
	}
	prunedTyped := toolreach.Call{
		Tool: "command",
		Args: map[string]any{"conditions": []map[string]any{{"kind": "port_ready", "port": 8080}}},
	}
	if _, ok := typedReq.Sequence(t.Context(), prunedTyped); ok {
		t.Fatal("Sequence admitted pruned port_ready inside []map[string]any")
	}

	customSchemas := toolschema.ConfigFromEntries(map[string]toolschema.Entry{
		"command": {
			Description: "Run command",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command": map[string]any{"type": "string"},
					"counts":  map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "integer"}},
					"flags":   map[string]any{"type": "array", "items": map[string]any{"type": "boolean"}},
					"offset":  map[string]any{"type": "integer"},
					"toggles": map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "boolean"}},
				},
				"required": []any{"command"},
			},
		},
	})
	projCmd := toolschema.ProjectArgsSchema(customSchemas.Tools["command"].Schema)
	cmdCat, err := toolvocab.NewCatalog(customSchemas, []sandbox.ToolProfile{{ID: "p", Tools: map[string]bool{"command": true}}}, toolvocab.Provenance{})
	testutil.FailErr(t, "cmd catalog", err)

	boolAndIntCall := toolreach.Call{
		Tool: "command",
		Args: map[string]any{
			"command": "ls",
			"counts":  map[string]int{"B": 2, "A": 1},
			"flags":   []bool{true, false},
			"offset":  int64(9007199254740993),
			"toggles": map[string]bool{"strict": true, "verbose": false},
		},
	}
	gotBoolText := boolAndIntCall.Text()
	wantBoolText := "`command(command=\"ls\", counts={\"A\": 1, \"B\": 2}, flags=[true, false], offset=9007199254740993, toggles.strict=true, toggles.verbose=false)`"
	if gotBoolText != wantBoolText {
		t.Fatalf("bool/int Call.Text() =\n%s\nwant:\n%s", gotBoolText, wantBoolText)
	}
	parsedCmd := toolvocabtest.ParseCallExamples(cmdCat, gotBoolText)
	if len(parsedCmd) != 1 || parsedCmd[0].HasEllipsis {
		t.Fatalf("parsed bool/int call = %+v", parsedCmd)
	}
	wantCmdArgs := map[string]any{
		"command": "ls",
		"counts":  map[string]any{"A": int64(1), "B": int64(2)},
		"flags":   []any{true, false},
		"offset":  int64(9007199254740993),
		"toggles": map[string]any{"strict": true, "verbose": false},
	}
	if !reflect.DeepEqual(parsedCmd[0].Args, wantCmdArgs) {
		t.Fatalf("round-tripped bool/int args =\n%#v\nwant:\n%#v", parsedCmd[0].Args, wantCmdArgs)
	}
	if issues := toolvocabtest.ValidateCallExample(parsedCmd[0], projCmd); len(issues) > 0 {
		t.Fatalf("ValidateCallExample on bool/int call failed: %+v", issues)
	}
	testExtraJSONAuthorityBranches(t, cmdCat)
}

func testExtraJSONAuthorityBranches(t *testing.T, cmdCat *toolvocab.Catalog) {
	t.Helper()
	type customKey string
	type extraCfg struct {
		Mode  string `json:"mode"`
		Limit int64  `json:"limit"`
	}
	ptrNum := int8(-7)
	var nilPtr *int
	var nilSlice []bool
	var nilMap map[string]int
	extraPartial := toolreach.Call{
		Tool:    "command",
		Partial: true,
		Args: map[string]any{
			"a_ptr":       &ptrNum,
			"b_nil_ptr":   nilPtr,
			"c_nil_slice": nilSlice,
			"d_nil_map":   nilMap,
			"e_f32":       float32(2.5),
			"f_custom":    map[customKey]bool{"Z": false, "A": true},
			"g_struct":    extraCfg{Mode: "fast", Limit: 9007199254740993},
			"h_raw":       json.RawMessage(`{"k":"v"}`),
		},
	}
	gotExtra := extraPartial.Text()
	wantExtra := "`command(a_ptr=-7, b_nil_ptr=null, c_nil_slice=null, d_nil_map=null, e_f32=2.5, f_custom={\"A\": true, \"Z\": false}, g_struct.limit=9007199254740993, g_struct.mode=\"fast\", h_raw.k=\"v\", …)`"
	if gotExtra != wantExtra {
		t.Fatalf("extra partial Call.Text() =\n%s\nwant:\n%s", gotExtra, wantExtra)
	}
	parsedExtra := toolvocabtest.ParseCallExamples(cmdCat, gotExtra)
	if len(parsedExtra) != 1 || !parsedExtra[0].HasEllipsis {
		t.Fatalf("expected extra partial call to remain partial, got %+v", parsedExtra)
	}

	fallbackPartial := toolreach.Call{
		Tool:    "command",
		Partial: true,
		Args:    map[string]any{"command": "ls", "nan": math.NaN()},
	}
	if got := fallbackPartial.Text(); got != "`command(command=\"ls\", nan=\"NaN\", …)`" {
		t.Fatalf("fallback Call.Text() = %q", got)
	}
}

func TestCallTextByteSliceMatchesStandardJSONRepresentation(t *testing.T) {
	customSchemas := toolschema.ConfigFromEntries(map[string]toolschema.Entry{
		"command": {
			Description: "Run command",
			Schema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"command": map[string]any{"type": "string"},
					"payload": map[string]any{"type": "string", "enum": []any{"b2s=", "bm9wZQ=="}},
				},
				"required": []any{"command", "payload"},
			},
		},
	})
	projSchema := toolschema.ProjectArgsSchema(customSchemas.Tools["command"].Schema)
	cat, err := toolvocab.NewCatalog(customSchemas, []sandbox.ToolProfile{{ID: "p", Tools: map[string]bool{"command": true}}}, toolvocab.Provenance{})
	testutil.FailErr(t, "catalog", err)

	origArgs := map[string]any{
		"command": "printf",
		"payload": []byte("ok"),
	}
	rawJSON, err := json.Marshal(origArgs)
	testutil.FailErr(t, "marshal origArgs", err)
	var origJSONArgs map[string]any
	testutil.FailErr(t, "unmarshal origArgs", json.Unmarshal(rawJSON, &origJSONArgs))

	call := toolreach.Call{Tool: "command", Args: origArgs}
	rendered := call.Text()
	wantRendered := "`command(command=\"printf\", payload=\"b2s=\")`"
	if rendered != wantRendered || strings.Contains(rendered, "[111, 107]") {
		t.Fatalf("Call.Text() = %s, want %s", rendered, wantRendered)
	}

	parsed := toolvocabtest.ParseCallExamples(cat, rendered)
	if len(parsed) != 1 || parsed[0].HasEllipsis || parsed[0].HasPlaceholder {
		t.Fatalf("expected 1 complete parsed example, got %+v", parsed)
	}
	if !reflect.DeepEqual(parsed[0].Args, origJSONArgs) {
		t.Fatalf("parsed args = %#v, want standard JSON representation %#v", parsed[0].Args, origJSONArgs)
	}
	if issues := toolvocabtest.ValidateCallExample(parsed[0], projSchema); len(issues) > 0 {
		t.Fatalf("ValidateCallExample issues on byte-slice call: %+v", issues)
	}
	if err := tools.ValidateToolArgs(projSchema, parsed[0].Args); err != nil {
		t.Fatalf("ValidateToolArgs failed on byte-slice call: %v", err)
	}

	req := toolreach.Offered([]string{"command"}).WithSchemas(map[string]map[string]any{"command": projSchema})
	if _, ok := req.Sequence(t.Context(), call); !ok {
		t.Fatal("Sequence rejected admitted []byte(\"ok\") string enum value \"b2s=\"")
	}
	rejected := toolreach.Call{Tool: "command", Args: map[string]any{"command": "printf", "payload": []byte("other")}}
	if _, ok := req.Sequence(t.Context(), rejected); ok {
		t.Fatal("Sequence admitted unpermitted []byte(\"other\") string enum value")
	}
}
