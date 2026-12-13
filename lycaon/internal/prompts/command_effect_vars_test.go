package prompts_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

func toolSetMap(names []string) map[string]bool {
	m := make(map[string]bool, len(names))
	for _, n := range names {
		m[n] = true
	}
	return m
}

func effectSet(t *testing.T, classes ...toolcontract.CommandEffectClass) toolcontract.CommandEffects {
	t.Helper()
	effects, err := toolcontract.NewCommandEffects(classes...)
	testutil.FailErr(t, "compile effects", err)
	return effects
}

func TestReaderProjectsEachCommandEffect(t *testing.T) {
	const (
		ro  = toolcontract.CommandReadOnly
		mut = toolcontract.CommandMutation
		exe = toolcontract.CommandExternalExec
		net = toolcontract.CommandNetworkEgress
	)
	for _, tc := range []struct {
		name                    string
		offered                 []string
		effects                 []toolcontract.CommandEffectClass
		mutation, exec, network bool
	}{
		{"empty set", []string{"command"}, nil, false, false, false},
		{"read only", []string{"command"}, []toolcontract.CommandEffectClass{ro}, false, false, false},
		{"mutation", []string{"command"}, []toolcontract.CommandEffectClass{ro, mut}, true, false, false},
		{"mutation and programs", []string{"command"}, []toolcontract.CommandEffectClass{ro, mut, exe}, true, true, false},
		{"network only", []string{"command"}, []toolcontract.CommandEffectClass{ro, net}, false, false, true},
		{"everything", []string{"command"}, []toolcontract.CommandEffectClass{ro, mut, exe, net}, true, true, true},
		{"command not offered", []string{"recall"}, []toolcontract.CommandEffectClass{ro, mut, exe, net}, false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reader, err := prompts.NewReader(prompts.HostFacts{
				Profiles: []sandbox.ToolProfile{{
					ID:             "worker",
					Tools:          toolSetMap(tc.offered),
					CommandEffects: effectSet(t, tc.effects...),
				}},
			}, prompts.TurnProjection{
				ProfileID: "worker",
				Plan:      toolsurface.Compile(tc.offered, nil),
				Offered:   (toolsurface.Compile(tc.offered, nil)).ImmediateNames(),
			})
			testutil.FailErr(t, "new reader", err)
			vars := reader.Facts()
			for name, want := range map[string]bool{
				"profile_command_mutation":       tc.mutation,
				"profile_command_external_exec":  tc.exec,
				"profile_command_network_egress": tc.network,
				"profile_has_terminal_capture":   tc.exec,
			} {
				if got, ok := vars[name].(bool); !ok || got != want {
					t.Errorf("%s = %v, want %v", name, vars[name], want)
				}
			}
			facts := prompts.ExtractCommandGuidanceFacts(vars)
			for _, name := range []string{"profile_command_mutation", "profile_command_external_exec", "profile_command_network_egress"} {
				if facts[name] != vars[name] {
					t.Errorf("recorded fact %s = %v, variable %v", name, facts[name], vars[name])
				}
			}
		})
	}
}

