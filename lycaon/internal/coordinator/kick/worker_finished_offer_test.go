package kick_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

func readerForPlan(t *testing.T, offered, deferred []string) prompts.Reader {
	t.Helper()
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	plan := toolsurface.Compile(offered, deferred)
	r, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Plan:      plan,
		Offered:   offered,
	})
	testutil.FailErr(t, "NewReader", err)
	return r
}

func assertKickSplitParts(t *testing.T, parts []api.MessageContentPart) (string, string) {
	t.Helper()
	var inst, data string
	for _, p := range parts {
		switch {
		case p.Source == api.ContentSourceKickInstruction && p.Authority == api.ContentAuthoritySystem:
			inst += p.Content
		case p.Source == api.ContentSourceWorkerResultData && p.Authority == api.ContentAuthorityNone:
			data += p.Content
		}
	}
	if inst == "" || data == "" {
		t.Fatalf("expected split instruction (system) and data (none) parts, got %+v", parts)
	}
	return inst, data
}

func renderWorkerFinishedForTest(
	t *testing.T,
	engine prompts.PromptTemplateEngine,
	rc kick.CoordinatorKickRenderContext,
	opts ...kick.KickOption,
) []api.MessageContentPart {
	t.Helper()
	kicks := &kick.KickEngine{}
	kicks.SetPromptEngine(engine)
	opts = append(opts, kick.WithTemplateTarget(kick.PartsInstructionThenWorkerData))
	kicks.QueueDeferred("s1", "coordinator-worker-task-finished", opts...)
	kicks.TakePendingKickIDUnless("s1", nil)
	rendered, _, ok, err := kicks.RenderPendingNudgeParts(t.Context(), "s1", rc)
	testutil.FailErr(t, "RenderPendingNudgeParts", err)
	if !ok {
		t.Fatal("expected rendered kick")
	}
	return rendered.Parts
}

func TestWorkerTaskFinishedGatesToolsAndResumeByProviderOffer(t *testing.T) {
	t.Parallel()
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configRoot(t)})

	t.Run("instruct_worker bundled schema defines worker and instructions without message", func(t *testing.T) {
		t.Parallel()
		schemas, err := toolschema.LoadBundled()
		testutil.FailErr(t, "LoadBundled", err)
		meta, ok := schemas.ToolMeta("instruct_worker")
		if !ok {
			t.Fatal("missing bundled schema for instruct_worker")
		}
		props, _ := meta.ArgsSchema["properties"].(map[string]any)
		if _, hasWorker := props["worker"]; !hasWorker {
			t.Fatalf("instruct_worker schema missing worker property: %v", props)
		}
		if _, hasInstructions := props["instructions"]; !hasInstructions {
			t.Fatalf("instruct_worker schema missing instructions property: %v", props)
		}
		if _, hasMessage := props["message"]; hasMessage {
			t.Fatalf("instruct_worker schema must not define alternate message property: %v", props)
		}
	})

	t.Run("CanResumeWait changes instruction branch only when wait is offered", func(t *testing.T) {
		t.Parallel()
		baseResult := map[string]any{
			"worker":        "scout-a",
			"leg_status":    "partial",
			"result_handle": "r-a",
			"disposition":   "none",
			"acknowledged":  false,
		}
		rWithWait := readerForPlan(t, []string{"instruct_worker", "wait", "update_progress"}, nil)
		noResume := renderWorkerFinishedForTest(t, engine, kick.CoordinatorKickRenderContext{
			Reader:                    rWithWait,
			WorkersNeedingCoordinator: 2,
			WorkersInFlight:           1,
			CanResumeWait:             false,
			CompletedResult:           baseResult,
		}, kick.WithSubject("job-1"))
		withResume := renderWorkerFinishedForTest(t, engine, kick.CoordinatorKickRenderContext{
			Reader:                    rWithWait,
			WorkersNeedingCoordinator: 2,
			WorkersInFlight:           1,
			CanResumeWait:             true,
			CompletedResult:           baseResult,
		}, kick.WithSubject("job-1"))
		instNoResume, dataNoResume := assertKickSplitParts(t, noResume)
		instResume, _ := assertKickSplitParts(t, withResume)
		if !strings.Contains(dataNoResume, "scout-a") || !strings.Contains(dataNoResume, "r-a") {
			t.Fatalf("data part missing worker or handle: %q", dataNoResume)
		}
		if instResume == instNoResume {
			t.Fatal("CanResumeWait=true with wait offered should select a distinct instruction branch")
		}

		rNoWait := readerForPlan(t, []string{"recall"}, nil)
		noWaitNoResume := renderWorkerFinishedForTest(t, engine, kick.CoordinatorKickRenderContext{
			Reader:          rNoWait,
			WorkersInFlight: 1,
			CanResumeWait:   false,
			CompletedResult: baseResult,
		}, kick.WithSubject("job-1"))
		noWaitResume := renderWorkerFinishedForTest(t, engine, kick.CoordinatorKickRenderContext{
			Reader:          rNoWait,
			WorkersInFlight: 1,
			CanResumeWait:   true,
			CompletedResult: baseResult,
		}, kick.WithSubject("job-1"))
		instA, _ := assertKickSplitParts(t, noWaitNoResume)
		instB, _ := assertKickSplitParts(t, noWaitResume)
		if instA != instB {
			t.Fatalf("without wait offered, CanResumeWait must not alter instruction branch: %q vs %q", instA, instB)
		}
	})

	t.Run("deferred loadable offer selects distinct branch from restricted phase", func(t *testing.T) {
		t.Parallel()
		deferred := []string{"instruct_worker", "wait", "answer_decision", "task"}
		rDeferred := readerForPlan(t, []string{"request_tools", "update_progress"}, deferred)
		rRestricted := readerForPlan(t, []string{"recall"}, nil)
		decisionOpt := kick.WithWorkerDecisionRequest(api.WorkerDecisionRequest{
			BlockerClass: "decision",
			Question:     "Proceed?",
		}, "scout-a")
		rc := kick.CoordinatorKickRenderContext{
			WorkersNeedingCoordinator: 1,
			WorkersInFlight:           1,
			DecisionPending:           true,
			CompletedResult: map[string]any{
				"worker":        "scout-a",
				"leg_status":    "partial",
				"result_handle": "r-a",
				"disposition":   "none",
				"acknowledged":  false,
			},
		}
		rc.Reader = rDeferred
		defRendered := renderWorkerFinishedForTest(t, engine, rc, kick.WithSubject("job-1"), decisionOpt)
		rc.Reader = rRestricted
		resRendered := renderWorkerFinishedForTest(t, engine, rc, kick.WithSubject("job-1"), decisionOpt)

		instDef, dataDef := assertKickSplitParts(t, defRendered)
		instRes, dataRes := assertKickSplitParts(t, resRendered)
		if !strings.Contains(dataDef, "r-a") || !strings.Contains(dataRes, "r-a") {
			t.Fatalf("data part missing handle r-a: def=%q res=%q", dataDef, dataRes)
		}
		if instDef == instRes {
			t.Fatal("deferred loadable offer and restricted phase must select distinct instruction branches")
		}
	})
}

