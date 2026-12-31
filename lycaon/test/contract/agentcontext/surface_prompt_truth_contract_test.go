package contract

import (
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/promptunit"
	"github.com/lycaon/lycaon/internal/sandbox"
	sessionprofiles "github.com/lycaon/lycaon/internal/session/profiles"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/toolfixture"
)

// commandEffectVariables maps each prompt variable to the effect it states.
var commandEffectVariables = map[string]toolcontract.CommandEffectClass{
	"profile_command_mutation":       toolcontract.CommandMutation,
	"profile_command_external_exec":  toolcontract.CommandExternalExec,
	"profile_command_network_egress": toolcontract.CommandNetworkEgress,
	"profile_has_terminal_capture":   toolcontract.CommandExternalExec,
}

func allowsEffect(t *testing.T, effects toolcontract.CommandEffects, class toolcontract.CommandEffectClass) bool {
	t.Helper()
	required, err := toolcontract.NewCommandEffects(class)
	contractcheck.FailErr(t, "compile effect", err)
	return effects.Allows(required)
}

// postureProfiles narrows every profile the way the sandbox does for a session
// in the posture.
func postureProfiles(profiles []sandbox.ToolProfile, posture toolcontract.CommandEffects) []sandbox.ToolProfile {
	out := slices.Clone(profiles)
	for i := range out {
		out[i].CommandEffects &= posture
	}
	return out
}

func profileByID(t *testing.T, profiles []sandbox.ToolProfile, id string) sandbox.ToolProfile {
	t.Helper()
	for _, profile := range profiles {
		if profile.ID == id {
			return profile
		}
	}
	t.Fatalf("tool profile %q not shipped", id)
	return sandbox.ToolProfile{}
}

// Every coordinator prompt states exactly the command effects the executor
// admits: the coordinator profile under the session posture, narrowed by the
// surface row.
func TestCoordinatorPromptVariablesStateAdmittedCommandEffects(t *testing.T) {
	surfaces, err := surfacecatalog.Load()
	contractcheck.FailErr(t, "load surfaces", err)
	shipped, err := sandbox.LoadToolProfiles()
	contractcheck.FailErr(t, "load tool profiles", err)
	postures, err := sessionprofiles.LoadPostureRegistry()
	contractcheck.FailErr(t, "load postures", err)
	sandboxCfg, err := sandbox.LoadConfig()
	contractcheck.FailErr(t, "load sandbox config", err)
	bootReg := toolfixture.ContractServeBootRegistry(t)
	engine := bundledPromptEngine()
	catalog, err := prompts.UnitCatalogForEngine(engine)
	contractcheck.FailErr(t, "unit catalog", err)
	for _, id := range api.AllSessionPostureValues() {
		posture, err := postures.Get(id)
		contractcheck.FailErr(t, "read posture", err)
		profiles := postureProfiles(shipped, posture.CommandEffects)
		exec := toolexecution.NewExecutor(toolprofiles.NewProfilePolicyEngine(sandbox.NewBoundary(sandboxCfg, profiles)), bootReg, toolprofiles.DefaultToolProfileID)
		coordinator := profileByID(t, profiles, prompts.CoordinatorProfileID)
		executor := toolexecution.NewExecutor(
			toolprofiles.NewProfilePolicyEngine(sandbox.NewBoundary(sandbox.Config{}, profiles)),
			tools.NewDefaultRegistry(),
			prompts.CoordinatorProfileID,
		)
		for _, surfaceID := range surfaces.SurfaceIDs() {
			t.Run(string(posture.ID)+"/"+surfaceID, func(t *testing.T) {
				row, err := surfaces.Surface(surfaceID)
				contractcheck.FailErr(t, "load surface", err)
				declared, err := toolcontract.NewCommandEffects(row.CommandEffects...)
				contractcheck.FailErr(t, "compile surface effects", err)
				admitted := coordinator.CommandEffects & declared
				programSurface, err := executor.Metadata.FreezeProgramSurface(t.Context(), platform.ToolFilter{
					ProfileID: prompts.CoordinatorProfileID,
					SurfaceID: surfaceID,
				}, nil)
				contractcheck.FailErr(t, "freeze program surface", err)
				execEffects := programSurface.Effects()
				plan, err := prompts.CompileSurfacePlan(surfaceID, 1)
				contractcheck.FailErr(t, "compile surface plan", err)
				reader, err := prompts.NewReader(prompts.HostFacts{
					Profiles:  profiles,
					RootCount: 1,
				}, prompts.TurnProjection{
					ProfileID: prompts.CoordinatorProfileID,
					SurfaceID: surfaceID,
					Plan:      plan,
					Offered:   (plan).ImmediateNames(),
				})
				contractcheck.FailErr(t, "new reader", err)
				if reader.Effects() != execEffects || reader.Effects() != admitted {
					t.Fatalf("reader.Effects() = %v, executor = %v, admitted = %v", reader.Effects().Classes(), execEffects.Classes(), admitted.Classes())
				}
				assertCommandMetaMatchesReader(t, exec, platform.ToolFilter{
					ProfileID: prompts.CoordinatorProfileID,
					SurfaceID: surfaceID,
				}, reader)

				vars := map[string]any{}
				mergeReachableSkillRoster(t, vars, reader)
				contractcheck.FailErr(t, "merge prompt vars", prompts.MergeCoordinatorPromptVars(surfaceID, prompts.ExecutionModePromptTransition{}, "", vars))
				vars, err = prompts.Vars(reader, vars)
				contractcheck.FailErr(t, "prompts.Vars", err)
				offered := reader.Offered()
				commandOffered := slices.Contains(offered, "command")
				for name, class := range commandEffectVariables {
					want := commandOffered && allowsEffect(t, admitted, class)
					if got, ok := vars[name].(bool); !ok || got != want {
						t.Errorf("%s = %v, want %v (admitted %v)", name, vars[name], want, admitted.Classes())
					}
				}

				assertCatalogUnitSelection(t, catalog, reader)
				mints, _ := vars["mints"].(map[string]bool)
				if got := mints["tui"]; got != (vars["profile_has_terminal_capture"] == true) {
					t.Errorf("mints[tui] = %v, want %v", got, vars["profile_has_terminal_capture"] == true)
				}
				if vars["profile_command_mutation"] == false && !slices.Contains(offered, "apply_patch") {
					if mints["edit"] || mints["replace"] || mints["rewrite"] || mints["delete"] {
						t.Errorf("read-only command surface claims mutating mints: %v", mints)
					}
				}
			})
		}
	}
}