func TestCommandMutationGuidanceMatchesProfileAndReach(t *testing.T) {
	readOnly := effectSet(t, toolcontract.CommandReadOnly)
	mutating := effectSet(t, toolcontract.CommandReadOnly, toolcontract.CommandMutation)
	cases := []struct {
		name               string
		profileTools       map[string]bool
		effects            toolcontract.CommandEffects
		offered            []string
		wantProfileMutates bool
		wantRequestMutates bool
		wantHasWriteTools  bool
	}{
		{
			name:               "read_only_command",
			profileTools:       map[string]bool{"command": true},
			effects:            readOnly,
			offered:            []string{"command"},
			wantProfileMutates: false,
			wantRequestMutates: false,
			wantHasWriteTools:  false,
		},
		{
			name:               "mutation_enabled_command",
			profileTools:       map[string]bool{"command": true},
			effects:            mutating,
			offered:            []string{"command"},
			wantProfileMutates: true,
			wantRequestMutates: true,
			wantHasWriteTools:  true,
		},
		{
			name:               "withheld_command",
			profileTools:       map[string]bool{"command": true, "read": true},
			effects:            mutating,
			offered:            []string{"read"},
			wantProfileMutates: true,
			wantRequestMutates: false,
			wantHasWriteTools:  false,
		},
		{
			name:               "retired_standalone_python_grants_no_mutation_authority",
			profileTools:       map[string]bool{"python": true},
			effects:            mutating,
			offered:            []string{"python"},
			wantProfileMutates: false,
			wantRequestMutates: false,
			wantHasWriteTools:  false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			profile := sandbox.ToolProfile{
				ID:             "worker",
				Tools:          tc.profileTools,
				CommandEffects: tc.effects,
			}
			reader, err := prompts.NewReader(prompts.HostFacts{Profiles: []sandbox.ToolProfile{profile}}, prompts.TurnProjection{
				ProfileID: profile.ID,
				Plan:      toolsurface.Compile(tc.offered, nil),
				Offered:   tc.offered,
			})
			testutil.FailErr(t, "freeze reader", err)
			facts := reader.Facts()
			if got := prompts.ToolProfileMutationCapable(profile); got != tc.wantProfileMutates {
				t.Errorf("profile mutation capability = %t, want %t", got, tc.wantProfileMutates)
			}
			if got := facts["profile_mutation_capable"]; got != tc.wantRequestMutates {
				t.Errorf("profile_mutation_capable = %v, want %t", got, tc.wantRequestMutates)
			}
			if got := facts["profile_has_write_tools"]; got != tc.wantHasWriteTools {
				t.Errorf("profile_has_write_tools = %v, want %t", got, tc.wantHasWriteTools)
			}
		})
	}
}

func TestCommandEffectRestrictionsIntersect(t *testing.T) {
	offered := []string{"command"}
	reaches := effectSet(t, toolcontract.CommandReadOnly, toolcontract.CommandExternalExec, toolcontract.CommandNetworkEgress)
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles: []sandbox.ToolProfile{{
			ID:             prompts.CoordinatorProfileID,
			Tools:          toolSetMap(offered),
			CommandEffects: reaches,
		}},
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		SurfaceID: "decision_adjudicate",
		Plan:      toolsurface.Compile(offered, nil),
		Offered:   (toolsurface.Compile(offered, nil)).ImmediateNames(),
	})
	testutil.FailErr(t, "new reader", err)
	vars := reader.Facts()
	for _, name := range []string{"profile_command_mutation", "profile_command_external_exec", "profile_command_network_egress", "profile_has_terminal_capture"} {
		if vars[name] != false {
			t.Fatalf("%s = %v after disjoint surface and profile restrictions", name, vars[name])
		}
	}
}

func TestDeclaredReaderEffectsFollowCatalogs(t *testing.T) {
	mutation := effectSet(t, toolcontract.CommandMutation)
	programs := effectSet(t, toolcontract.CommandExternalExec)
	for scope, want := range map[string][2]bool{
		"implement_investigate": {true, true},
		"decision_adjudicate":   {true, false},
		"implement_routing":     {false, false},
		"worker_readonly":       {false, false},
	} {
		reader, err := prompts.DeclaredReader(nil, scope)
		testutil.FailErr(t, "DeclaredReader "+scope, err)
		got := reader.Effects()
		if got.Allows(mutation) != want[0] || got.Allows(programs) != want[1] {
			t.Errorf("%s effects = %v", scope, got.Classes())
		}
	}
}

