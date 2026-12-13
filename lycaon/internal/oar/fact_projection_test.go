package oar

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
)

func bindNativeOperation(t *testing.T, operation string) toolcontract.BoundOperation {
	t.Helper()
	contract, ok := toolcontract.Lookup(operation)
	if !ok {
		t.Fatalf("%s contract absent", operation)
	}
	definition, err := toolcontract.ToolOperation(operation, json.RawMessage(`{"type":"object"}`), contract)
	testutil.FailErr(t, "freeze "+operation, err)
	command := definition.Facts().Commands[0]
	mode := ""
	if len(command.Effects) > 0 {
		mode = command.Effects[0].Mode
	}
	inv := toolcontract.OperationInvocation{Kind: toolcontract.ProgramChildInvocation, ActorID: "fixture-person", SessionID: "fixture-session", Identity: toolcontract.ExecutionIdentity{ProgramID: "program", NodeID: "node", ExecutionID: operation + "-child"}, Scope: toolcontract.OperationScope{Kind: toolcontract.SessionOperationScope}, CatalogDigest: toolcontract.LanguageCatalogDigest(), SourceUnitID: "submitted", Span: toolcontract.SourceSpan{EndByte: 8, Line: 1, Column: 1}}
	bound, err := toolcontract.BindOperation(definition, inv, command.Name, mode, nil)
	testutil.FailErr(t, "bind "+operation, err)
	return bound
}

// TestCommandFormFollowsCanonicalNativeOperation pins the catalog-derived
// command spelling fact: it follows the observed native operation, is absent
// on tool legs and multi-form operations, and cannot be invented by
// diagnostic data.
func TestCommandFormFollowsCanonicalNativeOperation(t *testing.T) {
	gc := NewGuardContext()
	gc.ObserveToolCall("command", map[string]any{"command": "repo-map --bundle ssot_drift"})
	testutil.FailErr(t, "observe survey_repo", gc.ObserveNativeOperation(bindNativeOperation(t, "survey_repo")))
	facts := activation(gc)
	if facts["paintedwolf.command_form"] != "repo-map" {
		t.Fatalf("command_form = %#v", facts["paintedwolf.command_form"])
	}

	toolLeg := NewGuardContext()
	toolLeg.ObserveToolCall("survey_repo", map[string]any{"bundle": "ssot_drift"})
	toolFacts := activation(toolLeg)
	if _, present := toolFacts["paintedwolf.command_form"]; present {
		t.Fatal("tool leg invented a command form")
	}

	multiForm := NewGuardContext()
	multiForm.ObserveToolCall("command", map[string]any{"command": "tee out.txt"})
	testutil.FailErr(t, "observe write", multiForm.ObserveNativeOperation(bindNativeOperation(t, "write")))
	multiFacts := activation(multiForm)
	if _, present := multiFacts["paintedwolf.command_form"]; present {
		t.Fatal("multi-form operation invented a canonical command spelling")
	}

	spoof := NewGuardContext()
	spoof.ObserveToolCall("command", map[string]any{"command": "fixture"})
	spoof.PutRejectData("FIXTURE", map[string]any{"native_operation": "survey_repo"})
	spoofFacts := activation(spoof)
	if _, present := spoofFacts["paintedwolf.command_form"]; present {
		t.Fatal("diagnostic data invented a command form")
	}
}

// A post-invoke sandbox refusal states each refused socket's endpoint
// references, which the socket recovery copy hands the model.
func TestSocketReferencesFollowTheRefusedSockets(t *testing.T) {
	gc := NewGuardContext()
	gc.ObserveToolCall("command", map[string]any{"command": "docker build ."})
	paths := []string{"/Users/person/.colima/default/docker.sock", "/run/a b.sock"}
	gc.Refusals.RefusedSocketPaths = paths
	facts := activation(gc)
	var refs, urls []string
	for _, path := range paths {
		ref, url := confine.SocketEndpointReferences(path)
		refs, urls = append(refs, ref), append(urls, url)
	}
	if got, want := facts["paintedwolf.socket_path_references"], strings.Join(refs, "`, `"); got != want {
		t.Errorf("socket_path_references = %#v, want %q", got, want)
	}
	if got, want := facts["paintedwolf.socket_url_references"], strings.Join(urls, "`, `"); got != want {
		t.Errorf("socket_url_references = %#v, want %q", got, want)
	}
}

func TestPublishedWriteRefusalsIncludeTemporaryPaths(t *testing.T) {
	gc := NewGuardContext()
	gc.Refusals.RefusedWritePaths = []string{"/data/output", "/tmp/result"}
	gc.Refusals.RefusedWriteGrants = []string{"/data", "/tmp"}
	gc.Refusals.OrdinaryWritePaths = gc.Refusals.RefusedWritePaths
	gc.Refusals.OrdinaryWriteGrants = gc.Refusals.RefusedWriteGrants

	facts := activation(gc)
	for name, want := range map[string][]string{
		"paintedwolf.refused_write_paths":   {"/data/output", "/tmp/result"},
		"paintedwolf.refused_write_grants":  {"/data", "/tmp"},
		"paintedwolf.ordinary_write_paths":  {"/data/output", "/tmp/result"},
		"paintedwolf.ordinary_write_grants": {"/data", "/tmp"},
	} {
		got, ok := facts[name].([]string)
		if !ok || !slices.Equal(got, want) {
			t.Errorf("%s = %#v, want %v", name, facts[name], want)
		}
	}
}