// Worker prompts state the effects their own profile declares under the posture.
func TestWorkerPromptVariablesStateAdmittedCommandEffects(t *testing.T) {
	shipped, err := sandbox.LoadToolProfiles()
	contractcheck.FailErr(t, "load tool profiles", err)
	postures, err := sessionprofiles.LoadPostureRegistry()
	contractcheck.FailErr(t, "load postures", err)
	sandboxCfg, err := sandbox.LoadConfig()
	contractcheck.FailErr(t, "load sandbox config", err)
	bootReg := toolfixture.ContractServeBootRegistry(t)
	catalog, err := prompts.UnitCatalogForEngine(bundledPromptEngine())
	contractcheck.FailErr(t, "unit catalog", err)
	for _, id := range api.AllSessionPostureValues() {
		posture, err := postures.Get(id)
		contractcheck.FailErr(t, "read posture", err)
		profiles := postureProfiles(shipped, posture.CommandEffects)
		exec := toolexecution.NewExecutor(toolprofiles.NewProfilePolicyEngine(sandbox.NewBoundary(sandboxCfg, profiles)), bootReg, toolprofiles.DefaultToolProfileID)
		for _, profile := range profiles {
			if profile.ID == prompts.CoordinatorProfileID {
				continue
			}
			t.Run(string(posture.ID)+"/"+profile.ID, func(t *testing.T) {
				executor := toolexecution.NewExecutor(
					toolprofiles.NewProfilePolicyEngine(sandbox.NewBoundary(sandbox.Config{}, profiles)),
					tools.NewDefaultRegistry(),
					profile.ID,
				)
				programSurface, err := executor.Metadata.FreezeProgramSurface(t.Context(), platform.ToolFilter{
					ProfileID: profile.ID,
				}, nil)
				contractcheck.FailErr(t, "freeze worker program surface", err)
				reader, err := prompts.NewReader(prompts.HostFacts{
					Profiles:  profiles,
					RootCount: 1,
					WebSearch: true,
				}, prompts.TurnProjection{
					ProfileID: profile.ID,
					Declared:  true,
				})
				contractcheck.FailErr(t, "new worker reader", err)
				if reader.Effects() != programSurface.Effects() || reader.Effects() != profile.CommandEffects {
					t.Fatalf("worker reader.Effects() = %v, executor = %v, want %v", reader.Effects().Classes(), programSurface.Effects().Classes(), profile.CommandEffects.Classes())
				}
				assertCommandMetaMatchesReader(t, exec, platform.ToolFilter{ProfileID: profile.ID}, reader)
				assertCatalogUnitSelection(t, catalog, reader)
				vars := reader.Facts()
				commandOffered, _ := vars["profile_has_command"].(bool)
				for name, class := range commandEffectVariables {
					want := commandOffered && allowsEffect(t, profile.CommandEffects, class)
					if got, ok := vars[name].(bool); !ok || got != want {
						t.Errorf("%s = %v, want %v (declared %v)", name, vars[name], want, profile.CommandEffects.Classes())
					}
				}
			})
		}
	}
}