func TestCommandSurfaceAndAskCoordinatorGuidanceRenders(t *testing.T) {
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configlayout.FindModuleRoot()})
	roots := []projectroot.RootRef{
		{ID: "r1", Label: "app", Path: "/workspace/app", IsPrimary: true},
	}

	renderCommandSurface := func(t *testing.T, readOnly bool) string {
		t.Helper()
		offered := []string{"command", "command_output", "command_stop", "wait", "summarize", "survey_repo", "code_rewrite"}
		effects := toolcontract.AllCommandEffects()
		if readOnly {
			effects = effectSet(t, toolcontract.CommandReadOnly)
		}
		reader, err := prompts.NewReader(prompts.HostFacts{Profiles: []sandbox.ToolProfile{{
			ID:             prompts.CoordinatorProfileID,
			Tools:          toolSetMap(offered),
			CommandEffects: effects,
		}},
			RootCount: len(roots),
			HasGit:    true,
			WebSearch: true}, prompts.TurnProjection{ProfileID: prompts.CoordinatorProfileID,
			Plan:    toolsurface.Compile(offered, nil),
			Offered: offered})
		testutil.FailErr(t, "new reader", err)
		vars := prompts.AgentPromptSurfaceTemplateVars(prompts.AgentPromptSurface{
			SessionScratchDir: "/scratch/sess-1",
			Posture:           gate.PostureStrict,
		})
		prompts.MergeWorkspaceRootsVars(vars, roots, roots[0].ID)
		vars, err = prompts.Vars(reader, vars)
		testutil.FailErr(t, "merge reader vars", err)
		vars["command_on_floor"] = true
		out, err := engine.Render(context.Background(), "partials/command-surface.md", vars)
		testutil.FailErr(t, "render command-surface.md", err)
		return out
	}

	readOnlySurface := renderCommandSurface(t, true)
	for _, want := range []string{
		"`command_output`", "`next_cursor`", "`command_stop`", "`wait`", "`jobs`",
	} {
		if !strings.Contains(readOnlySurface, want) {
			t.Fatalf("read-only command-surface.md missing %q:\n%s", want, readOnlySurface)
		}
	}
	for _, forbidden := range []string{
		"replace-lines", "code-rewrite", "jq-edit", "kill %1", "kill $!", "`kill`",
	} {
		if strings.Contains(readOnlySurface, forbidden) {
			t.Fatalf("read-only command-surface.md leaked mutating guidance %q:\n%s", forbidden, readOnlySurface)
		}
	}
	if drift := prompts.RenderedProseStructureDrift(readOnlySurface); len(drift) > 0 {
		t.Fatalf("read-only command-surface.md prose drift: %v\n%s", drift, readOnlySurface)
	}

	mutatingSurface := renderCommandSurface(t, false)
	for _, want := range []string{
		"replace-lines", "code-rewrite", "jq-edit", "kill %1", "kill $!", "`kill`",
	} {
		if !strings.Contains(mutatingSurface, want) {
			t.Fatalf("mutating command-surface.md missing %q:\n%s", want, mutatingSurface)
		}
	}
	if drift := prompts.RenderedProseStructureDrift(mutatingSurface); len(drift) > 0 {
		t.Fatalf("mutating command-surface.md prose drift: %v\n%s", drift, mutatingSurface)
	}

	askReader, err := prompts.NewReader(prompts.HostFacts{Profiles: []sandbox.ToolProfile{{
		ID:             prompts.CoordinatorProfileID,
		Tools:          toolSetMap([]string{"command", "source_history", "task", "request_tools"}),
		CommandEffects: effectSet(t, toolcontract.CommandReadOnly),
	}},
		RootCount: 1,
		HasGit:    true,
		WebSearch: true}, prompts.TurnProjection{ProfileID: prompts.CoordinatorProfileID,
		Plan:    toolsurface.Compile([]string{"command", "source_history", "task", "request_tools"}, nil),
		Offered: []string{"command", "source_history", "task", "request_tools"}})
	testutil.FailErr(t, "new ask coordinator reader", err)
	askVars, err := prompts.Vars(askReader, nil)
	testutil.FailErr(t, "ask coordinator vars", err)
	askCoordinator, err := engine.Render(context.Background(), "agents/coordinator-surface-ask.md", askVars)
	testutil.FailErr(t, "render coordinator-surface-ask.md", err)
	if !strings.Contains(askCoordinator, "`command`") {
		t.Fatalf("coordinator-surface-ask.md missing command guidance:\n%s", askCoordinator)
	}
	if drift := prompts.RenderedProseStructureDrift(askCoordinator); len(drift) > 0 {
		t.Fatalf("coordinator-surface-ask.md prose drift: %v\n%s", drift, askCoordinator)
	}
}