func TestProjectedSchemaNarrowsCapabilityRecoveryFacts(t *testing.T) {
	gc := NewGuardContext()
	gc.ObserveToolCall("command", map[string]any{"command": "ls"})
	gc.Reach = toolreach.Offered([]string{"command"}).WithSchemas(map[string]map[string]any{
		"command": {
			"properties": map[string]any{
				"command": map[string]any{"type": "string"},
				"capability_request": map[string]any{
					"properties": map[string]any{
						"read_path": map[string]any{"type": "array"},
					},
				},
			},
		},
	})
	facts := activation(gc)
	if facts["paintedwolf.supports_read_path"] != true || facts["paintedwolf.missing_capability_read_path"] != true {
		t.Fatalf("expected projected read_path to remain supported/missing, got %v / %v", facts["paintedwolf.supports_read_path"], facts["paintedwolf.missing_capability_read_path"])
	}
	for _, stripped := range []string{"credential_store", "host_execution", "process_control"} {
		if facts["paintedwolf.supports_"+stripped] != false || facts["paintedwolf.missing_capability_"+stripped] != false {
			t.Fatalf("expected stripped %s capability to be false, got supports=%v missing=%v", stripped, facts["paintedwolf.supports_"+stripped], facts["paintedwolf.missing_capability_"+stripped])
		}
	}
	admitted, _ := facts["paintedwolf.capability_request_fields"].([]string)
	if !slices.Equal(admitted, []string{"read_path"}) {
		t.Fatalf("capability_request_fields = %v, want [read_path]", admitted)
	}
}

func TestPythonOutsideRouteSingleSourceProjectionAndEvaluation(t *testing.T) {
	loader, err := NewLoader(schemaDir(t))
	if err != nil {
		t.Fatalf("NewLoader: %v", err)
	}
	rs, err := loader.LoadEffectivePolicy()
	if err != nil {
		t.Fatalf("LoadEffectivePolicy: %v", err)
	}
	pipe := NewGuardPipeline(rs, loader, NewCounterStore())
	pipe.EnableAnchor(AnchorToolPost)

	t.Run("valid_routes_and_contradictory_flags_overwritten", func(t *testing.T) {
		cases := []struct {
			route       string
			wantCommand bool
			wantRead    bool
		}{
			{"command", true, false},
			{"read", false, true},
			{"attach", false, false},
		}
		fixes := make(map[string]string, len(cases))
		for _, tc := range cases {
			gc := NewGuardContext()
			gc.ObserveToolCall("python", map[string]any{})
			// Inject contradictory flags to prove single-source derivation overwrites them.
			gc.ObservationData = map[string]any{
				"python_outside_attempts":      int64(2),
				"python_outside_paths_display": `"/etc/passwd"`,
				"python_folders_display":       "$repo",
				"python_outside_read_route":    tc.route,
				"python_outside_route_command": !tc.wantCommand,
				"python_outside_route_read":    !tc.wantRead,
			}
			facts := activation(gc)
			if facts["paintedwolf.python_outside_route_command"] != tc.wantCommand ||
				facts["paintedwolf.python_outside_route_read"] != tc.wantRead {
				t.Fatalf("route=%q derived flags = (%v, %v), want (%v, %v)",
					tc.route, facts["paintedwolf.python_outside_route_command"], facts["paintedwolf.python_outside_route_read"],
					tc.wantCommand, tc.wantRead)
			}
			res, err := pipe.EvaluateBlock(t.Context(), AnchorToolPost, gc)
			if err != nil {
				t.Fatalf("EvaluateBlock(route=%q): %v", tc.route, err)
			}
			if res == nil || len(res.Advisories) == 0 {
				t.Fatalf("route=%q expected advisory to fire", tc.route)
			}
			var found bool
			for _, adv := range res.Advisories {
				if adv.RuleID == "PYTHON_PATH_OUTSIDE_FOLDERS" {
					found = true
					fixes[tc.route] = adv.Copy["fix"]
				}
			}
			if !found {
				t.Fatalf("route=%q did not emit PYTHON_PATH_OUTSIDE_FOLDERS", tc.route)
			}
		}
		if fixes["command"] == "" || fixes["read"] == "" || fixes["attach"] == "" ||
			fixes["command"] == fixes["read"] || fixes["read"] == fixes["attach"] || fixes["command"] == fixes["attach"] {
			t.Fatalf("expected three distinct non-empty fixes for valid routes")
		}
	})

	t.Run("absent_and_invalid_routes_never_fire", func(t *testing.T) {
		for _, tc := range []struct {
			name  string
			route any
		}{
			{"absent", nil},
			{"empty", ""},
			{"invalid", "bogus"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				gc := NewGuardContext()
				gc.ObserveToolCall("python", map[string]any{})
				gc.ObservationData = map[string]any{
					"python_outside_attempts":      int64(2),
					"python_outside_paths_display": `"/etc/passwd"`,
					"python_folders_display":       "$repo",
					"python_outside_route_command": true,
					"python_outside_route_read":    true,
				}
				if tc.route != nil {
					gc.ObservationData["python_outside_read_route"] = tc.route
				}
				facts := activation(gc)
				if _, ok := facts["paintedwolf.python_outside_route_command"]; ok {
					t.Fatalf("invalid/absent route=%v must not leave derived route_command flag", tc.route)
				}
				if _, ok := facts["paintedwolf.python_outside_route_read"]; ok {
					t.Fatalf("invalid/absent route=%v must not leave derived route_read flag", tc.route)
				}
				res, err := pipe.EvaluateBlock(t.Context(), AnchorToolPost, gc)
				if err != nil {
					t.Fatalf("EvaluateBlock: %v", err)
				}
				if res != nil {
					for _, adv := range res.Advisories {
						if adv.RuleID == "PYTHON_PATH_OUTSIDE_FOLDERS" {
							t.Fatalf("invalid/absent route=%v must not fire PYTHON_PATH_OUTSIDE_FOLDERS", tc.route)
						}
					}
				}
			})
		}
	})
}
