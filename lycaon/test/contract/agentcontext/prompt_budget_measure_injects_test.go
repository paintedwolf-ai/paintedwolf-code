//go:build budgets

package contract

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/guidance/feedback"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/packboard"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/promptunit"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	"github.com/lycaon/lycaon/internal/sandbox"
	scancoverage "github.com/lycaon/lycaon/internal/scan/coverage"
	"github.com/lycaon/lycaon/internal/session/viewcontext"
	"github.com/lycaon/lycaon/internal/spawn"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/internal/worker/taskbrief"
	workflowpresentation "github.com/lycaon/lycaon/internal/workflow/presentation"
	"github.com/lycaon/lycaon/internal/workflow/verdictcall"
	"github.com/lycaon/lycaon/pkg/api"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/workflowfixture"
)

func measureCoordinatorInjectSizes(
	t *testing.T,
	root string,
	engine *prompts.FileTemplateEngine,
	out map[string]int,
) {
	t.Helper()
	lycaonRoot := filepath.Join(root, "lycaon")
	renderer := prompts.NewInjectRenderer(engine)
	for _, spec := range PromptBudgetInjectMatrix {
		out[spec.ID] = len(measureCoordinatorInjectBlock(t, lycaonRoot, renderer, spec))
	}
}

func measureCoordinatorInjectBlock(
	t *testing.T,
	lycaonRoot string,
	renderer *prompts.InjectRenderer,
	spec PromptBudgetInjectSpec,
) string {
	t.Helper()
	ctx := context.Background()
	switch spec.ID {
	case "turn_state":
		profiles, err := sandbox.LoadToolProfiles()
		contractcheck.FailErr(t, "load tool profiles", err)
		turnStateTools := []string{
			"update_progress", "answer_decision", "preview_overlay",
			"promote_overlay", "reject_overlay", "shelve_overlay", "instruct_worker",
		}
		loaded := map[string]bool{}
		for _, name := range turnStateTools {
			loaded[name] = true
		}
		plan, err := prompts.CompileSurfacePlan("implement_investigate", 1)
		contractcheck.FailErr(t, "CompileSurfacePlan turn_state", err)
		reader, err := prompts.NewReader(prompts.HostFacts{
			Profiles:  profiles,
			RootCount: 1,
			WebSearch: true,
		}, prompts.TurnProjection{
			ProfileID: prompts.CoordinatorProfileID,
			SurfaceID: "implement_investigate",
			Plan:      readerLoadedPlan(plan, loaded),
			Offered:   readerLoadedOffer(plan, turnStateTools, loaded),
		})
		contractcheck.FailErr(t, "NewReader turn_state", err)
		block, err := inject.RenderTurnStateBlock(ctx, renderer, "sess-inject-test", inject.TurnStateInjectInput{
			ProgressMissing: true,
			Reader:          reader,
			VerifyRequired:  true,
			Workers: []map[string]any{
				{"name": "parser-fix", "agent": "implementer", "scope_mode": "write", "state": "delivered",
					"about": "Fix the empty-input crash in the parser and add coverage", "result_handle": "result-1",
					"result_disposition": "open", "changed": []string{"src/parser.go", "src/parser_test.go"},
					"read":       []string{"src/parser.go", "src/lexer.go", "docs/grammar.md"},
					"result_ops": []string{"preview", "promote", "reject", "shelve"}},
				{"name": "api-survey", "agent": "explore", "scope_mode": "read", "state": "asking",
					"about": "Survey the public API for breaking changes", "question": "Is the v1 client still supported?"},
				{"name": "docs", "agent": "implementer", "scope_mode": "write", "state": "working",
					"about": "Update the changelog for the parser fix"},
			},
		})
		contractcheck.FailErr(t, "RenderTurnStateBlock", err)
		return block
	case "execution_state":
		return measureExecutionStateBlock(ctx, renderer)
	case "tool_procedures", "worker_tool_procedures":
		host, profile, surfaceID := promptunit.HostCoordinator, "coordinator", "implement_investigate"
		if spec.ID == "worker_tool_procedures" {
			host, profile, surfaceID = promptunit.HostWorker, "implement", ""
		}
		catalog, err := renderer.UnitCatalog()
		contractcheck.FailErr(t, "load procedure catalog", err)
		var offered []string
		for _, unit := range catalog.Units() {
			if unit.Slot == promptunit.SlotProcedures && unit.HostsFor(host) {
				offered = append(offered, unit.Attaches...)
			}
		}
		profiles, err := sandbox.LoadToolProfiles()
		contractcheck.FailErr(t, "load tool profiles", err)
		reader, err := prompts.NewReader(prompts.HostFacts{
			Profiles:  profiles,
			RootCount: 1,
		}, prompts.TurnProjection{
			ProfileID: profile,
			SurfaceID: surfaceID,
			Plan:      toolsurface.Compile(offered, nil),
			Offered:   (toolsurface.Compile(offered, nil)).ImmediateNames(),
		})
		contractcheck.FailErr(t, "new procedure reader", err)
		block, err := inject.RenderToolProceduresBlock(ctx, renderer, "sess-inject-test", reader)
		contractcheck.FailErr(t, "render tool procedures", err)
		return block
	case "command_jobs", "worker_command_jobs":
		now := time.Date(2026, 8, 1, 21, 0, 0, 0, time.UTC)
		jobs := make([]bgprocess.JobSnapshot, 0, 8)
		for i := 0; i < 8; i++ {
			mode := bgprocess.JobModeBackground
			timeout := time.Duration(0)
			if i < bgprocess.DefaultMaxAwaited {
				mode = bgprocess.JobModeAwaited
				timeout = 10 * time.Minute
			}
			job := bgprocess.JobSnapshot{
				Handle: fmt.Sprintf("command-%d", i), Mode: mode, OriginTool: "verify",
				StartedAt: now.Add(-time.Duration(i+1) * time.Minute), Timeout: timeout,
				Stages: []hostcmd.StageResult{{
					Command: "./task test:digest -- ./internal/" + strings.Repeat("wide-scope/", 80),
				}},
			}
			// The widest ledger mixes running jobs with unobserved exits.
			if i >= 6 {
				job.Exited, job.ExitCode, job.Refusals = true, 1, new(3)
			}
			jobs = append(jobs, job)
		}
		eff, err := extpacks.CatalogForConsumers()
		contractcheck.FailErr(t, "CatalogForConsumers command_jobs", err)
		schemas, _, err := extpacks.LoadEffectiveToolSchemas(eff)
		contractcheck.FailErr(t, "LoadEffectiveToolSchemas command_jobs", err)
		waitMeta, _ := schemas.ToolMeta("wait")
		waitSchema := toolschema.ProjectToolArgsSchema("wait", waitMeta.ArgsSchema, toolschema.ProjectOptions{
			PruneWaitConditions: true,
			WaitConditions:      []string{"process_done"},
		})
		if spec.ID == "worker_command_jobs" {
			workerReader, err := prompts.DeclaredReader(nil, "implement")
			contractcheck.FailErr(t, "DeclaredReader worker_command_jobs", err)
			return inject.RenderCommandJobsBlock(ctx, renderer, workerReader, waitSchema, "sess-inject-test", jobs, now, "worker")
		}
		fullReader, err := prompts.DeclaredReader(nil, prompts.CoordinatorProfileID)
		contractcheck.FailErr(t, "DeclaredReader command_jobs", err)
		direct := inject.RenderCommandJobsBlock(ctx, renderer, fullReader, waitSchema, "sess-inject-test", jobs, now, "coordinator")
		floorPlan, err := prompts.CompileSurfacePlan("implement_investigate", 1)
		contractcheck.FailErr(t, "CompileSurfacePlan command_jobs", err)
		profiles, err := sandbox.LoadToolProfiles()
		contractcheck.FailErr(t, "load profiles command_jobs", err)
		floorReader, err := prompts.NewReader(prompts.HostFacts{
			Profiles:  profiles,
			RootCount: 1,
			WebSearch: true,
		}, prompts.TurnProjection{
			ProfileID: prompts.CoordinatorProfileID,
			SurfaceID: "implement_investigate",
			Plan:      floorPlan.Promote("wait"),
			Offered:   (floorPlan.Promote("wait")).ImmediateNames(),
		})
		contractcheck.FailErr(t, "NewReader floor command_jobs", err)
		deferred := inject.RenderCommandJobsBlock(ctx, renderer, floorReader, waitSchema, "sess-inject-test", jobs, now, "coordinator")
		if len(deferred) > len(direct) {
			return deferred
		}
		return direct
	case "source_changes":
		// OwnTruncated selects the longer of the two overflow lines.
		brief := inject.SourceChangeBrief{OwnTruncated: true, Unread: true, OtherFiles: 240, OtherEffects: 999}
		for i := 0; i < 20; i++ {
			brief.Files = append(brief.Files, inject.SourceChangeFile{
				Path:    fmt.Sprintf("@secondary/src/components/project/%02d/ReviewDiffViewLongName.tsx", i),
				Actor:   "agent",
				Detail:  "long-lived refactor worker",
				Op:      "rename",
				At:      "14:02 UTC",
				Effects: 12,
				// A non-working-set last row selects the longer elsewhere sentence.
				WorkingSet: i < 15,
				// Both kinds of rows, so both of their sentences are measured.
				DuringYourCommand: i >= 18,
			})
		}
		for i := 0; i < 10; i++ {
			brief.Git = append(brief.Git, inject.SourceGitLine{
				Root: "@secondary", Kind: "checkout",
				FromRef: "feature/long-running-provenance-branch", ToRef: "main",
				FromCommit: "abc123def456", ToCommit: "fedcba654321",
				Detail: "Merge branch 'feature/long-running-provenance-branch' into main",
				At:     "14:02 UTC",
			})
		}
		fullReader, err := prompts.DeclaredReader(nil, prompts.CoordinatorProfileID)
		contractcheck.FailErr(t, "DeclaredReader source_changes", err)
		return inject.RenderSourceChangesBlock(ctx, renderer, fullReader, "sess-inject-test", brief)
	case "view_context":
		long := func(kind string, i int) string {
			return fmt.Sprintf("@secondary/src/components/project/%s/%02d/ReviewDiffViewLongName.tsx", kind, i)
		}
		view := api.ViewContext{
			Folder: &api.ViewPath{DisplayPath: long("folder", 0)},
			Search: &api.ViewSearch{Query: strings.Repeat("q", 1024), Hit: &api.ViewLocation{DisplayPath: long("hit", 0), Line: 99999}},
		}
		for i := 0; i < viewcontext.MaxItems; i++ {
			view.Editors = append(view.Editors, api.ViewEditor{DisplayPath: long("editor", i), Unsaved: true,
				Selection: &api.ViewSelection{StartLine: 10000 + i, EndLine: 20000 + i}})
			view.Diffs = append(view.Diffs, api.ViewPath{DisplayPath: long("diff", i)})
			view.Findings = append(view.Findings, api.ViewFinding{RuleID: strings.Repeat("r", 128), Level: api.FindingLevelCritical,
				Location: &api.ViewLocation{DisplayPath: long("finding", i), Line: 99999}})
		}
		return inject.RenderViewContextBlock(ctx, renderer, "sess-inject-test", view)
	case "implement_spawn":
		block, err := inject.RenderImplementSpawnInject(
			ctx, renderer, "sess-inject-test", spawn.AmbientAllowedAgents(), spawn.MaxInFlightTaskWorkers,
			coordinatorTestReader(t, spawn.SurfaceImplementSynthesis, 1), false)
		contractcheck.FailErr(t, "RenderImplementSpawnInject", err)
		return block
	case "worker_task_assignment":
		workerReader, err := prompts.DeclaredReader(nil, "implement")
		contractcheck.FailErr(t, "DeclaredReader worker_task_assignment", err)
		input := inject.WorkerTaskAssignmentInput{
			Reader:      workerReader,
			SessionID:   "sess-inject-test",
			ProjectDir:  t.TempDir(),
			AgentType:   "implementer",
			WorkerJobID: "job-budget-fixture",
			Scope:       api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"internal/auth/**"}},
		}
		block, err := inject.RenderWorkerTaskAssignment(ctx, renderer, input)
		contractcheck.FailErr(t, "RenderWorkerTaskAssignment", err)
		input.CoverageAssignment = promptBudgetCoverageAssignment()
		coverage, err := inject.RenderWorkerTaskAssignment(ctx, renderer, input)
		contractcheck.FailErr(t, "RenderWorkerTaskAssignment coverage", err)
		if len(coverage) > len(block) {
			return coverage
		}
		return block
	case "worker_task_preamble":
		workerReader, err := prompts.DeclaredReader(nil, "implement")
		contractcheck.FailErr(t, "DeclaredReader worker_task_preamble", err)
		block, err := taskbrief.RenderPreamble(ctx, renderer, workerReader, "sess-inject-test", lycaonRoot,
			[]string{"internal/**", "lycaon/**"},
			&api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"internal/auth/**"}},
		)
		contractcheck.FailErr(t, "RenderWorkerTaskPreamble", err)
		return block
	case "worker_leg":
		workerReader, err := prompts.DeclaredReader(nil, "implement")
		contractcheck.FailErr(t, "DeclaredReader worker_leg", err)
		block, err := inject.RenderWorkerLegInject(ctx, renderer, workerReader, "sess-inject-test", promptBudgetWorkerLegFixture())
		contractcheck.FailErr(t, "RenderWorkerLegInject", err)
		return block
	case "active_workflow":
		hintCfg := &guidance.HintConfig{HintCodes: map[string]guidance.HintEntry{
			"WORKFLOW_GATE_UNMET": {Message: "gate blocked", Fix: "fix gates"},
		}}
		gateCfg, err := feedback.LoadGateFeedbackCatalog()
		contractcheck.FailErr(t, "LoadGateFeedbackCatalog", err)
		wfReader, err := prompts.DeclaredReader(nil, prompts.CoordinatorProfileID)
		contractcheck.FailErr(t, "DeclaredReader active_workflow", err)
		block, err := inject.RenderActiveWorkflowInject(
			ctx, renderer, wfReader, "sess-inject-test",
			inject.CoordinatorTurnFrame{RunContext: promptBudgetActiveWorkflowFixture(), Runtime: promptBudgetWorkflowSnapshotFixture()},
			hintCfg, []string{"WORKFLOW_GATE_UNMET"}, gateCfg,
		)
		contractcheck.FailErr(t, "RenderActiveWorkflowInject", err)
		return largestCatalogPhaseInject(t, renderer, wfReader, hintCfg, gateCfg, block)
	case "board_orientation":
		now := time.Date(2026, 5, 31, 14, 0, 0, 0, time.UTC)
		fullReader, err := prompts.DeclaredReader(nil, prompts.CoordinatorProfileID)
		contractcheck.FailErr(t, "DeclaredReader board_orientation", err)
		block, err := inject.RenderBoardOrientationInject(
			ctx, renderer, fullReader, "sess-inject-test", fatLangSnapshot(), packboard.InjectScopeFull, false, true, now,
		)
		contractcheck.FailErr(t, "RenderBoardOrientationInject", err)
		return block
	case "worker_board_orientation":
		now := time.Date(2026, 5, 31, 14, 0, 0, 0, time.UTC)
		workerReader, err := prompts.DeclaredReader(nil, "implement")
		contractcheck.FailErr(t, "DeclaredReader worker_board_orientation", err)
		block, err := inject.RenderWorkerBoardInject(
			ctx, renderer, workerReader, "sess-inject-test", fatLangSnapshot(), packboard.InjectScopeFull, true, false, now,
		)
		contractcheck.FailErr(t, "RenderWorkerBoardInject", err)
		return block
	default:
		t.Fatalf("PromptBudgetInjectMatrix missing measure hook for %q — add case in measureCoordinatorInjectBlock", spec.ID)
		return ""
	}
}

