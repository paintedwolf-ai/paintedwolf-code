package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestConstNaming(t *testing.T) {
	e := EnumDef{Name: "EventTopic", GoConstPrefix: new("EventTopic"), Values: []EnumValue{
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

	bucket := EnumDef{Name: "LocalDataBucketId", GoConstPrefix: new("LocalDataBucket"), Values: []EnumValue{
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

	// Nil prefix defaults to the enum name.
	nilPrefix := EnumDef{Name: "EventTopic", Values: []EnumValue{
		{ID: "llm", Go: "LLM"},
		{ID: "model_policy"},
	}}
	if got, err := nilPrefix.constName(nilPrefix.Values[0]); err != nil || got != "EventTopicLLM" {
		t.Fatalf("nil prefix llm → %q %v", got, err)
	}
	if got, err := nilPrefix.constName(nilPrefix.Values[1]); err != nil || got != "EventTopicModelPolicy" {
		t.Fatalf("nil prefix model_policy → %q %v", got, err)
	}

	// Explicit empty prefix is honored rather than falling back to the enum name.
	emptyPrefix := EnumDef{Name: "EventTopic", GoConstPrefix: new(""), Values: []EnumValue{
		{ID: "llm", Go: "LLM"},
		{ID: "model_policy"},
	}}
	if got, err := emptyPrefix.constName(emptyPrefix.Values[0]); err != nil || got != "LLM" {
		t.Fatalf("empty prefix llm → %q %v, want LLM", got, err)
	}
	if got, err := emptyPrefix.constName(emptyPrefix.Values[1]); err != nil || got != "ModelPolicy" {
		t.Fatalf("empty prefix model_policy → %q %v, want ModelPolicy", got, err)
	}
}

func TestRenderGoEmitsAllValues(t *testing.T) {
	e := EnumDef{Name: "FindingLevel", GoConstPrefix: new("FindingLevel"), Values: []EnumValue{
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
	e := EnumDef{Name: "FindingKind", GoConstPrefix: new("FindingKind"), Values: []EnumValue{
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
	body, err := renderGo(EnumDef{Name: "FindingKind", GoConstPrefix: new("FindingKind"), Values: []EnumValue{retired, {ID: "new_kind"}}})
	testutil.FailErr(t, "renderGo failed", err)
	if got := strings.Count(string(body), "// Retired:"); got != 1 {
		t.Fatalf("retired markers = %d, want 1:\n%s", got, body)
	}
	if !strings.Contains(string(body), "// Retired: nothing writes it; stored values stay readable.\n\tFindingKindOldKind ") {
		t.Fatalf("retired marker does not precede its value:\n%s", body)
	}
}

func TestRenderGoEmitsHTTPStatus(t *testing.T) {
	e := EnumDef{Name: "ApiErrorCode", GoConstPrefix: new("ApiErrorCode"), HTTPStatus: true, Values: []EnumValue{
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

// A declared host_turn_origin names a current TurnOrigin on a MessageKind that
// still has writers.
func TestValidateHostTurnOrigins(t *testing.T) {
	origins := EnumDef{Name: "TurnOrigin", Values: []EnumValue{
		{ID: "loop_wake"},
		{ID: "old_wake", Retired: true},
		{ID: "next_wake", Deprecated: true, Successor: "loop_wake"},
	}}
	kinds := func(value EnumValue) EnumDef {
		value.ID = "host_wake"
		return EnumDef{Name: "MessageKind", Values: []EnumValue{{ID: "user"}, value}}
	}
	cases := []struct {
		name  string
		kinds EnumDef
		valid bool
	}{
		{"current origin", kinds(EnumValue{HostTurnOrigin: "loop_wake"}), true},
		{"no declaration", kinds(EnumValue{}), true},
		{"unknown origin", kinds(EnumValue{HostTurnOrigin: "missing_wake"}), false},
		{"retired origin", kinds(EnumValue{HostTurnOrigin: "old_wake"}), false},
		{"deprecated origin", kinds(EnumValue{HostTurnOrigin: "next_wake"}), false},
		{"retired kind", kinds(EnumValue{HostTurnOrigin: "loop_wake", Retired: true}), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateHostTurnOrigins([]EnumDef{tc.kinds, origins}); (err == nil) != tc.valid {
				t.Fatalf("validateHostTurnOrigins() = %v, valid = %t", err, tc.valid)
			}
		})
	}
	t.Run("other vocabulary", func(t *testing.T) {
		for _, origin := range []string{"", "loop_wake"} {
			other := EnumDef{Name: "FindingKind", Values: []EnumValue{{ID: "a", HostTurnOrigin: origin}}}
			if err := other.validate(other.Name + ".yaml"); (err == nil) != (origin == "") {
				t.Fatalf("validate(host_turn_origin %q) = %v", origin, err)
			}
		}
	})
}

func parseRenderedTSTransitions(t *testing.T, ts, constName string) map[string][]string {
	t.Helper()
	header := "const " + constName + "_TRANSITIONS = {\n"
	start := strings.Index(ts, header)
	if start < 0 {
		t.Fatalf("missing %s_TRANSITIONS table:\n%s", constName, ts)
	}
	body := ts[start+len(header):]
	end := strings.Index(body, "} as const satisfies")
	if end < 0 {
		t.Fatalf("unterminated %s_TRANSITIONS table:\n%s", constName, ts)
	}
	got := map[string][]string{}
	for _, rawLine := range strings.Split(strings.TrimSpace(body[:end]), "\n") {
		line := strings.TrimSpace(rawLine)
		if line == "" {
			continue
		}
		key, rest, ok := strings.Cut(line, ":")
		if !ok {
			t.Fatalf("malformed transition line %q", line)
		}
		rest = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(rest), ","))
		var targets []string
		testutil.FailErr(t, "decode transition targets "+key, json.Unmarshal([]byte(rest), &targets))
		got[strings.TrimSpace(key)] = targets
	}
	return got
}

func TestRenderTSStateMachineProjectsForApplyingClients(t *testing.T) {
	cases := []struct {
		name          string
		enum          EnumDef
		constName     string
		wantEnterable map[string]bool
	}{
		{
			name: "SessionStatus",
			enum: EnumDef{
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
			},
			constName: "SESSION_STATUS",
			// preparing is initial-only (stale snapshot rejected); idle, busy
			// (reachable via skipped step preparing->idle->busy), and error are enterable.
			wantEnterable: map[string]bool{
				"preparing": false,
				"idle":      true,
				"busy":      true,
				"error":     true,
			},
		},
		{
			name: "JobPhase with terminal sinks and skipped steps",
			enum: EnumDef{
				Name: "JobPhase",
				Values: []EnumValue{
					{ID: "queued"}, {ID: "running"}, {ID: "done"}, {ID: "failed"},
				},
				StateMachine: &StateMachine{
					Initial: []string{"queued"},
					Transitions: map[string][]string{
						"queued":  {"running"},
						"running": {"done", "failed"},
						"done":    {},
						"failed":  {},
					},
				},
			},
			constName: "JOB_PHASE",
			wantEnterable: map[string]bool{
				"queued":  false,
				"running": true,
				"done":    true,
				"failed":  true,
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := string(renderTSStateMachine(tc.enum))
			transitions := parseRenderedTSTransitions(t, out, tc.constName)
			if len(transitions) != len(tc.enum.Values) {
				t.Fatalf("emitted %d states, want %d: %+v", len(transitions), len(tc.enum.Values), transitions)
			}
			enterable := map[string]bool{}
			for _, v := range tc.enum.Values {
				wantTargets := tc.enum.StateMachine.Transitions[v.ID]
				if wantTargets == nil {
					wantTargets = []string{}
				}
				gotTargets, ok := transitions[v.ID]
				if !ok || !slices.Equal(gotTargets, wantTargets) {
					t.Fatalf("transitions[%q] = %v (present=%v), want %v", v.ID, gotTargets, ok, wantTargets)
				}
				for _, target := range gotTargets {
					enterable[target] = true
				}
			}
			for state, want := range tc.wantEnterable {
				if enterable[state] != want {
					t.Errorf("isEnterable%s(%q) = %v, want %v (transitions=%+v)", tc.enum.Name, state, enterable[state], want, transitions)
				}
			}

			if !strings.Contains(out, "Object.values("+tc.constName+"_TRANSITIONS).flat()") {
				t.Fatalf("enterable set is not derived from the transition table:\n%s", out)
			}
			// Clients may skip intermediate states already validated by the store.
			for _, absent := range []string{"isInitial" + tc.enum.Name, "canTransition" + tc.enum.Name} {
				if strings.Contains(out, absent) {
					t.Fatalf("client projection should not carry %s", absent)
				}
			}
			if !strings.Contains(out, "export function isEnterable"+tc.enum.Name) {
				t.Fatalf("client projection missing isEnterable%s:\n%s", tc.enum.Name, out)
			}
			if strings.Count(out, "export ") != 1 {
				t.Fatalf("client projection should export exactly one symbol:\n%s", out)
			}
		})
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
			{ID: "watch.updated", Go: "WatchUpdated", Payload: "watches.yaml#/components/schemas/WatchEvent", DenDispatch: "subscriber"},
			{ID: "watch_run.updated", Go: "WatchRunUpdated", Payload: "watches.yaml#/components/schemas/WatchRunEvent", DenDispatch: "subscriber"},
		},
	}
	ts, err := renderEventPayloadsTS(e)
	testutil.FailErr(t, "renderEventPayloadsTS", err)
	if !strings.Contains(string(ts), `"watch.updated": WatchEvent;`) {
		t.Fatalf("expected quoted TS property key, got:\n%s", ts)
	}
	topicsTS, err := renderEventTopicsTS(e)
	testutil.FailErr(t, "renderEventTopicsTS", err)
	if !strings.Contains(string(topicsTS), `"watch.updated": "subscriber",`) {
		t.Fatalf("expected EVENT_TOPIC_DEN_DISPATCH entry, got:\n%s", topicsTS)
	}
	openapi := string(renderEventEnvelopeOpenAPI(e))
	if !strings.Contains(openapi, "EventEnvelopeWatchUpdated:") || !strings.Contains(openapi, "EventEnvelopeWatchRunUpdated:") {
		t.Fatalf("expected PascalCase envelope component names, got:\n%s", openapi)
	}
}

func TestRenderToolSchemaEnumRewritesOnlyMarkedSequences(t *testing.T) {
	e := EnumDef{Name: "Answer", Values: []EnumValue{{ID: "b"}, {ID: "a"}, {ID: "c"}}}
	source := "x:\n" +
		"  enum: [a]  # codegen:Answer\n" +
		"  other: [a, b]\n" +
		"  y: {enum: [z]}  # codegen:Answer\n" +
		"  before: {required: [foo], enum: [z]}  # codegen:Answer\n" +
		"  after: {enum: [z], tags: [one, two]}  # codegen:Answer\n"
	got, err := renderToolSchemaEnum(e, []byte(source))
	testutil.FailErr(t, "render marked schema", err)
	want := "x:\n" +
		"  enum: [b, a, c]  # codegen:Answer\n" +
		"  other: [a, b]\n" +
		"  y: {enum: [b, a, c]}  # codegen:Answer\n" +
		"  before: {required: [foo], enum: [b, a, c]}  # codegen:Answer\n" +
		"  after: {enum: [b, a, c], tags: [one, two]}  # codegen:Answer\n"
	if string(got) != want {
		t.Fatalf("rendered\n%s\nwant\n%s", got, want)
	}
	again, err := renderToolSchemaEnum(e, got)
	testutil.FailErr(t, "render twice", err)
	if string(again) != string(got) {
		t.Fatal("rendering is not stable")
	}
	for _, refused := range []string{
		"enum: [a]\n",
		"enum: a  # codegen:Answer\n",
		"enum: [a]  # codegen:Answers\n",
		"ambiguous: {a: [x], b: [y]}  # codegen:Answer\n",
		"dup: {enum: [x], enum: [y]}  # codegen:Answer\n",
	} {
		if _, err := renderToolSchemaEnum(e, []byte(refused)); err == nil {
			t.Errorf("rendered %q without an unambiguous marked flow sequence", refused)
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

func TestRenderSQLRegionsHandlesLFAndCRLF(t *testing.T) {
	enums := map[string]EnumDef{
		"Answer": {Name: "Answer", Values: []EnumValue{{ID: "yes"}, {ID: "no"}}},
	}
	for _, tc := range []struct {
		name string
		eol  string
	}{
		{"LF", "\n"},
		{"CRLF", "\r\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stale := strings.Join([]string{
				"SELECT * FROM t WHERE status IN (",
				"  -- codegen:Answer:start",
				"  'old'",
				"  -- codegen:Answer:end",
				");",
				"",
			}, tc.eol)
			want := strings.Join([]string{
				"SELECT * FROM t WHERE status IN (",
				"  -- codegen:Answer:start",
				"  'yes', 'no'",
				"  -- codegen:Answer:end",
				");",
				"",
			}, tc.eol)
			got, regions, err := renderSQLRegions(enums, nil, []byte(stale))
			testutil.FailErr(t, "render stale "+tc.name, err)
			if regions != 1 || string(got) != want {
				t.Fatalf("stale %s: regions=%d got=%q want=%q", tc.name, regions, string(got), want)
			}

			// Already-current region stays byte-identical.
			current, regions, err := renderSQLRegions(enums, nil, []byte(want))
			testutil.FailErr(t, "render current "+tc.name, err)
			if regions != 1 || string(current) != want {
				t.Fatalf("current %s: regions=%d got=%q want=%q", tc.name, regions, string(current), want)
			}

			// Unmarked SQL stays untouched with 0 regions.
			unmarked := "SELECT 1;" + tc.eol
			plain, regions, err := renderSQLRegions(enums, nil, []byte(unmarked))
			testutil.FailErr(t, "render unmarked "+tc.name, err)
			if regions != 0 || string(plain) != unmarked {
				t.Fatalf("unmarked %s: regions=%d got=%q want=%q", tc.name, regions, string(plain), unmarked)
			}
		})
	}
}