func TestAskCoordinatorGuidancePairedSpecificityAndOmission(t *testing.T) {
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configlayout.FindModuleRoot()})
	allTools := []string{"command", "command_output", "command_stop", "source_history", "task", "request_tools", "wait", "summarize", "survey_repo"}

	renderAsk := func(t *testing.T, floor, deferred []string, rootCount int, hasGit bool) (string, string) {
		t.Helper()
		reader, err := prompts.NewReader(prompts.HostFacts{Profiles: []sandbox.ToolProfile{{
			ID:             prompts.CoordinatorProfileID,
			Tools:          toolSetMap(allTools),
			CommandEffects: effectSet(t, toolcontract.CommandReadOnly),
		}},
			RootCount: rootCount,
			HasGit:    hasGit,
			WebSearch: true}, prompts.TurnProjection{ProfileID: prompts.CoordinatorProfileID,
			SurfaceID: "observe_investigate",
			Plan:      toolsurface.Compile(floor, deferred),
			Offered:   floor})
		testutil.FailErr(t, "new reader", err)
		vars, err := prompts.Vars(reader, nil)
		testutil.FailErr(t, "reader vars", err)
		askOut, err := engine.Render(context.Background(), "agents/coordinator-surface-ask.md", vars)
		testutil.FailErr(t, "render coordinator-surface-ask.md", err)
		if drift := prompts.RenderedProseStructureDrift(askOut); len(drift) > 0 {
			t.Fatalf("coordinator-surface-ask.md prose drift: %v\n%s", drift, askOut)
		}
		cmdOut, err := engine.Render(context.Background(), "partials/command-surface.md", vars)
		testutil.FailErr(t, "render command-surface.md", err)
		if drift := prompts.RenderedProseStructureDrift(cmdOut); len(drift) > 0 {
			t.Fatalf("command-surface.md prose drift: %v\n%s", drift, cmdOut)
		}
		return askOut, cmdOut
	}

	// 1. Offered vs discoverable-only vs absent (varying tool reach one dimension at a time).
	floorOut, floorCmd := renderAsk(t, []string{"command", "source_history", "task"}, nil, 1, true)
	for _, want := range []string{
		"`command`",
		"`source_history`",
	} {
		if !strings.Contains(floorOut, want) {
			t.Fatalf("offered floor render missing %q:\n%s", want, floorOut)
		}
	}

	deferredOut, _ := renderAsk(t, []string{"request_tools"}, []string{"command", "source_history", "task"}, 1, true)
	for _, want := range []string{
		"`request_tools(need=\"command\")`",
		"`request_tools(need=\"source_history\")`",
		"`request_tools(need=\"task\")`",
	} {
		if !strings.Contains(deferredOut, want) {
			t.Fatalf("discoverable-only render missing %q:\n%s", want, deferredOut)
		}
	}
	for _, forbidden := range []string{
		"`command`",
		"`source_history`",
	} {
		if strings.Contains(deferredOut, forbidden) {
			t.Fatalf("discoverable-only render claimed offered floor tool %q:\n%s", forbidden, deferredOut)
		}
	}

	noFolderOut, _ := renderAsk(t, []string{"wait"}, nil, 0, false)
	for _, forbidden := range []string{"`command`", "`source_history`", "`task`", "Git status"} {
		if strings.Contains(noFolderOut, forbidden) {
			t.Fatalf("no-folder render leaked unreachable %q:\n%s", forbidden, noFolderOut)
		}
	}

	// 2. Single Git root vs non-Git root vs multi-root (varying only has_git / root_count).
	nonGitAsk, nonGitCmd := renderAsk(t, []string{"command", "source_history", "task"}, nil, 1, false)
	if !strings.Contains(nonGitAsk, "`command`") {
		t.Fatalf("non-Git Ask render missing file-read guidance:\n%s", nonGitAsk)
	}
	for _, forbidden := range []string{"Git status", "git status", "git diff"} {
		if strings.Contains(nonGitAsk, forbidden) || strings.Contains(nonGitCmd, forbidden) {
			t.Fatalf("non-Git render leaked Git guidance %q:\nask=%s\ncmd=%s", forbidden, nonGitAsk, nonGitCmd)
		}
	}

	multiGitAsk, multiGitCmd := renderAsk(t, []string{"command", "source_history", "task"}, nil, 2, true)
	if multiGitAsk == floorOut {
		t.Fatal("changing from one Git root to multiple roots did not change Ask guidance")
	}
	if multiGitCmd == floorCmd {
		t.Fatal("changing from one Git root to multiple roots did not change command guidance")
	}
}

