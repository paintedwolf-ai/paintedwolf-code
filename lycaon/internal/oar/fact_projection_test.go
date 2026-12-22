package oar

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
)

func mustActivation(t *testing.T, gc *GuardContext) map[string]any {
	t.Helper()
	act, err := ProjectActivation(gc)
	testutil.FailErr(t, "ProjectActivation", err)
	return act
}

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
	facts := mustActivation(t, gc)
	if facts["paintedwolf.command_form"] != "repo-map" {
		t.Fatalf("command_form = %#v", facts["paintedwolf.command_form"])
	}

	toolLeg := NewGuardContext()
	toolLeg.ObserveToolCall("survey_repo", map[string]any{"bundle": "ssot_drift"})
	toolFacts := mustActivation(t, toolLeg)
	if _, present := toolFacts["paintedwolf.command_form"]; present {
		t.Fatal("tool leg invented a command form")
	}

	multiForm := NewGuardContext()
	multiForm.ObserveToolCall("command", map[string]any{"command": "tee out.txt"})
	testutil.FailErr(t, "observe write", multiForm.ObserveNativeOperation(bindNativeOperation(t, "write")))
	multiFacts := mustActivation(t, multiForm)
	if _, present := multiFacts["paintedwolf.command_form"]; present {
		t.Fatal("multi-form operation invented a canonical command spelling")
	}

	spoof := NewGuardContext()
	spoof.ObserveToolCall("command", map[string]any{"command": "fixture"})
	spoof.PutRejectData("FIXTURE", map[string]any{"native_operation": "survey_repo"})
	spoofFacts := mustActivation(t, spoof)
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
	facts := mustActivation(t, gc)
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

	facts := mustActivation(t, gc)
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
						"socket_paths": map[string]any{"type": "array"},
					},
				},
			},
		},
	})
	facts := mustActivation(t, gc)
	if facts["paintedwolf.supports_socket_paths"] != true || facts["paintedwolf.missing_capability_socket_paths"] != true {
		t.Fatalf("expected projected socket_paths to remain supported/missing, got %v / %v", facts["paintedwolf.supports_socket_paths"], facts["paintedwolf.missing_capability_socket_paths"])
	}
	for _, stripped := range []string{"local_listen", "loopback_connect"} {
		if facts["paintedwolf.supports_"+stripped] != false || facts["paintedwolf.missing_capability_"+stripped] != false {
			t.Fatalf("expected stripped %s capability to be false, got supports=%v missing=%v", stripped, facts["paintedwolf.supports_"+stripped], facts["paintedwolf.missing_capability_"+stripped])
		}
	}
	for _, stripped := range []string{"credential_store", "host_execution", "process_control", "read_path"} {
		if facts["paintedwolf.missing_capability_"+stripped] != false {
			t.Fatalf("expected stripped %s missing_capability to be false, got %v", stripped, facts["paintedwolf.missing_capability_"+stripped])
		}
	}
	admitted, _ := facts["paintedwolf.capability_request_fields"].([]string)
	if !slices.Equal(admitted, []string{"socket_paths"}) {
		t.Fatalf("capability_request_fields = %v, want [socket_paths]", admitted)
	}
}

