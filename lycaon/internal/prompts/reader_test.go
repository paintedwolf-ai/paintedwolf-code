package prompts_test

import (
	"maps"
	"reflect"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/promptunit"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

func TestNewReaderRefusesIncompleteInput(t *testing.T) {
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	plan := toolsurface.Compile([]string{"command"}, nil)

	for _, tc := range []struct {
		name string
		host prompts.HostFacts
		turn prompts.TurnProjection
	}{
		{
			name: "nil profiles",
			turn: prompts.TurnProjection{ProfileID: "implement", Plan: plan},
		},
		{
			name: "empty profile ID",
			host: prompts.HostFacts{Profiles: profiles, SessionMode: "agent"},
			turn: prompts.TurnProjection{Plan: plan},
		},
		{
			name: "unknown profile ID",
			host: prompts.HostFacts{Profiles: profiles, SessionMode: "agent"},
			turn: prompts.TurnProjection{ProfileID: "unknown_profile", Plan: plan},
		},
		{
			name: "request without compiled plan",
			host: prompts.HostFacts{Profiles: profiles, SessionMode: "agent"},
			turn: prompts.TurnProjection{ProfileID: prompts.CoordinatorProfileID, SurfaceID: "implement_investigate"},
		},
		{
			name: "worker request without compiled plan",
			host: prompts.HostFacts{Profiles: profiles, SessionMode: "agent"},
			turn: prompts.TurnProjection{ProfileID: "implement", Offered: []string{"command"}},
		},
		{
			name: "unknown surface ID",
			host: prompts.HostFacts{Profiles: profiles, SessionMode: "agent"},
			turn: prompts.TurnProjection{ProfileID: prompts.CoordinatorProfileID, SurfaceID: "unknown_surface", Plan: plan},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := prompts.NewReader(tc.host, tc.turn); err == nil {
				t.Fatalf("NewReader(%s) succeeded, want error", tc.name)
			}
		})
	}
}

// A reader holds the tools it is offered and their command reach; a tool it
// can only request is not held until it loads.
func TestReaderHeldComposesOfferedToolsAndReachMarks(t *testing.T) {
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)

	stopsJobs := toolcontract.ReachCommandTokenPrefix + string(toolcontract.TokenSessionProcessControl)
	withCommand := func(reach map[string]bool) map[string]bool {
		if !reach["command"] {
			return reach
		}
		for _, token := range []toolcontract.CommandToken{toolcontract.TokenAwaitHostCondition, toolcontract.TokenLoopbackProbe, toolcontract.TokenRegisterSubscription} {
			reach[toolcontract.ReachCommandTokenPrefix+string(token)] = true
		}
		return reach
	}
	for _, tc := range []struct {
		name            string
		profileID       string
		surfaceID       string
		offered         []string
		requestable     []string
		wantRequestable []string
		wantHeld        map[string]bool
		wantReachable   map[string]bool
	}{
		{
			name:            "coordinator investigate with command offered",
			profileID:       prompts.CoordinatorProfileID,
			surfaceID:       "implement_investigate",
			offered:         []string{"command", "recall"},
			requestable:     []string{"fetch_url"},
			wantRequestable: []string{"fetch_url"},
			wantHeld: map[string]bool{
				"command":                             true,
				stopsJobs:                             true,
				"recall":                              true,
				toolcontract.ReachCommandMutation:     true,
				toolcontract.ReachCommandExternalExec: true,
				toolcontract.ReachCommandExternalExecSelector: true,
				toolcontract.ReachCommandNetworkEgress:        true,
			},
			wantReachable: map[string]bool{
				"command":                             true,
				stopsJobs:                             true,
				"recall":                              true,
				"fetch_url":                           true,
				toolcontract.ReachCommandMutation:     true,
				toolcontract.ReachCommandExternalExec: true,
				toolcontract.ReachCommandExternalExecSelector: true,
				toolcontract.ReachCommandNetworkEgress:        true,
			},
		},
		{
			name:            "coordinator decision adjudicate with command requestable",
			profileID:       prompts.CoordinatorProfileID,
			surfaceID:       "decision_adjudicate",
			offered:         []string{"recall"},
			requestable:     []string{"command"},
			wantRequestable: []string{"command"},
			wantHeld: map[string]bool{
				"recall": true,
			},
			wantReachable: map[string]bool{
				"recall":                          true,
				"command":                         true,
				stopsJobs:                         true,
				toolcontract.ReachCommandMutation: true,
			},
		},
		{
			name:        "coordinator routing without command",
			profileID:   prompts.CoordinatorProfileID,
			surfaceID:   "implement_routing",
			offered:     []string{"recall", "task"},
			requestable: nil,
			wantHeld: map[string]bool{
				"recall": true,
				"task":   true,
			},
			wantReachable: map[string]bool{
				"recall": true,
				"task":   true,
			},
		},
		{
			name:            "worker explore_readonly with command offered",
			profileID:       "explore_readonly",
			offered:         []string{"command"},
			requestable:     []string{"page_open"},
			wantRequestable: []string{"page_open"},
			wantHeld: map[string]bool{
				"command": true,
				stopsJobs: true,
			},
			wantReachable: map[string]bool{
				"command":   true,
				stopsJobs:   true,
				"page_open": true,
			},
		},
		{
			name:            "worker implement with command requestable",
			profileID:       "implement",
			offered:         []string{"recall", "request_tools"},
			requestable:     []string{"command"},
			wantRequestable: []string{"command"},
			wantHeld: map[string]bool{
				"recall":        true,
				"request_tools": true,
			},
			wantReachable: map[string]bool{
				"recall":                              true,
				"request_tools":                       true,
				"command":                             true,
				stopsJobs:                             true,
				toolcontract.ReachCommandMutation:     true,
				toolcontract.ReachCommandExternalExec: true,
				toolcontract.ReachCommandExternalExecSelector: true,
				toolcontract.ReachCommandNetworkEgress:        true,
			},
		},
		{
			name:            "worker explore_readonly with command requestable",
			profileID:       "explore_readonly",
			offered:         []string{"recall", "request_tools"},
			requestable:     []string{"command"},
			wantRequestable: []string{"command"},
			wantHeld: map[string]bool{
				"recall":        true,
				"request_tools": true,
			},
			wantReachable: map[string]bool{
				"recall":        true,
				"request_tools": true,
				"command":       true,
				stopsJobs:       true,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			plan := toolsurface.Compile(tc.offered, tc.requestable)
			reader, err := prompts.NewReader(prompts.HostFacts{
				Profiles:    profiles,
				RootCount:   1,
				WebSearch:   true,
				SessionMode: "agent",
			}, prompts.TurnProjection{
				ProfileID: tc.profileID,
				SurfaceID: tc.surfaceID,
				Plan:      plan,
				Offered:   plan.ImmediateNames(),
			})
			testutil.FailErr(t, "NewReader", err)

			if got := reader.Requestable(); !slices.Equal(got, tc.wantRequestable) {
				t.Fatalf("Requestable() = %v, want %v", got, tc.wantRequestable)
			}
			if got := reader.Held(); !reflect.DeepEqual(got, withCommand(tc.wantHeld)) {
				t.Fatalf("Held() = %v, want %v", got, tc.wantHeld)
			}
			if got := reader.Reachable(); !reflect.DeepEqual(got, withCommand(tc.wantReachable)) {
				t.Fatalf("Reachable() = %v, want %v", got, tc.wantReachable)
			}
		})
	}
}