func TestPythonManagedSecretReaderMatrix(t *testing.T) {
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configlayout.FindModuleRoot()})
	for _, profileID := range []string{prompts.CoordinatorProfileID, "worker"} {
		for _, offered := range []bool{false, true} {
			for _, resolver := range []bool{false, true} {
				for _, network := range []bool{false, true} {
					for _, secretField := range []bool{false, true} {
						t.Run(fmt.Sprintf("%s/offered=%t/resolver=%t/network=%t/secret_field=%t", profileID, offered, resolver, network, secretField), func(t *testing.T) {
							names := []string{"recall", "ask_user"}
							responseTypes := []any{"text"}
							if secretField {
								responseTypes = append(responseTypes, "secret")
							}
							schemas := map[string]map[string]any{"ask_user": {"type": "object", "properties": map[string]any{
								"response_type": map[string]any{"type": "string", "enum": responseTypes},
								"secret":        map[string]any{"type": "object"},
							}}}
							if offered {
								names = append(names, "command")
							}
							effects := effectSet(t, toolcontract.CommandMutation, toolcontract.CommandReadOnly)
							if network {
								effects |= effectSet(t, toolcontract.CommandNetworkEgress)
							}
							profile := sandbox.ToolProfile{ID: profileID, Tools: toolSetMap(names), CommandEffects: effects}
							host := prompts.HostFacts{Profiles: []sandbox.ToolProfile{profile}, PythonSession: toolcontract.PythonSession{HasProject: true}, PythonServices: toolcontract.PythonServices{Runtime: true, Resolver: resolver}, RootCount: 1}
							reader, err := prompts.NewReader(host, prompts.TurnProjection{
								ProfileID: profileID, Offered: names, ProjectedSchemas: schemas, Plan: toolsurface.Compile(names, nil),
							})
							testutil.FailErr(t, "create reader", err)
							facts := reader.Facts()
							want := offered && resolver && network
							if facts["python_resolves_secrets"] != want {
								t.Fatal("reader capability differs from request authority")
							}
							unit, err := engine.Render(t.Context(), "units/python-managed-requests", facts)
							testutil.FailErr(t, "render managed-secret unit", err)
							if strings.Contains(unit, `os.environ["NAME"]`) != want {
								t.Fatal("managed-secret sentence differs from request authority")
							}
							if strings.Contains(unit, "Never write a credential into code") != want ||
								strings.Contains(unit, "response_type: secret") != (want && secretField) ||
								strings.Contains(unit, "report that it is missing") != (want && !secretField) {
								t.Fatal("credential guidance does not match the accepted secret field")
							}
							t.Logf("rendered unit (%d bytes): %s", len(unit), unit)
						})
					}
				}
			}
		}
	}
}

func TestPythonSecretCapabilityRequiresEachAuthority(t *testing.T) {
	for _, missing := range []string{"none", "offer", "runtime", "resolver", "project", "ask", "mutation", "network", "read-scope", "read-only", "worker-without-branch", "write-worker"} {
		t.Run(missing, func(t *testing.T) {
			names := []string{"recall"}
			if missing != "offer" {
				names = append(names, "command")
			}
			classes := []toolcontract.CommandEffectClass{toolcontract.CommandReadOnly}
			if missing != "mutation" {
				classes = append(classes, toolcontract.CommandMutation)
			}
			if missing != "network" {
				classes = append(classes, toolcontract.CommandNetworkEgress)
			}
			source := toolcontract.PythonSource{
				ReadOnly: missing == "read-scope" || missing == "read-only",
				Worker:   missing == "read-scope" || missing == "worker-without-branch" || missing == "write-worker",
				OnBranch: missing == "read-scope" || missing == "write-worker",
			}
			profile := sandbox.ToolProfile{ID: "implement", Tools: toolSetMap(names), CommandEffects: effectSet(t, classes...)}
			host := prompts.HostFacts{
				PythonSession:  toolcontract.PythonSession{HasProject: missing != "project", AskMode: missing == "ask", Source: source},
				PythonServices: toolcontract.PythonServices{Runtime: missing != "runtime", Resolver: missing != "resolver"},
				Profiles:       []sandbox.ToolProfile{profile},
			}
			if missing == "ask" {
				host.SessionMode = "ask"
			}
			reader, err := prompts.NewReader(host, prompts.TurnProjection{ProfileID: "implement", Offered: names, Plan: toolsurface.Compile(names, nil)})
			testutil.FailErr(t, "create reader", err)
			want := missing == "none" || missing == "write-worker"
			unit, err := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{}).Render(t.Context(), "units/python-managed-requests", reader.Facts())
			testutil.FailErr(t, "render Python request guidance", err)
			if strings.Contains(unit, `os.environ["NAME"]`) != want || reader.Facts()["python_resolves_secrets"] != want {
				t.Fatal("Python request capability differs from the available authority")
			}
		})
	}
}

