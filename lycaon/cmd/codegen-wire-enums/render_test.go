package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestConstNaming(t *testing.T) {
	e := EnumDef{Name: "EventTopic", GoConstPrefix: "EventTopic", Values: []EnumValue{
		{ID: "llm", Go: "LLM"},
		{ID: "model_policy"},
	}}
	n, err := e.constName(e.Values[0])
	if err != nil || n != "EventTopicLLM" {
		t.Fatalf("llm → %q %v", n, err)
	}
	n, err = e.constName(e.Values[1])
	if err != nil || n != "EventTopicModelPolicy" {
		t.Fatalf("model_policy → %q %v", n, err)
	}

	bucket := EnumDef{Name: "LocalDataBucketId", GoConstPrefix: "LocalDataBucket", Values: []EnumValue{
		{ID: "osv_cache", Go: "OSVCache"},
		{ID: "web_index"},
	}}
	n, err = bucket.constName(bucket.Values[0])
	if err != nil || n != "LocalDataBucketOSVCache" {
		t.Fatalf("osv_cache → %q %v", n, err)
	}
	n, err = bucket.constName(bucket.Values[1])
	if err != nil || n != "LocalDataBucketWebIndex" {
		t.Fatalf("web_index → %q %v", n, err)
	}
}

func TestRenderGoEmitsAllValues(t *testing.T) {
	e := EnumDef{Name: "FindingLevel", GoConstPrefix: "FindingLevel", Values: []EnumValue{
		{ID: "critical"},
		{ID: "high"},
	}}
	body, err := renderGo(e)
	testutil.FailErr(t, "renderGo failed", err)
	s := string(body)
	for _, want := range []string{
		"var allFindingLevelValues = []FindingLevel",
		"func AllFindingLevelValues() []FindingLevel",
		"return append([]FindingLevel(nil), allFindingLevelValues...)",
		"FindingLevelCritical",
		"FindingLevelHigh",
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %q in:\n%s", want, s)
		}
	}
}

func TestRenderGoEmitsDeprecatedSuccessors(t *testing.T) {
	e := EnumDef{Name: "FindingKind", GoConstPrefix: "FindingKind", Values: []EnumValue{
		{ID: "old_kind", Deprecated: true, Successor: "new_kind"},
		{ID: "new_kind"},
	}}
	body, err := renderGo(e)
	testutil.FailErr(t, "renderGo failed", err)
	s := string(body)
	for _, want := range []string{
		"func DeprecatedFindingKindSuccessors() map[FindingKind]FindingKind",
		"FindingKindOldKind: FindingKindNewKind",
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %q in:\n%s", want, s)
		}
	}
}

func TestRetiredValueKeepsItsDeclarationWithoutSuccessor(t *testing.T) {
	retired := EnumValue{ID: "old_kind", Retired: true}
	for _, tc := range []struct {
		name  string
		value EnumValue
		valid bool
	}{
		{"retired", retired, true},
		{"retired and deprecated", EnumValue{ID: "old_kind", Retired: true, Deprecated: true, Successor: "new_kind"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			def := EnumDef{Name: "FindingKind", Values: []EnumValue{tc.value, {ID: "new_kind"}}}
			if err := def.validate("FindingKind.yaml"); (err == nil) != tc.valid {
				t.Fatalf("validate() = %v, valid = %t", err, tc.valid)
			}
		})
	}
	body, err := renderGo(EnumDef{Name: "FindingKind", GoConstPrefix: "FindingKind", Values: []EnumValue{retired, {ID: "new_kind"}}})
	testutil.FailErr(t, "renderGo failed", err)
	if got := strings.Count(string(body), "// Retired:"); got != 1 {
		t.Fatalf("retired markers = %d, want 1:\n%s", got, body)
	}
	if !strings.Contains(string(body), "// Retired: nothing writes it; stored values stay readable.\n\tFindingKindOldKind ") {
		t.Fatalf("retired marker does not precede its value:\n%s", body)
	}
}

func TestRenderGoEmitsHTTPStatus(t *testing.T) {
	e := EnumDef{Name: "ApiErrorCode", GoConstPrefix: "ApiErrorCode", HTTPStatus: true, Values: []EnumValue{
		{ID: "scan_not_found", Status: 404},
		{ID: "session_not_found", Status: 404},
		{ID: "invalid_request", Status: 400},
	}}
	body, err := renderGo(e)
	testutil.FailErr(t, "renderGo failed", err)
	s := string(body)
	for _, want := range []string{
		"func (c ApiErrorCode) HTTPStatus() int",
		"case ApiErrorCodeInvalidRequest:\n\t\treturn 400",
		"case ApiErrorCodeScanNotFound,\n\t\tApiErrorCodeSessionNotFound:\n\t\treturn 404",
		"default:\n\t\treturn 500",
	} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %q in:\n%s", want, s)
		}
	}
}