// A surface may list a tool an owned coordinator profile no longer allows: it
// is neither requestable nor on the floor for the reader.
func TestReaderReachFollowsTheProfileOverTheSurface(t *testing.T) {
	stock, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	profiles := slices.Clone(stock)
	for i := range profiles {
		if profiles[i].ID != prompts.CoordinatorProfileID {
			continue
		}
		profiles[i].Tools = maps.Clone(profiles[i].Tools)
		profiles[i].StickyTools = maps.Clone(profiles[i].StickyTools)
		for _, name := range []string{"page_open", "command"} {
			delete(profiles[i].Tools, name)
			delete(profiles[i].StickyTools, name)
		}
	}
	plan := toolsurface.Compile([]string{"recall", "command"}, []string{"page_open", "fetch_url"})
	for _, tc := range []struct {
		name            string
		profiles        []sandbox.ToolProfile
		offered         []string
		wantRequestable []string
		wantFloor       bool
	}{
		{name: "stock profile", profiles: stock, offered: []string{"command", "recall"}, wantRequestable: []string{"fetch_url", "page_open"}, wantFloor: true},
		{name: "profile without page_open or command", profiles: profiles, offered: []string{"recall"}, wantRequestable: []string{"fetch_url"}, wantFloor: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader, err := prompts.NewReader(prompts.HostFacts{Profiles: tc.profiles, RootCount: 1, WebSearch: true, SessionMode: "agent"}, prompts.TurnProjection{
				ProfileID: prompts.CoordinatorProfileID,
				SurfaceID: "implement_investigate",
				Plan:      plan,
				Offered:   tc.offered,
			})
			testutil.FailErr(t, "NewReader", err)
			if got := reader.Requestable(); !reflect.DeepEqual(got, tc.wantRequestable) {
				t.Fatalf("Requestable() = %v, want %v", got, tc.wantRequestable)
			}
			vars, err := prompts.Vars(reader, nil)
			testutil.FailErr(t, "Vars", err)
			if got := vars["command_on_floor"]; got != tc.wantFloor {
				t.Fatalf("command_on_floor = %v, want %v", got, tc.wantFloor)
			}
		})
	}
}

