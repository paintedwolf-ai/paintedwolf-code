//go:build budgets

package contract

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/toolfixture"
)

func renderVR04PolicyFeedback(t *testing.T, cfg *guidance.HintConfig, code string, facts map[string]any) int {
	t.Helper()
	entry, ok := cfg.HintCodes[code]
	if !ok {
		t.Fatalf("policy code %s missing", code)
	}
	var b strings.Builder
	for _, f := range []string{entry.What, entry.Cause, entry.Why, entry.Fix, entry.Instead} {
		s := strings.TrimSpace(oarcore.RenderCopy(f, facts))
		if s != "" {
			b.WriteString(s)
			b.WriteString("\n")
		}
	}
	return len(b.String())
}

func TestVR04CandidateCapture(t *testing.T) {
	contractcheck.ActivateStockCatalog(t)
	root := contractcheck.RepoRoot(t)
	lycaonRoot := filepath.Join(root, "lycaon")
	reg, err := LoadPromptBudgetRegistry(lycaonRoot)
	contractcheck.FailErr(t, "LoadPromptBudgetRegistry", err)
	measured := measurePromptBudgets(t, root, reg)

	engine := contractPersonaEngine(t)
	baseVars := mergeCoordinatorTemplateVars(t)
	ctx := context.Background()

	surfaces := map[string]int{}
	render := func(name, ref string, extra map[string]any) int {
		v := map[string]any{}
		for k, val := range baseVars {
			v[k] = val
		}
		for k, val := range extra {
			v[k] = val
		}
		out, err := engine.Render(ctx, ref, v)
		contractcheck.FailErr(t, "render "+name, err)
		surfaces[name] = len(out)
		return len(out)
	}

	// 1. validation-execution.md branches
	render("validation_exec.coord_selected_verify", "partials/validation-execution.md", map[string]any{
		"is_coordinator": true, "verify_command": "./task test", "profile_has_verify": true, "can_command_verify": true,
	})
	render("validation_exec.coord_selected_cmd_only", "partials/validation-execution.md", map[string]any{
		"is_coordinator": true, "verify_command": "./task test", "profile_has_verify": false, "can_command_verify": true,
	})
	render("validation_exec.coord_unselected_verify", "partials/validation-execution.md", map[string]any{
		"is_coordinator": true, "verify_command": "", "profile_has_verify": true, "can_command_verify": true,
	})
	render("validation_exec.coord_no_exec", "partials/validation-execution.md", map[string]any{
		"is_coordinator": true, "verify_command": "./task test", "profile_has_verify": false, "can_command_verify": false,
		"can_request_command_verify": false, "profile_can_request": map[string]any{"verify": false},
	})
	render("validation_exec.worker_selected_verify", "partials/validation-execution.md", map[string]any{
		"is_coordinator": false, "profile_has_complete_leg": true, "verify_command": "./task test", "profile_has_verify": true, "can_command_verify": true,
	})

	// 2. coordinator-final-report.md & forced final
	render("final_report.default", "partials/coordinator-final-report.md", map[string]any{
		"is_coordinator": true, "web_search_enabled": false, "profile_has_render_view": false,
	})
	render("final_report.web_visual", "partials/coordinator-final-report.md", map[string]any{
		"is_coordinator": true, "web_search_enabled": true, "profile_has_render_view": true,
	})
	render("forced_final.default", "partials/coordinator-forced-final-answer.md", map[string]any{
		"is_coordinator": true,
	})

	// 3. command-surface.md
	render("command_surface.coord_full", "partials/command-surface.md", map[string]any{
		"has_workspace_roots": true, "profile_command_mutation": true, "profile_command_external_exec": true,
		"profile_has_command_output": true, "profile_has_command_stop": true, "profile_has_wait": true,
		"profile_has_terminal_open": true, "profile_has_terminal_send": true, "has_git": true,
	})
	render("command_surface.readonly", "partials/command-surface.md", map[string]any{
		"has_workspace_roots": true, "profile_command_mutation": false, "profile_command_external_exec": false,
		"profile_has_command_output": true, "profile_has_command_stop": false, "profile_has_wait": true,
	})

	// 4. command-jobs.md
	sampleJob := map[string]any{"handle": "cmd#1", "mode": "background", "origin_tool": "command", "elapsed": "12s", "watch_handle": "watch#1", "command": "./task test"}
	exitedJob := map[string]any{"handle": "cmd#1", "exited": true, "exit_code": 1, "origin_tool": "command", "command": "./task test"}
	render("command_jobs.running_watched", "guidance/command-jobs.md", map[string]any{
		"jobs": []map[string]any{sampleJob}, "has_running": true, "has_watched": true,
		"profile_has_command_output": true, "profile_has_command_stop": true, "wait_watch_match_allowed": true,
	})
	render("command_jobs.running_unwatched", "guidance/command-jobs.md", map[string]any{
		"jobs": []map[string]any{sampleJob}, "has_running": true, "has_watched": false, "has_unwatched_wait": true,
		"profile_has_command_output": true, "profile_has_command_stop": true, "wait_process_done_allowed": true,
	})
	render("command_jobs.exited", "guidance/command-jobs.md", map[string]any{
		"jobs": []map[string]any{exitedJob}, "has_exited": true, "profile_has_command_output": true,
	})

	// 5. Actual rendered OAR policy feedback (MID_TURN_NOTE_UNGROUNDED & WAIT_HIDDEN_TEXT)
	hintCfg, err := guidance.LoadHintConfigStock()
	contractcheck.FailErr(t, "LoadHintConfigStock", err)
	surfaces["policy_rendered.mid_turn_note_ungrounded.default_no_token"] = renderVR04PolicyFeedback(t, hintCfg, "MID_TURN_NOTE_UNGROUNDED", map[string]any{
		"paintedwolf.task_callable":           true,
		"paintedwolf.observed_handles_sample": "task#1, read#2",
		"paintedwolf.observed_paths_sample":   "lycaon/internal/foo.go",
	})
	surfaces["policy_rendered.mid_turn_note_ungrounded.default_with_token"] = renderVR04PolicyFeedback(t, hintCfg, "MID_TURN_NOTE_UNGROUNDED", map[string]any{
		"paintedwolf.task_callable":           true,
		"paintedwolf.mid_turn_repair_token":   "tok-sample1234",
		"paintedwolf.observed_handles_sample": "task#1, read#2",
		"paintedwolf.observed_paths_sample":   "lycaon/internal/foo.go",
	})
	surfaces["policy_rendered.mid_turn_note_ungrounded.no_task_no_token"] = renderVR04PolicyFeedback(t, hintCfg, "MID_TURN_NOTE_UNGROUNDED", map[string]any{
		"paintedwolf.task_callable":           false,
		"paintedwolf.observed_handles_sample": "read#2",
	})
	surfaces["policy_rendered.wait_hidden_text.default"] = renderVR04PolicyFeedback(t, hintCfg, "WAIT_HIDDEN_TEXT", map[string]any{
		"paintedwolf.task_callable":           true,
		"paintedwolf.observed_handles_sample": "cmd#1",
	})

	// 6. Provider-projected command tool schema (coordinator & worker)
	toolReg := toolfixture.ContractServeBootRegistry(t)
	registerContractWorkerSurfaceTools(t, toolReg)
	sandboxCfg, err := sandbox.LoadConfig()
	contractcheck.FailErr(t, "sandbox.LoadConfig", err)
	profiles, err := sandbox.LoadToolProfiles()
	contractcheck.FailErr(t, "sandbox.LoadToolProfiles", err)
	boundary := sandbox.NewBoundary(sandboxCfg, profiles)
	executor := toolexecution.NewExecutor(toolprofiles.NewProfilePolicyEngine(boundary), toolReg, toolprofiles.DefaultToolProfileID)
	coordMetas, err := executor.Metadata.List(ctx, platform.ToolFilter{ProfileID: "coordinator"})
	contractcheck.FailErr(t, "executor.List coordinator", err)
	workerMetas, err := executor.Metadata.List(ctx, platform.ToolFilter{ProfileID: "implement"})
	contractcheck.FailErr(t, "executor.List implement", err)
	surfaces["schema_projected.command.coordinator"] = schemasFor(t, "coord-cmd", coordMetas, []string{"command"}, nil, true).Upfront
	surfaces["schema_projected.command.worker_implement"] = schemasFor(t, "worker-cmd", workerMetas, []string{"command"}, nil, false).Upfront

	// 7. Complete comparable request totals (tripartite + upfront tool surface + relevant inject/kick/feedback)
	requests := map[string]int{
		"ordinary_no_job_no_repair.implement_investigate": measured.sizes["coordinator_tripartite"]["implement_investigate_follow_up"] + measured.sizes["coordinator_tool_surfaces"]["implement_investigate"] + measured.sizes["coordinator_injects"]["turn_state"],
		"running_watched_job.implement_park":              measured.sizes["coordinator_tripartite"]["implement_investigate_idle"] + measured.sizes["coordinator_tool_surfaces"]["implement_park"] + surfaces["command_jobs.running_watched"],
		"running_unwatched_job.implement_park":            measured.sizes["coordinator_tripartite"]["implement_investigate_idle"] + measured.sizes["coordinator_tool_surfaces"]["implement_park"] + surfaces["command_jobs.running_unwatched"],
		"terminal_wake.coordinator_process_finished":      measured.sizes["coordinator_tripartite"]["implement_investigate_idle"] + measured.sizes["coordinator_tool_surfaces"]["implement_investigate"] + measured.sizes["kicks"]["coordinator-process-finished"],
		"refusal_wake.coordinator_process_refused":        measured.sizes["coordinator_tripartite"]["implement_investigate_idle"] + measured.sizes["coordinator_tool_surfaces"]["implement_investigate"] + measured.sizes["kicks"]["coordinator-process-refused"],
		"mid_turn_ungrounded.no_token":                    measured.sizes["coordinator_tripartite"]["implement_investigate_follow_up"] + measured.sizes["coordinator_tool_surfaces"]["implement_investigate"] + surfaces["policy_rendered.mid_turn_note_ungrounded.default_no_token"],
		"mid_turn_ungrounded.with_token":                  measured.sizes["coordinator_tripartite"]["implement_investigate_follow_up"] + measured.sizes["coordinator_tool_surfaces"]["implement_investigate"] + surfaces["policy_rendered.mid_turn_note_ungrounded.default_with_token"],
		"hidden_text_wait":                                measured.sizes["coordinator_tripartite"]["implement_investigate_follow_up"] + measured.sizes["coordinator_tool_surfaces"]["implement_park"] + surfaces["policy_rendered.wait_hidden_text.default"],
		"forced_final.implement_investigate":              measured.sizes["coordinator_tripartite"]["implement_investigate_follow_up"] + measured.sizes["coordinator_tool_surfaces"]["implement_investigate"] + surfaces["forced_final.default"],
		"work_phase_completion.implement_synthesis":       measured.sizes["coordinator_tripartite"]["implement_synthesis_wrapup"] + measured.sizes["coordinator_tool_surfaces"]["implement_synthesis"] + measured.sizes["coordinator_injects"]["execution_state"],
		"worker_implement.selected_verify":                measured.sizes["worker_personas"]["implementer"] + measured.sizes["worker_tool_surfaces"]["implement"],
	}

	out := map[string]any{
		"unit":     "utf8_bytes",
		"measured": measured.sizes,
		"surfaces": surfaces,
		"requests": requests,
	}
	b, err := json.MarshalIndent(out, "", "  ")
	contractcheck.FailErr(t, "marshal", err)
	if outPath := strings.TrimSpace(os.Getenv("VR04_MEASURE_OUT")); outPath != "" {
		contractcheck.FailErr(t, "write VR04_MEASURE_OUT", os.WriteFile(outPath, b, 0o644))
	}
	fmt.Printf("VR04_CANDIDATE_JSON_BEGIN\n%s\nVR04_CANDIDATE_JSON_END\n", string(b))
}