func TestValidateStatusRequiresDeclaration(t *testing.T) {
	cases := []struct {
		name string
		def  EnumDef
		want string
	}{
		{"status without http_status", EnumDef{Name: "FindingKind", Values: []EnumValue{{ID: "a", Status: 404}}}, "only valid for an enum that declares http_status"},
		{"http_status without status", EnumDef{Name: "ApiErrorCode", HTTPStatus: true, Values: []EnumValue{{ID: "a"}}}, "needs an error status"},
		{"success status", EnumDef{Name: "ApiErrorCode", HTTPStatus: true, Values: []EnumValue{{ID: "a", Status: 200}}}, "needs an error status"},
		{"sql_check without column", EnumDef{Name: "MessageRole", SQLCheck: &SQLCheck{Path: "schema.sql"}, Values: []EnumValue{{ID: "a"}}}, "sql_check needs path and column"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.def.validate(tc.def.Name + ".yaml")
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("validate() = %v, want error containing %q", err, tc.want)
			}
		})
	}
}

// Every MessageKind value declares each per-kind property, and no other
// vocabulary may declare one.
func TestValidateMessageKindPropertiesRequireDeclaration(t *testing.T) {
	declared := EnumValue{ID: "a", ModelHistory: modelHistoryIncluded, DenPresentation: "user"}
	properties := []struct {
		name      string
		set       func(*EnumValue, string)
		malformed string
	}{
		{"model_history", func(v *EnumValue, s string) { v.ModelHistory = s }, "hidden"},
		{"den_presentation", func(v *EnumValue, s string) { v.DenPresentation = s }, "Host notice"},
	}
	for _, property := range properties {
		with := func(base EnumValue, s string) EnumValue {
			property.set(&base, s)
			return base
		}
		cases := []struct {
			name  string
			def   EnumDef
			valid bool
		}{
			{"declared", EnumDef{Name: "MessageKind", Values: []EnumValue{declared}}, true},
			{"missing", EnumDef{Name: "MessageKind", Values: []EnumValue{with(declared, "")}}, false},
			{"malformed", EnumDef{Name: "MessageKind", Values: []EnumValue{with(declared, property.malformed)}}, false},
			{"other vocabulary", EnumDef{Name: "FindingKind", Values: []EnumValue{with(EnumValue{ID: "a"}, "user")}}, false},
		}
		for _, tc := range cases {
			t.Run(property.name+"/"+tc.name, func(t *testing.T) {
				if err := tc.def.validate(tc.def.Name + ".yaml"); (err == nil) != tc.valid {
					t.Fatalf("validate() = %v, valid = %t", err, tc.valid)
				}
			})
		}
	}
}

func TestRenderTSStateMachineProjectsForApplyingClients(t *testing.T) {
	e := EnumDef{
		Name: "SessionStatus",
		Values: []EnumValue{
			{ID: "preparing"}, {ID: "idle"}, {ID: "busy"}, {ID: "error"},
		},
		StateMachine: &StateMachine{
			Initial: []string{"preparing", "idle"},
			Transitions: map[string][]string{
				"preparing": {"idle", "error"},
				"idle":      {"busy", "error"},
				"busy":      {"idle", "error"},
				"error":     {"idle", "busy"},
			},
		},
	}
	out := string(renderTSStateMachine(e))

	if !strings.Contains(out, "Object.values(SESSION_STATUS_TRANSITIONS).flat()") {
		t.Fatalf("enterable set is not derived from the transition table:\n%s", out)
	}

	// Clients may skip intermediate states already validated by the store.
	for _, absent := range []string{"isInitialSessionStatus", "canTransitionSessionStatus"} {
		if strings.Contains(out, absent) {
			t.Fatalf("client projection should not carry %s", absent)
		}
	}
	if !strings.Contains(out, "export function isEnterableSessionStatus") {
		t.Fatalf("client projection missing isEnterableSessionStatus:\n%s", out)
	}
	if strings.Count(out, "export ") != 1 {
		t.Fatalf("client projection should export exactly one symbol:\n%s", out)
	}
}

func TestPlannedOutputsMatchTheRepositoryAndStage(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", "..", ".."))
	testutil.FailErr(t, "repository root", err)
	outputs, err := planOutputs(root)
	testutil.FailErr(t, "plan outputs", err)
	testutil.FailErr(t, "generated files are current", checkOutputs(outputs))

	stage := t.TempDir()
	testutil.FailErr(t, "stage outputs", stageOutputs(root, stage, outputs))
	manifest, err := os.ReadFile(filepath.Join(stage, "manifest"))
	testutil.FailErr(t, "read manifest", err)
	staged := strings.Split(strings.TrimSpace(string(manifest)), "\n")
	if len(staged) != len(outputs) {
		t.Fatalf("manifest lists %d files, want %d", len(staged), len(outputs))
	}
	for i, rel := range staged {
		body, err := os.ReadFile(filepath.Join(stage, rel))
		testutil.FailErr(t, "read staged "+rel, err)
		if string(body) != string(outputs[i].body) {
			t.Fatalf("staged %s differs from its rendering", rel)
		}
	}

	stale := []outputFile{{path: filepath.Join(stage, "missing"), hint: "fixture"}}
	if err := checkOutputs(stale); err == nil {
		t.Fatal("a missing output passed the check")
	}
	if err := stageOutputs(root, stage, []outputFile{{path: filepath.Join(filepath.Dir(root), "outside")}}); err == nil {
		t.Fatal("an output outside the repository was staged")
	}
}