func TestWorkerTaskFinishedRestrictedAndSuppressedGroup(t *testing.T) {
	t.Parallel()
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configRoot(t)})

	t.Run("suppress_group_action omits instruction part while keeping attributed data part", func(t *testing.T) {
		t.Parallel()
		r := readerForPlan(t, []string{"instruct_worker", "update_progress"}, nil)
		rendered := renderWorkerFinishedForTest(t, engine, kick.CoordinatorKickRenderContext{
			Reader:              r,
			SuppressGroupAction: true,
			CompletedResult: map[string]any{
				"worker":        "scout-b",
				"leg_status":    "partial",
				"result_handle": "r-b",
				"disposition":   "none",
				"acknowledged":  false,
			},
		}, kick.WithSubject("job-2"))
		if len(rendered) != 1 || rendered[0].Source != api.ContentSourceWorkerResultData ||
			rendered[0].Authority != api.ContentAuthorityNone {
			t.Fatalf("expected single data part, got %+v", rendered)
		}
		if !strings.Contains(rendered[0].Content, "scout-b") || !strings.Contains(rendered[0].Content, "r-b") {
			t.Fatalf("data part missing worker or handle: %q", rendered[0].Content)
		}
	})

	t.Run("a kick with no reader delivers only its host marker", func(t *testing.T) {
		t.Parallel()
		rendered := renderWorkerFinishedForTest(t, engine, kick.CoordinatorKickRenderContext{
			CompletedResult: map[string]any{"worker": "scout-c", "result_handle": "r-c"},
		}, kick.WithSubject("job-unread"))
		if len(rendered) != 1 || rendered[0].Source != api.ContentSourceKickInstruction ||
			rendered[0].Content != "[host:coordinator-worker-task-finished]" {
			t.Fatalf("unread worker-finished kick must be its marker alone, got %+v", rendered)
		}
	})
}

// What followed a result selects its own advice, and the data part carries the
// fact even when a grouped notice drops the advice.
func TestWorkerTaskFinishedStatesWhatFollowedTheResult(t *testing.T) {
	t.Parallel()
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configRoot(t)})
	reader := readerForPlan(t, []string{"instruct_worker", "update_progress"}, nil)
	follow := []map[string]any{
		{"leg_status": "complete", "next_round": int64(0), "next_refused": ""},
		{"leg_status": "blocked", "next_round": int64(0), "next_refused": ""},
		{"leg_status": "partial", "next_round": int64(7), "next_refused": ""},
	}
	for _, refused := range api.AllWorkerRoundNextRefusedValues() {
		follow = append(follow, map[string]any{"leg_status": "partial", "next_round": int64(0), "next_refused": string(refused)})
	}
	advice, facts := map[string]bool{}, map[string]bool{}
	for _, result := range follow {
		result["worker"], result["result_handle"], result["disposition"] = "scout-a", "r-a", "none"
		inst, data := assertKickSplitParts(t, renderWorkerFinishedForTest(t, engine,
			kick.CoordinatorKickRenderContext{Reader: reader, CompletedResult: result}, kick.WithSubject("job-1")))
		advice[inst], facts[data] = true, true
	}
	if len(advice) != len(follow) || len(facts) != len(follow) {
		t.Fatalf("%d results render %d distinct instructions and %d distinct data parts", len(follow), len(advice), len(facts))
	}
}