func assertCatalogUnitSelection(t *testing.T, catalog promptunit.Catalog, reader prompts.Reader) {
	t.Helper()
	sel := reader.Selection()
	rendered := catalog.Rendered(sel)
	selected := make(map[string]bool)
	for _, units := range rendered {
		for _, u := range units {
			selected[u.ID] = true
		}
	}
	for _, u := range catalog.Units() {
		want := u.HostsFor(sel.Host) && u.ModeFits(sel.Mode) && (len(u.Attaches) == 0 || u.AttachedTo(sel.Held))
		if got := selected[u.ID]; got != want {
			t.Errorf("unit %s selected = %v, want %v (host=%s mode=%s attaches=%v)", u.ID, got, want, sel.Host, sel.Mode, u.Attaches)
		}
	}
}

func assertCommandMetaMatchesReader(t *testing.T, exec *toolexecution.Executor, filter platform.ToolFilter, reader prompts.Reader) {
	t.Helper()
	metas, err := exec.Metadata.List(t.Context(), filter)
	contractcheck.FailErr(t, "Metadata.List", err)
	var cmd *tools.ToolMeta
	for i := range metas {
		if metas[i].Name == "command" {
			cmd = &metas[i]
			break
		}
	}
	if cmd == nil {
		return
	}
	wantParts := []string{"base"}
	effects := reader.Effects()
	if allowsEffect(t, effects, toolcontract.CommandMutation) {
		wantParts = append(wantParts, "mutation")
	}
	wantArgs := allowsEffect(t, effects, toolcontract.CommandExternalExec)
	if wantArgs {
		wantParts = append(wantParts, "external_exec")
		if reader.CanReachProgram("cat") {
			wantParts = append(wantParts, "external_exec_read")
		}
		wantParts = append(wantParts, "external_exec_selector")
	}
	if allowsEffect(t, effects, toolcontract.CommandNetworkEgress) {
		wantParts = append(wantParts, "network_egress")
	}
	if !slices.Equal(cmd.DescriptionParts, wantParts) {
		t.Errorf("command DescriptionParts = %v, want %v", cmd.DescriptionParts, wantParts)
	}
	for _, key := range wantParts {
		if key == "base" {
			continue
		}
		frag := strings.TrimSpace(cmd.DescriptionEffects[key])
		if frag == "" {
			t.Errorf("bundled command schema missing description_effects[%q]", key)
			continue
		}
		if !strings.Contains(cmd.Description, frag) {
			t.Errorf("projected command Description missing selected fragment %q (%q): %q", key, frag, cmd.Description)
		}
	}
	for key, raw := range cmd.DescriptionEffects {
		if slices.Contains(wantParts, key) {
			continue
		}
		if frag := strings.TrimSpace(raw); frag != "" && strings.Contains(cmd.Description, frag) {
			t.Errorf("projected command Description leaked unselected fragment %q (%q): %q", key, frag, cmd.Description)
		}
	}
	props, _ := cmd.ArgsSchema["properties"].(map[string]any)
	for _, arg := range []string{"capability_request", "secret_use", "snapshot_capture", "socks_proxy", "terminal_capture", "verification"} {
		_, present := props[arg]
		if present != wantArgs {
			t.Errorf("command arg %q present = %v, want %v", arg, present, wantArgs)
		}
	}
}