func TestDottedEventTopicRendering(t *testing.T) {
	e := EnumDef{
		Name: "EventTopic",
		Values: []EnumValue{
			{ID: "watch.updated", Go: "WatchUpdated", Payload: "watches.yaml#/components/schemas/WatchEvent"},
			{ID: "watch_run.updated", Go: "WatchRunUpdated", Payload: "watches.yaml#/components/schemas/WatchRunEvent"},
		},
	}
	ts, err := renderEventPayloadsTS(e)
	testutil.FailErr(t, "renderEventPayloadsTS", err)
	if !strings.Contains(string(ts), `"watch.updated": WatchEvent;`) {
		t.Fatalf("expected quoted TS property key, got:\n%s", ts)
	}
	openapi := string(renderEventEnvelopeOpenAPI(e))
	if !strings.Contains(openapi, "EventEnvelopeWatchUpdated:") || !strings.Contains(openapi, "EventEnvelopeWatchRunUpdated:") {
		t.Fatalf("expected PascalCase envelope component names, got:\n%s", openapi)
	}
}

func TestRenderSQLCheckRewritesEachDeclaredColumn(t *testing.T) {
	source := []byte("role TEXT CHECK (\n        -- codegen:A:start\n        role IN ('old')\n        -- codegen:A:end\n    ),\n" +
		"origin TEXT CHECK (\n        -- codegen:B:start\n        origin IN ('old')\n        -- codegen:B:end\n    ),\n")
	a := EnumDef{Name: "A", SQLCheck: &SQLCheck{Path: "schema.sql", Column: "role"}, Values: []EnumValue{{ID: "user"}, {ID: "it's"}}}
	b := EnumDef{Name: "B", SQLCheck: &SQLCheck{Path: "schema.sql", Column: "origin"}, Values: []EnumValue{{ID: "host"}}}
	out, err := renderSQLCheck(a, source)
	testutil.FailErr(t, "render A", err)
	out, err = renderSQLCheck(b, out)
	testutil.FailErr(t, "render B", err)
	for _, want := range []string{"role IN ('user', 'it''s')", "origin IN ('host')"} {
		if !strings.Contains(string(out), want) {
			t.Fatalf("rendered schema lacks %q:\n%s", want, out)
		}
	}
	if strings.Contains(string(out), "'old'") {
		t.Fatalf("rendered schema kept a stale list:\n%s", out)
	}
	if _, err := renderSQLCheck(EnumDef{Name: "C", SQLCheck: &SQLCheck{Column: "c"}}, source); err == nil {
		t.Fatal("an enum without markers rendered")
	}
}

func TestRenderToolSchemaEnumRewritesOnlyMarkedSequences(t *testing.T) {
	e := EnumDef{Name: "Answer", Values: []EnumValue{{ID: "b"}, {ID: "a"}, {ID: "c"}}}
	source := "x:\n  enum: [a]  # codegen:Answer\n  other: [a, b]\n  y: {enum: [z]}  # codegen:Answer\n"
	got, err := renderToolSchemaEnum(e, []byte(source))
	testutil.FailErr(t, "render marked schema", err)
	want := "x:\n  enum: [b, a, c]  # codegen:Answer\n  other: [a, b]\n  y: {enum: [b, a, c]}  # codegen:Answer\n"
	if string(got) != want {
		t.Fatalf("rendered\n%s\nwant\n%s", got, want)
	}
	again, err := renderToolSchemaEnum(e, got)
	testutil.FailErr(t, "render twice", err)
	if string(again) != string(got) {
		t.Fatal("rendering is not stable")
	}
	for _, refused := range []string{"enum: [a]\n", "enum: a  # codegen:Answer\n", "enum: [a]  # codegen:Answers\n"} {
		if _, err := renderToolSchemaEnum(e, []byte(refused)); err == nil {
			t.Errorf("rendered %q without a marked flow sequence", refused)
		}
	}
}

func TestValidateRefusesToolSchemaPathsOutsideTheRepository(t *testing.T) {
	for _, path := range []string{"", "/abs/schema.yaml", "../schema.yaml"} {
		def := EnumDef{Name: "Answer", ToolSchemas: []string{path}, Values: []EnumValue{{ID: "a"}}}
		if err := def.validate("Answer.yaml"); err == nil {
			t.Errorf("tool_schemas %q accepted", path)
		}
	}
}