// Alternate hosts can omit an installed recovery field. They cannot acquire it
// from the installed catalog, or silently discard a genuinely unknown field.
func TestDerivedPublicationKeepsOneOmissionCatalogPerOccurrence(t *testing.T) {
	stock := InstalledEngineDeclaration()
	narrow := *stock
	narrow.HostFacts = slices.DeleteFunc(slices.Clone(stock.HostFacts), func(f HostFactDecl) bool {
		return f.Name == KeySocketPathReferences.Name || f.Name == KeySocketURLReferences.Name
	})
	bindings, err := narrow.HostBindingSet()
	testutil.FailErr(t, "resolve narrow host", err)
	occurrence := func() *FactPublisher {
		pub, err := bindings.NewPublisher(EvaluationContext{Anchor: AnchorToolRejected})
		testutil.FailErr(t, "new occurrence", err)
		return pub
	}
	emit := func(pub *FactPublisher, key FactKey[string]) error {
		return publishDerivedMap(pub, SocketReferencesSourceSymbol, map[string]any{key.Name: "socket"})
	}
	active := occurrence()
	testutil.FailErr(t, "omit installed path", emit(active, KeySocketPathReferences))
	previous := installedDeclaration.Load()
	t.Cleanup(func() { installedDeclaration.Store(previous) })
	testutil.FailErr(t, "switch host catalog", InstallEngineDeclaration(&narrow))
	testutil.FailErr(t, "omit URL in same occurrence", emit(active, KeySocketURLReferences))
	for _, key := range []FactKey[string]{KeySocketPathReferences, KeySocketURLReferences} {
		if _, published := active.values[key.Name]; published {
			t.Errorf("omitted field %s published by fallback", key.Name)
		}
		if err := emit(occurrence(), key); err == nil {
			t.Errorf("new occurrence silently discarded unknown %s", key.Name)
		}
	}
	gc := NewGuardContext()
	gc.Refusals.RefusedSocketPaths = []string{"/run/request.sock"}
	facts, err := activationWithDeclaration(gc, stock)
	testutil.FailErr(t, "project the captured stock declaration after reload", err)
	wantPath, wantURL := confine.SocketEndpointReferences(gc.Refusals.RefusedSocketPaths[0])
	if facts[KeySocketPathReferences.Name] != wantPath || facts[KeySocketURLReferences.Name] != wantURL {
		t.Fatal("captured declaration lost socket references after reload")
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
		fixes := make(map[PythonOutsideReadRoute]string, len(pythonOutsideReadRoutes))
		seenFixes := make(map[string]PythonOutsideReadRoute, len(pythonOutsideReadRoutes))
		for _, route := range pythonOutsideReadRoutes {
			if !route.Valid() {
				t.Fatalf("declared route %q reported invalid", route)
			}
			wantCommand := route == PythonOutsideReadRouteCommand
			wantRead := route == PythonOutsideReadRouteRead
			gc := NewGuardContext()
			gc.ObserveToolCall("python", map[string]any{})
			// Inject contradictory flags to prove single-source derivation overwrites them.
			gc.Invocation.PythonOutsideAttempts = 2
			gc.Invocation.PythonOutsideReadRoute = route
			gc.ObservationData = map[string]any{
				"python_outside_attempts":      int64(2),
				"python_outside_paths_display": `"/etc/passwd"`,
				"python_outside_withheld":      false,
				"python_folders_display":       "$repo",
				"python_outside_read_route":    string(route),
				"python_outside_route_command": !wantCommand,
				"python_outside_route_read":    !wantRead,
			}
			facts, err := ProjectActivation(gc)
			if err != nil {
				t.Fatalf("ProjectActivation: %v", err)
			}
			if facts["paintedwolf.python_outside_read_route"] != string(route) {
				t.Fatalf("route=%q projected read_route = %v, want %q", route, facts["paintedwolf.python_outside_read_route"], route)
			}
			if facts["paintedwolf.python_outside_route_command"] != wantCommand ||
				facts["paintedwolf.python_outside_route_read"] != wantRead {
				t.Fatalf("route=%q derived flags = (%v, %v), want (%v, %v)",
					route, facts["paintedwolf.python_outside_route_command"], facts["paintedwolf.python_outside_route_read"],
					wantCommand, wantRead)
			}
			res, err := pipe.EvaluateBlock(t.Context(), AnchorToolPost, gc)
			if err != nil {
				t.Fatalf("EvaluateBlock(route=%q): %v", route, err)
			}
			if res == nil || res.Decision == nil || res.Decision.Code != policycode.PythonPathOutsideFolders {
				t.Fatalf("route=%q did not emit PYTHON_PATH_OUTSIDE_FOLDERS: res=%+v", route, res)
			}
			fix := res.Decision.Copy["fix"]
			if fix == "" {
				t.Fatalf("route=%q produced empty fix copy", route)
			}
			if prev, dup := seenFixes[fix]; dup {
				t.Fatalf("routes %q and %q produced identical fix copy %q", prev, route, fix)
			}
			seenFixes[fix] = route
			fixes[route] = fix
		}
		if len(fixes) != len(pythonOutsideReadRoutes) {
			t.Fatalf("verified %d routes, want %d", len(fixes), len(pythonOutsideReadRoutes))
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
				gc.Invocation.PythonOutsideAttempts = 2
				if routeStr, ok := tc.route.(string); ok {
					gc.Invocation.PythonOutsideReadRoute = PythonOutsideReadRoute(routeStr)
				}
				gc.ObservationData = map[string]any{
					"python_outside_attempts":      int64(2),
					"python_outside_paths_display": `"/etc/passwd"`,
					"python_outside_withheld":      false,
					"python_folders_display":       "$repo",
					"python_outside_route_command": true,
					"python_outside_route_read":    true,
				}
				if tc.route != nil {
					gc.ObservationData["python_outside_read_route"] = tc.route
				}
				facts, err := ProjectActivation(gc)
				if err != nil {
					t.Fatalf("ProjectActivation: %v", err)
				}
				if got := facts["paintedwolf.python_outside_read_route"]; got != "" {
					t.Fatalf("invalid/absent route=%v projected read_route = %q, want empty", tc.route, got)
				}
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
				if res != nil && res.Decision != nil && res.Decision.Code == policycode.PythonPathOutsideFolders {
					t.Fatalf("invalid/absent route=%v must not fire PYTHON_PATH_OUTSIDE_FOLDERS", tc.route)
				}
			})
		}
	})
}