// Measure live phase-exit shapes as well as the baseline research fixture, so
// required verdict fields cannot grow outside the measured prompt surface.
func largestCatalogPhaseInject(t *testing.T, renderer *prompts.InjectRenderer, reader prompts.Reader, hints *guidance.HintConfig, gates *feedback.GateFeedbackCatalog, largest string) string {
	t.Helper()
	manifests, err := workflowfixture.LoadMergedWorkflowCatalog(t)
	contractcheck.FailErr(t, "load phase budget catalog", err)
	catalog := catalogVerdictCall(t)
	for _, manifest := range manifests {
		rows := make([]inject.WorkflowPhaseRow, 0, len(manifest.PhaseDefs))
		for _, phase := range manifest.PhaseDefs {
			rows = append(rows, inject.WorkflowPhaseRow{ID: phase.ID, CompleteWhen: phase.CompleteWhen, Next: phase.Next, Terminal: phase.Terminal})
		}
		for _, phase := range manifest.PhaseDefs {
			exit := workflowpresentation.ProjectPhaseExit(manifest, phase, nil, nil).InjectView()
			if phase.ReviewLoop != nil {
				contractcheck.FailErr(t, "attach verdict call", verdictcall.Attach(exit, catalog, *phase.ReviewLoop, manifest.ReportBrief()))
			}
			frame := inject.CoordinatorTurnFrame{
				RunContext: api.CoordinatorRunContext{WorkflowID: manifest.ID, CurrentPhase: phase.ID, RunID: "budget-run", RunStatus: "running"},
				Runtime:    inject.WorkflowRuntimeSnapshot{Phases: rows, PhaseExit: exit},
			}
			block, err := inject.RenderActiveWorkflowInject(t.Context(), renderer, reader, "sess-inject-test", frame, hints, nil, gates)
			contractcheck.FailErr(t, "render catalog phase budget", err)
			if len(block) > len(largest) {
				largest = block
			}
		}
	}
	return largest
}

