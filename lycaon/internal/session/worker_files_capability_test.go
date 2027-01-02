package session_test

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/workeradmission"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/toolpolicy"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/worker/workertest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkerFilesHandoverAcrossEmptyAndNonEmptyProjects(t *testing.T) {
	cfg, err := guidance.LoadHintConfigStock()
	if err != nil {
		t.Fatalf("load hint config: %v", err)
	}
	formatter := guidance.NewStaticRejectFormatter(cfg)

	declared := append([]string(nil), spawn.AmbientAllowedAgents()...)
	for _, extra := range []string{"web-researcher", "plan-reviewer"} {
		if !slices.Contains(declared, extra) {
			declared = append(declared, extra)
		}
	}

	for _, tc := range []struct {
		name      string
		repoEmpty bool
		withFiles bool
	}{
		{name: "empty_project_without_files", repoEmpty: true, withFiles: false},
		{name: "empty_project_with_files", repoEmpty: true, withFiles: true},
		{name: "nonempty_project_without_files", repoEmpty: false, withFiles: false},
		{name: "nonempty_project_with_files", repoEmpty: false, withFiles: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			roster := inject.ResolveAgentRoster("implement_investigate", declared, 1, tc.repoEmpty, true)
			ctx := toolpolicy.WithAgentRoster(context.Background(), &roster)
			dir := t.TempDir()
			sess := &api.Session{
				ID:            "parent-" + tc.name,
				ProjectID:     testdbseed.DefaultProjectID,
				WorkspacePath: dir,
				Posture:       api.SessionPostureBuild,
			}
			deps := workeradmission.WorkerCycleGuardDeps{
				Workers: workertest.NewTasks(t, 8, testdbseed.DefaultProjectID, sess.ID),
				RepoKnownEmpty: func(context.Context, string) bool {
					return tc.repoEmpty
				},
			}

			for _, agentType := range declared {
				canOpen, ok := prompts.AgentCanOpenFiles(agentType)
				if !ok {
					t.Fatalf("%s: AgentCanOpenFiles did not resolve", agentType)
				}
				mutates, ok := prompts.AgentMutationCapable(agentType)
				if !ok {
					t.Fatalf("%s: AgentMutationCapable did not resolve", agentType)
				}
				surveys, ok := prompts.AgentSurveysProjectTree(agentType)
				if !ok {
					t.Fatalf("%s: AgentSurveysProjectTree did not resolve", agentType)
				}

				args := map[string]any{
					"agent_type": agentType,
					"brief":      testTaskBrief("inspect handed-over material"),
					"scope":      map[string]any{"mode": "read"},
				}
				if mutates {
					args["scope"] = map[string]any{"mode": "write", "paths": []any{"README.md"}}
				}
				if tc.withFiles {
					args["files"] = []any{"$scratch/notes.md"}
				}

				_, resolveErr := (workeradmission.TaskIdentityResolver{}).Resolve(ctx, sess.ID, args)
				if tc.withFiles && !canOpen {
					reject := toolrejection.AsToolReject(resolveErr)
					if reject == nil || reject.Code != policycode.ToolArgsInvalid {
						t.Fatalf("%s with files: want TOOL_ARGS_INVALID, got %v", agentType, resolveErr)
					}
					if reject.Data["field"] != "files" || reject.Data["reason"] != "worker_cannot_open_files" {
						t.Fatalf("%s with files: unexpected reject data %+v", agentType, reject.Data)
					}
					allowed, _ := reject.Data["workflow_allowed_agents"].([]string)
					if len(allowed) == 0 {
						t.Fatalf("%s with files: refusal must name workers that can open files, got %+v", agentType, reject.Data)
					}
					for _, candidate := range allowed {
						if candidate == agentType {
							t.Fatalf("%s with files: refusal wrongly listed non-file-opening worker %q in %v", agentType, candidate, allowed)
						}
						if cOpen, cOK := prompts.AgentCanOpenFiles(candidate); !cOK || !cOpen {
							t.Fatalf("%s with files: listed worker %q cannot open files", agentType, candidate)
						}
					}
					// In an empty project, reading workers that can open files are
					// still named because handing over files admits them.
					if !slices.Contains(allowed, "path-explorer") {
						t.Fatalf("%s with files: expected reading worker path-explorer in %v", agentType, allowed)
					}
					formatted, ferr := formatter.Format(ctx, reject.Code.String(), reject.Data)
					if ferr != nil {
						t.Fatalf("format refusal: %v", ferr)
					}
					if !strings.Contains(formatted, "Workers that can open files here:") || !strings.Contains(formatted, "path-explorer") {
						t.Fatalf("formatted refusal should name file-opening workers:\n%s", formatted)
					}
					continue
				}
				if resolveErr != nil {
					t.Fatalf("%s: unexpected resolve error: %v", agentType, resolveErr)
				}

				gc := observeTaskInFlight(t, ctx, deps, sess, args)
				gotEmptyRefusal := evaluateHasCode(t, gc, policycode.RepoEmptyReadOnlyWorker.String())
				wantEmptyRefusal := tc.repoEmpty && !tc.withFiles && !mutates && surveys
				if gotEmptyRefusal != wantEmptyRefusal {
					t.Fatalf("%s (repoEmpty=%v withFiles=%v): REPO_EMPTY_READ_ONLY_WORKER = %v, want %v",
						agentType, tc.repoEmpty, tc.withFiles, gotEmptyRefusal, wantEmptyRefusal)
				}
			}
		})
	}
}

func TestEmptyRepoRosterTextMentionsFilesHandover(t *testing.T) {
	declared := spawn.AmbientAllowedAgents()
	roster := inject.ResolveAgentRoster("implement_investigate", declared, 1, true, true)
	frame := inject.CoordinatorTurnFrame{Roster: &roster}
	frame.RunContext.WorkflowID = "wf"
	frame.RunContext.AllowedAgents = declared
	data := inject.BuildActiveWorkflowInjectData(frame)
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	rendered, err := engine.Render(context.Background(), "guidance/active-workflow.md", map[string]any{
		"excluded_agents": inject.ExcludedAgentRows(data.ExcludedAgents),
	})
	if err != nil {
		t.Fatalf("render active-workflow.md: %v", err)
	}
	if !strings.Contains(rendered, "admitted only when you hand over files in `files`") {
		t.Fatalf("active-workflow.md missing files handover note for empty repo:\n%s", rendered)
	}
	spawnRendered, err := engine.Render(context.Background(), "inject/implement-spawn.md", map[string]any{
		"root_count":       1,
		"repo_known_empty": true,
		"surface_id":       "implement_investigate",
		"max_in_flight":    4,
	})
	if err != nil {
		t.Fatalf("render implement-spawn.md: %v", err)
	}
	if !strings.Contains(spawnRendered, "hand over files in `files`") {
		t.Fatalf("implement-spawn.md missing files handover note for empty repo:\n%s", spawnRendered)
	}
}
