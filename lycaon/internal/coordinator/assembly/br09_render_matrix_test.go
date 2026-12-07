package assembly

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/capability"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestBR09PromptDumpsAndRenderMatrix(t *testing.T) {
	ctx := t.Context()
	pe := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: kickTestRoot(t)})
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)

	receiptDir := strings.TrimSpace(os.Getenv("BR09_WRITE_RECEIPT_DIR"))
	if receiptDir != "" {
		testutil.FailErr(t, "mkdir receiptDir", os.MkdirAll(receiptDir, 0o755))
	}

	// 1. Step 1 prompt dumps for implement_park, implement_dispatch, implement_overlay_review.
	var dumpBuf strings.Builder
	dumpBuf.WriteString("# BR09 Step 1 Prompt Dumps (command on floor, read-only)\n\n")
	for _, surf := range []string{
		surface.SurfaceImplementPark,
		surface.SurfaceImplementDispatch,
		surface.SurfaceImplementOverlayReview,
	} {
		plan, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: surf}, 1)
		testutil.FailErr(t, "CompileToolPlan "+surf, err)
		roster := inject.ResolveAgentRoster(surf, spawn.AmbientAllowedAgents(), 1, false, true)
		reader, err := prompts.NewReader(prompts.HostFacts{
			SessionMode:    string(api.SessionModeAgent),
			Profiles:       profiles,
			RootCount:      1,
			HasGit:         true,
			HasAnyGitRoot:  true,
			WebSearch:      true,
			SpawnAllowlist: roster.Effective,
		}, prompts.TurnProjection{
			ProfileID: prompts.CoordinatorProfileID,
			SurfaceID: surf,
			Plan:      plan,
			Offered:   plan.ImmediateNames(),
		})
		testutil.FailErr(t, "NewReader "+surf, err)
		facts := reader.Facts()
		if facts["profile_has_command"] != true || facts["profile_command_mutation"] != false || facts["profile_command_external_exec"] != false {
			t.Fatalf("%s: unexpected command facts: has=%v mut=%v exec=%v",
				surf, facts["profile_has_command"], facts["profile_command_mutation"], facts["profile_command_external_exec"])
		}

		profile := surface.ResolveTurnProfileForSurface(surf, api.CoordinatorRunContext{}, &api.Session{Posture: api.SessionPostureBuild})
		rendered, err := renderStandingPrompt(ctx, pe, standingPromptInputs{
			Profile: standingProfileInputs{
				SurfaceID:       profile.SurfaceID,
				SurfaceTemplate: profile.SurfaceTemplate,
				ModeRefs:        profile.ModeRefs,
			},
			RootCount:         1,
			EffectiveAgents:   roster.Effective,
			WebSearchEnabled:  true,
			ExecutionMode:     surface.ExecutionModeFamily(surf),
			DirectWorkReturns: true,
			SiblingsInFlight:  1,
		}.withReader(reader))
		testutil.FailErr(t, "renderStandingPrompt "+surf, err)
		fmt.Fprintf(&dumpBuf, "## Surface `%s`\n\n", surf)
		fmt.Fprintf(&dumpBuf, "- `profile_has_command`: `%v`\n", facts["profile_has_command"])
		fmt.Fprintf(&dumpBuf, "- `profile_command_mutation`: `%v`\n", facts["profile_command_mutation"])
		fmt.Fprintf(&dumpBuf, "- `profile_command_external_exec`: `%v`\n", facts["profile_command_external_exec"])
		fmt.Fprintf(&dumpBuf, "- `rendered_bytes`: `%d`\n\n", len(rendered))
		// Render mode partial alone for crisp inspection.
		occ := map[string]any{}
		testutil.FailErr(t, "capability.MergeForTurn", capability.MergeForTurn(occ, reader, roster.Effective))
		testutil.FailErr(t, "MergeCoordinatorPromptVars", prompts.MergeCoordinatorPromptVars(surf, prompts.ExecutionModePromptTransition{
			DirectWorkReturns: true,
			SiblingsInFlight:  1,
		}, "", occ))
		vars, err := prompts.Vars(reader, occ)
		testutil.FailErr(t, "prompts.Vars", err)
		modeText, err := pe.Render(ctx, surface.ModeTemplateRef(profile.ModeRefs[0]), vars)
		testutil.FailErr(t, "render mode "+surf, err)
		fmt.Fprintf(&dumpBuf, "### Mode prompt (`%s`)\n\n```markdown\n%s\n```\n\n", profile.ModeRefs[0], strings.TrimSpace(modeText))
	}

	// 2. Full BR09 render matrix (oar-and-prompts-contract.md section 6).
	var matrixBuf strings.Builder
	matrixBuf.WriteString("# BR09 Render Matrix (I10 Evidence)\n\n")

	matrixBuf.WriteString("## 1. Mode Prompts (surface x siblings_in_flight x direct_work_returns)\n\n")
	for _, surf := range []string{
		surface.SurfaceImplementPark,
		surface.SurfaceImplementDispatch,
		surface.SurfaceImplementOverlayReview,
		surface.SurfaceImplementOverlayPromote,
	} {
		plan, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: surf}, 1)
		testutil.FailErr(t, "CompileToolPlan "+surf, err)
		roster := inject.ResolveAgentRoster(surf, spawn.AmbientAllowedAgents(), 1, false, true)
		reader, err := prompts.NewReader(prompts.HostFacts{
			SessionMode:    string(api.SessionModeAgent),
			Profiles:       profiles,
			RootCount:      1,
			HasGit:         true,
			HasAnyGitRoot:  true,
			WebSearch:      true,
			SpawnAllowlist: roster.Effective,
		}, prompts.TurnProjection{
			ProfileID: prompts.CoordinatorProfileID,
			SurfaceID: surf,
			Plan:      plan,
			Offered:   plan.ImmediateNames(),
		})
		testutil.FailErr(t, "NewReader "+surf, err)
		profile := surface.ResolveTurnProfileForSurface(surf, api.CoordinatorRunContext{}, &api.Session{Posture: api.SessionPostureBuild})
		for _, inFlight := range []int{0, 1, 3} {
			for _, dwr := range []bool{false, true} {
				occ := map[string]any{}
				testutil.FailErr(t, "capability.MergeForTurn", capability.MergeForTurn(occ, reader, roster.Effective))
				testutil.FailErr(t, "MergeCoordinatorPromptVars", prompts.MergeCoordinatorPromptVars(surf, prompts.ExecutionModePromptTransition{
					DirectWorkReturns: dwr,
					SiblingsInFlight:  inFlight,
				}, "", occ))
				vars, err := prompts.Vars(reader, occ)
				testutil.FailErr(t, "prompts.Vars", err)
				modeText, err := pe.Render(ctx, surface.ModeTemplateRef(profile.ModeRefs[0]), vars)
				testutil.FailErr(t, "render mode", err)
				fmt.Fprintf(&matrixBuf, "### `%s` | in_flight=%d | direct_work_returns=%v\n\n%s\n\n",
					surf, inFlight, dwr, strings.TrimSpace(modeText))
			}
		}
	}

	matrixBuf.WriteString("## 2. Transitions\n\n")
	transitions := []struct {
		label    string
		surf     string
		prev     string
		entered  string
		left     string
		dwr      bool
		inFlight int
	}{
		{"investigate->orchestrate (park, dwr=true)", surface.SurfaceImplementPark, "investigate", "orchestrate", "investigate", true, 1},
		{"investigate->orchestrate (review, dwr=true)", surface.SurfaceImplementOverlayReview, "investigate", "orchestrate", "investigate", true, 1},
		{"investigate->orchestrate (dispatch, dwr=false)", surface.SurfaceImplementDispatch, "investigate", "orchestrate", "investigate", false, 0},
		{"orchestrate->investigate (product_writes_allowed=true)", "implement_investigate", "orchestrate", "investigate", "orchestrate", true, 0},
		{"orchestrate->wrapup (product_writes_allowed=false)", "implement_synthesis", "orchestrate", "wrapup", "orchestrate", false, 0},
		{"orchestrate->orchestrate (declared workflow, dwr=false)", surface.SurfaceImplementDispatch, "orchestrate", "orchestrate", "", false, 0},
	}
	inj := prompts.NewInjectRenderer(pe)
	for _, tr := range transitions {
		plan, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: tr.surf}, 1)
		testutil.FailErr(t, "CompileToolPlan "+tr.surf, err)
		roster := inject.ResolveAgentRoster(tr.surf, spawn.AmbientAllowedAgents(), 1, false, true)
		reader, err := prompts.NewReader(prompts.HostFacts{
			SessionMode:    string(api.SessionModeAgent),
			Profiles:       profiles,
			RootCount:      1,
			HasGit:         true,
			HasAnyGitRoot:  true,
			WebSearch:      true,
			SpawnAllowlist: roster.Effective,
		}, prompts.TurnProjection{
			ProfileID: prompts.CoordinatorProfileID,
			SurfaceID: tr.surf,
			Plan:      plan,
			Offered:   plan.ImmediateNames(),
		})
		testutil.FailErr(t, "NewReader "+tr.surf, err)
		occ := map[string]any{}
		testutil.FailErr(t, "MergeCoordinatorPromptVars", prompts.MergeCoordinatorPromptVars(tr.surf, prompts.ExecutionModePromptTransition{
			ExecutionModePrevious: tr.prev,
			ExecutionModeEntered:  tr.entered,
			ExecutionModeLeft:     tr.left,
			DirectWorkReturns:     tr.dwr,
			SiblingsInFlight:      tr.inFlight,
		}, "", occ))
		block, err := anchor.RenderInformWithReader(ctx, anchor.InjectTransition, anchor.MatchContext{Surface: "coordinator", SessionID: "matrix"}, inj, reader, occ)
		testutil.FailErr(t, "RenderInformWithReader", err)
		fmt.Fprintf(&matrixBuf, "### %s (`product_writes_allowed=%v`, `direct_work_returns=%v`)\n\n%s\n\n",
			tr.label, occ["product_writes_allowed"], tr.dwr, strings.TrimSpace(block))
	}

	matrixBuf.WriteString("## 3. COORDINATOR_ORCHESTRATE_WRITE_DENIED Refusal Renders\n\n")
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "LoadHintConfigStock", err)
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(pe))
	fmtReject := guidance.NewStaticRejectFormatter(hints)
	routes := []struct {
		route string
		tool  string
		surf  string
	}{
		{"native_mkdir_or_write", "mkdir", surface.SurfaceImplementOverlayReview},
		{"command_effect_class", "command", surface.SurfaceImplementPark},
		{"command_redirect", "command", surface.SurfaceImplementDispatch},
		{"off_surface_mutating_tool", "write", surface.SurfaceImplementOverlayPromote},
	}
	for _, r := range routes {
		for _, canTask := range []bool{true, false} {
			for _, inFlight := range []int{0, 1, 3} {
				for _, pending := range []int{0, 1} {
					for _, dwr := range []bool{true, false} {
						nextSteps := ""
						if canTask {
							nextSteps = "If this belongs to a running worker's job, send it with `instruct_worker`. If it is separate work, dispatch it with `task`."
						}
						block, err := fmtReject.Format("COORDINATOR_ORCHESTRATE_WRITE_DENIED", map[string]any{
							"tool":                r.tool,
							"turn_surface":        r.surf,
							"can_task":            canTask,
							"next_steps":          nextSteps,
							"workers_in_flight":   inFlight,
							"results_pending":     pending,
							"direct_work_returns": dwr,
						})
						testutil.FailErr(t, "Format COORDINATOR_ORCHESTRATE_WRITE_DENIED", err)
						fmt.Fprintf(&matrixBuf, "### route=%s | surf=%s | can_task=%v | in_flight=%d | pending=%d | dwr=%v\n\n```\n%s\n```\n\n",
							r.route, r.surf, canTask, inFlight, pending, dwr, strings.TrimSpace(block))
					}
				}
			}
		}
	}

	if receiptDir != "" {
		testutil.FailErr(t, "write prompt-dumps.md", os.WriteFile(filepath.Join(receiptDir, "step1-prompt-dumps.md"), []byte(dumpBuf.String()), 0o644))
		testutil.FailErr(t, "write render-matrix.md", os.WriteFile(filepath.Join(receiptDir, "render-matrix.md"), []byte(matrixBuf.String()), 0o644))
	}
}