func promptBudgetCoverageAssignment() *reviewcoverage.Binding {
	var warnings []api.ScanWarning
	for i := range 36 {
		warnings = append(warnings, api.ScanWarning{File: fmt.Sprintf("component-%02d/src/entry.go", i), Construct: "indirect_call"})
	}
	scope := scancoverage.Summarize(warnings)
	facts := reviewcoverage.Facts{Obligations: []reviewcoverage.Fact{{ID: "survey/entry", Kind: "planned_area", Subject: "External entry points"}}, Gaps: []reviewcoverage.Fact{{ID: "gap/partial", Kind: "file_partial_semantics", FileCount: scope.Files, Count: scope.Warnings, Paths: scope.PathsSample, Distribution: &scope.Profile, Scans: []string{"scan-fixture"}}}}
	candidate := api.CoverageReview{Revision: "candidate", Assessments: []api.CoverageAssessment{{ID: "gap/partial", Disposition: "immaterial", Reason: "Candidate excludes the affected scope", Obligations: []string{"survey/entry"}, CitedEvidence: []api.CitationGroundingCitedEvidence{{Handle: "scan#1"}}}}}
	assignment := reviewcoverage.Assign(facts, candidate, "challenge")
	return &reviewcoverage.Binding{ID: "job-budget-fixture", RunID: "run-budget-fixture", Phase: "challenge", WorkID: "review/skeptic", Agent: "skeptic", Purpose: reviewcoverage.IndependentReview, CoverageRequired: true, Subject: assignment}
}