func TestCommandDescriptionProjectionEmitsSelectedFragments(t *testing.T) {
	synthetic := tools.ToolMeta{
		Name:        "command",
		Description: "BASE_SENTINEL",
		DescriptionEffects: map[string]string{
			"mutation":               "MUTATION_SENTINEL",
			"external_exec":          "EXT_EXEC_SENTINEL",
			"external_exec_read":     "EXT_READ_SENTINEL",
			"external_exec_selector": "EXT_SELECTOR_SENTINEL",
			"network_egress":         "NET_EGRESS_SENTINEL",
		},
	}
	mustEffects := func(classes ...toolcontract.CommandEffectClass) toolcontract.CommandEffects {
		if len(classes) == 0 {
			return 0
		}
		eff, err := toolcontract.NewCommandEffects(classes...)
		contractcheck.FailErr(t, "compile effects", err)
		return eff
	}

	cases := []struct {
		name           string
		effects        toolcontract.CommandEffects
		externalHidden bool
		canPipeRead    bool
		wantIncluded   []string
		wantExcluded   []string
	}{
		{
			name:         "read_only",
			effects:      mustEffects(),
			canPipeRead:  true,
			wantIncluded: []string{"BASE_SENTINEL"},
			wantExcluded: []string{"MUTATION_SENTINEL", "EXT_EXEC_SENTINEL", "EXT_READ_SENTINEL", "EXT_SELECTOR_SENTINEL", "NET_EGRESS_SENTINEL"},
		},
		{
			name:         "mutation_only",
			effects:      mustEffects(toolcontract.CommandMutation),
			canPipeRead:  true,
			wantIncluded: []string{"BASE_SENTINEL", "MUTATION_SENTINEL"},
			wantExcluded: []string{"EXT_EXEC_SENTINEL", "EXT_READ_SENTINEL", "EXT_SELECTOR_SENTINEL", "NET_EGRESS_SENTINEL"},
		},
		{
			name:           "external_exec_with_cat_and_selector",
			effects:        mustEffects(toolcontract.CommandExternalExec),
			externalHidden: false,
			canPipeRead:    true,
			wantIncluded:   []string{"BASE_SENTINEL", "EXT_EXEC_SENTINEL", "EXT_READ_SENTINEL", "EXT_SELECTOR_SENTINEL"},
			wantExcluded:   []string{"MUTATION_SENTINEL", "NET_EGRESS_SENTINEL"},
		},
		{
			name:           "external_exec_denied_cat",
			effects:        mustEffects(toolcontract.CommandExternalExec),
			externalHidden: false,
			canPipeRead:    false,
			wantIncluded:   []string{"BASE_SENTINEL", "EXT_EXEC_SENTINEL", "EXT_SELECTOR_SENTINEL"},
			wantExcluded:   []string{"EXT_READ_SENTINEL", "MUTATION_SENTINEL", "NET_EGRESS_SENTINEL"},
		},
		{
			name:           "external_exec_hidden_selector",
			effects:        mustEffects(toolcontract.CommandExternalExec),
			externalHidden: true,
			canPipeRead:    true,
			wantIncluded:   []string{"BASE_SENTINEL", "EXT_EXEC_SENTINEL", "EXT_READ_SENTINEL"},
			wantExcluded:   []string{"EXT_SELECTOR_SENTINEL", "MUTATION_SENTINEL", "NET_EGRESS_SENTINEL"},
		},
		{
			name:         "network_egress_only",
			effects:      mustEffects(toolcontract.CommandNetworkEgress),
			canPipeRead:  true,
			wantIncluded: []string{"BASE_SENTINEL", "NET_EGRESS_SENTINEL"},
			wantExcluded: []string{"MUTATION_SENTINEL", "EXT_EXEC_SENTINEL", "EXT_READ_SENTINEL", "EXT_SELECTOR_SENTINEL"},
		},
		{
			name:           "all_effects",
			effects:        mustEffects(toolcontract.CommandMutation, toolcontract.CommandExternalExec, toolcontract.CommandNetworkEgress),
			externalHidden: false,
			canPipeRead:    true,
			wantIncluded:   []string{"BASE_SENTINEL", "MUTATION_SENTINEL", "EXT_EXEC_SENTINEL", "EXT_READ_SENTINEL", "EXT_SELECTOR_SENTINEL", "NET_EGRESS_SENTINEL"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			projected := toolexecution.ProjectCommandMeta(synthetic, tc.effects, tc.externalHidden, tc.canPipeRead)
			for _, want := range tc.wantIncluded {
				if !strings.Contains(projected.Description, want) {
					t.Errorf("projected.Description = %q, missing %q", projected.Description, want)
				}
			}
			for _, forbid := range tc.wantExcluded {
				if strings.Contains(projected.Description, forbid) {
					t.Errorf("projected.Description = %q, unexpectedly contains %q", projected.Description, forbid)
				}
			}
		})
	}
}