// can_run.<program> follows command reach: no program runs without command,
// a pure program runs under command, and a mutating program needs the
// mutation effect.
func TestReaderCanRunFollowsCommandReach(t *testing.T) {
	stock, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	plan := toolsurface.Compile([]string{"recall", "command"}, nil)
	for _, tc := range []struct {
		name    string
		offered []string
	}{
		{name: "without command", offered: []string{"recall"}},
		{name: "with command", offered: []string{"command", "recall"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader, err := prompts.NewReader(prompts.HostFacts{Profiles: stock, RootCount: 1, SessionMode: "agent"}, prompts.TurnProjection{
				ProfileID: prompts.CoordinatorProfileID,
				SurfaceID: "implement_investigate",
				Plan:      plan,
				Offered:   tc.offered,
			})
			testutil.FailErr(t, "NewReader", err)
			vars, err := prompts.Vars(reader, nil)
			testutil.FailErr(t, "Vars", err)
			canRun, ok := vars["can_run"].(map[string]bool)
			if !ok || len(canRun) == 0 {
				t.Fatalf("can_run = %#v, want a map over declared programs", vars["can_run"])
			}
			holdsCommand := slices.Contains(tc.offered, "command")
			if canRun["echo"] != holdsCommand {
				t.Fatalf("can_run.echo = %v, want %v", canRun["echo"], holdsCommand)
			}
			if want := holdsCommand && vars["profile_command_mutation"] == true; canRun["chmod"] != want {
				t.Fatalf("can_run.chmod = %v, want %v", canRun["chmod"], want)
			}
		})
	}
	eff, err := extpacks.CatalogForConsumers()
	testutil.FailErr(t, "CatalogForConsumers", err)
	vocab, err := prompts.BuildReaderFactVocabulary(eff)
	testutil.FailErr(t, "BuildReaderFactVocabulary", err)
	if !vocab.AllowsReference("can_run.chmod") || vocab.AllowsReference("can_run.undeclared-program") {
		t.Fatal("can_run admits exactly the declared command programs")
	}
}

func TestVarsRefusesDeclaredAndReservedReaderFactsInOccurrence(t *testing.T) {
	reader, err := prompts.DeclaredReader(nil, "implement_investigate")
	testutil.FailErr(t, "DeclaredReader", err)

	if _, err := prompts.Vars(prompts.Reader{}, nil); err == nil {
		t.Fatal("Vars with zero Reader succeeded, want error")
	}

	for _, key := range []string{
		"surface_id",
		"root_count",
		"web_search_enabled",
		"caps.vision",
		"caps",
		"profile_has_read",
		"profile_custom_undeclared",
		"mints",
		"mints.read",
		"receipt_kind",
		"runner_custom",
		"agent_has_skill_custom",
		"visual_show_custom",
	} {
		t.Run(key, func(t *testing.T) {
			if _, err := prompts.Vars(reader, map[string]any{key: true}); err == nil {
				t.Fatalf("Vars accepted reader fact key %q in occurrence", key)
			}
		})
	}

	merged, err := prompts.Vars(reader, map[string]any{
		"project_dir":       "/tmp/repo",
		"progress_snapshot": "done",
	})
	testutil.FailErr(t, "Vars with occurrence keys", err)
	if merged["project_dir"] != "/tmp/repo" || merged["progress_snapshot"] != "done" {
		t.Fatalf("occurrence keys missing after Vars: %v", merged)
	}
	if merged["surface_id"] != "implement_investigate" {
		t.Fatalf("reader fact surface_id = %v, want implement_investigate", merged["surface_id"])
	}
}

// A command that reaches only the records counts as the command tool nowhere
// that programs, files or the network are meant.
func TestReaderTellsARecordsOnlyCommandApart(t *testing.T) {
	t.Parallel()
	for _, scope := range []recordrelations.CommandScope{recordrelations.CommandScopeUnscoped, recordrelations.CommandScopeRecords} {
		programs := scope == recordrelations.CommandScopeUnscoped
		reader, err := prompts.NewReader(prompts.HostFacts{
			Profiles: []sandbox.ToolProfile{{
				ID: "worker", Tools: map[string]bool{"command": true},
				CommandEffects: toolcontract.AllCommandEffects(), CommandScope: scope,
			}},
			RootCount:   1,
			SessionMode: "agent",
		}, prompts.TurnProjection{ProfileID: "worker", Declared: true})
		testutil.FailErr(t, "reader", err)
		facts := reader.Facts()
		if facts["profile_has_command"] != true {
			t.Errorf("scope %q: the command tool is not offered", scope)
		}
		for _, name := range []string{"command_runs_programs", "profile_command_mutation", "profile_command_external_exec", "profile_command_network_egress"} {
			if facts[name] != programs {
				t.Errorf("scope %q: %s = %v, want %t", scope, name, facts[name], programs)
			}
		}
		for program, records := range map[string]bool{"sqlite3": true, "cat": true, "rg": false, "git": false} {
			if got := reader.CanReachProgram(program); got != (programs || records) {
				t.Errorf("scope %q: %s is reachable = %t", scope, program, got)
			}
		}
		if got := (promptunit.Unit{Attaches: []string{"command"}}).AttachedTo(reader.Held()); got != programs {
			t.Errorf("scope %q: a unit about command is attached = %t, want %t", scope, got, programs)
		}
	}
}