func TestBundledPythonOfferViewReaderCaptureAndInterleaving(t *testing.T) {
	effects := effectSet(t, toolcontract.CommandReadOnly, toolcontract.CommandMutation, toolcontract.CommandExternalExec)
	for _, profileID := range []string{prompts.CoordinatorProfileID, "implement"} {
		t.Run(profileID, func(t *testing.T) {
			names := []string{"command"}
			profile := sandbox.ToolProfile{ID: profileID, Tools: toolSetMap(names), CommandEffects: effects}

			// Interleave two request contexts with distinct image manifests.
			rA, err := prompts.NewReader(prompts.HostFacts{
				Profiles: []sandbox.ToolProfile{profile},
				PythonServices: toolcontract.PythonServices{
					Runtime:       true,
					ImageID:       "img-a",
					PublicImports: []string{"fpdf", "google.protobuf", "pypdf"},
				},
				RootCount: 1,
			}, prompts.TurnProjection{ProfileID: profileID, Offered: names, Plan: toolsurface.Compile(names, nil)})
			testutil.FailErr(t, "new reader A", err)

			rB, err := prompts.NewReader(prompts.HostFacts{
				Profiles: []sandbox.ToolProfile{profile},
				PythonServices: toolcontract.PythonServices{
					Runtime:       true,
					ImageID:       "img-b",
					PublicImports: []string{"openpyxl", "yaml"},
				},
				RootCount: 1,
			}, prompts.TurnProjection{ProfileID: profileID, Offered: names, Plan: toolsurface.Compile(names, nil)})
			testutil.FailErr(t, "new reader B", err)

			rEmpty, err := prompts.NewReader(prompts.HostFacts{
				Profiles: []sandbox.ToolProfile{profile},
				PythonServices: toolcontract.PythonServices{
					Runtime:       true,
					ImageID:       "img-empty",
					PublicImports: []string{},
				},
				RootCount: 1,
			}, prompts.TurnProjection{ProfileID: profileID, Offered: names, Plan: toolsurface.Compile(names, nil)})
			testutil.FailErr(t, "new reader empty", err)

			rUnavailable, err := prompts.NewReader(prompts.HostFacts{
				Profiles:       []sandbox.ToolProfile{profile},
				PythonServices: toolcontract.PythonServices{Runtime: false},
				RootCount:      1,
			}, prompts.TurnProjection{ProfileID: profileID, Offered: names, Plan: toolsurface.Compile(names, nil)})
			testutil.FailErr(t, "new reader unavailable", err)

			offerA := rA.CommandPythonOffer()
			offerB := rB.CommandPythonOffer()
			offerEmpty := rEmpty.CommandPythonOffer()
			offerUnavail := rUnavailable.CommandPythonOffer()

			if !offerA.BundledAvailable || strings.Join(offerA.PublicImports, ",") != "fpdf,google.protobuf,pypdf" {
				t.Fatalf("offerA = %+v", offerA)
			}
			if !offerB.BundledAvailable || strings.Join(offerB.PublicImports, ",") != "openpyxl,yaml" {
				t.Fatalf("offerB = %+v", offerB)
			}
			if !offerEmpty.BundledAvailable || offerEmpty.PublicImports == nil || len(offerEmpty.PublicImports) != 0 {
				t.Fatalf("offerEmpty must be available empty slice, got %+v", offerEmpty)
			}
			if offerUnavail.BundledAvailable || offerUnavail.PublicImports != nil {
				t.Fatalf("offerUnavail must be absent (nil), got %+v", offerUnavail)
			}
		})
	}
}
