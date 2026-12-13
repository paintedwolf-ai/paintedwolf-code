package kick_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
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

func TestWorkerTaskFinishedGatesToolsAndResumeByProviderOffer(t *testing.T) {
	t.Parallel()
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configRoot(t)})

	t.Run("offered instruct_worker uses schema fields and gates resume on CanResumeWait", func(t *testing.T) {
		t.Parallel()
		r := readerForPlan(t, []string{"instruct_worker", "wait", "update_progress"}, nil)
		renderWithResume := func(canResume bool) (string, string) {
			kicks := &kick.KickEngine{}
			kicks.SetPromptEngine(engine)
			kicks.QueueDeferred("s1", "coordinator-worker-task-finished", kick.WithSubject("job-1"))
			kicks.TakePendingKickIDUnless("s1", nil)
			rendered, _, ok, err := kicks.RenderPendingNudgeParts(t.Context(), "s1", kick.CoordinatorKickRenderContext{
				Reader:          r,
				PartialWorkers:  2,
				WorkersInFlight: 1,
				CanResumeWait:   canResume,
				CompletedResult: map[string]any{
					"worker":        "scout-a",
					"leg_status":    "partial",
					"result_handle": "r-a",
					"disposition":   "none",
					"acknowledged":  false,
				},
			})
			testutil.FailErr(t, "RenderPendingNudgeParts", err)
			if !ok {
				t.Fatal("expected rendered kick")
			}
			return assertKickSplitParts(t, rendered.Parts)
		}

		instNoResume, dataNoResume := renderWithResume(false)
		instResume, _ := renderWithResume(true)
		if !strings.Contains(dataNoResume, "scout-a") || !strings.Contains(dataNoResume, "r-a") {
			t.Fatalf("data part missing worker or handle: %q", dataNoResume)
		}
		if !strings.Contains(instNoResume, "instruct_worker") ||
			!strings.Contains(instNoResume, "worker") ||
			!strings.Contains(instNoResume, "instructions") {
			t.Fatalf("offered instruct_worker missing schema fields: %q", instNoResume)
		}
		if strings.Contains(instNoResume, "resume=true") {
			t.Fatalf("CanResumeWait=false must not direct resume=true: %q", instNoResume)
		}
		if !strings.Contains(instResume, "resume=true") || instResume == instNoResume {
			t.Fatalf("CanResumeWait=true should select resume branch: noResume=%q resume=%q", instNoResume, instResume)
		}
	})

	t.Run("deferred tools route through request_tools only when loadable", func(t *testing.T) {
		t.Parallel()
		deferred := []string{"instruct_worker", "wait", "answer_decision", "task"}
		r := readerForPlan(t, []string{"request_tools", "update_progress"}, deferred)
		kicks := &kick.KickEngine{}
		kicks.SetPromptEngine(engine)
		kicks.QueueDeferred("s1", "coordinator-worker-task-finished",
			kick.WithSubject("job-1"),
			kick.WithWorkerDecisionRequest(api.WorkerDecisionRequest{
				BlockerClass: "decision",
				Question:     "Proceed?",
			}, "scout-a"),
		)
		kicks.TakePendingKickIDUnless("s1", nil)
		rendered, _, ok, err := kicks.RenderPendingNudgeParts(t.Context(), "s1", kick.CoordinatorKickRenderContext{
			Reader:          r,
			PartialWorkers:  1,
			WorkersInFlight: 1,
			DecisionPending: true,
			CompletedResult: map[string]any{
				"worker":        "scout-a",
				"leg_status":    "partial",
				"result_handle": "r-a",
				"disposition":   "none",
				"acknowledged":  false,
			},
		})
		testutil.FailErr(t, "RenderPendingNudgeParts", err)
		if !ok {
			t.Fatal("expected rendered kick")
		}
		inst, data := assertKickSplitParts(t, rendered.Parts)
		if !strings.Contains(data, "r-a") {
			t.Fatalf("data part missing handle r-a: %q", data)
		}
		if !strings.Contains(inst, "request_tools") {
			t.Fatalf("deferred loadable tools should reference request_tools: %q", inst)
		}
		for _, toolName := range deferred {
			if !strings.Contains(inst, toolName) {
				t.Fatalf("deferred loadable tool %s missing from instruction: %q", toolName, inst)
			}
		}
	})
}

func TestWorkerTaskFinishedRestrictedAndSuppressedGroup(t *testing.T) {
	t.Parallel()
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configRoot(t)})

	t.Run("restricted phase omits unavailable tools and discovery calls", func(t *testing.T) {
		t.Parallel()
		r := readerForPlan(t, []string{"recall"}, nil)
		kicks := &kick.KickEngine{}
		kicks.SetPromptEngine(engine)
		kicks.QueueDeferred("s1", "coordinator-worker-task-finished", kick.WithSubject("job-1"))
		kicks.TakePendingKickIDUnless("s1", nil)
		rendered, _, ok, err := kicks.RenderPendingNudgeParts(t.Context(), "s1", kick.CoordinatorKickRenderContext{
			Reader:          r,
			PartialWorkers:  2,
			WorkersInFlight: 1,
			CompletedResult: map[string]any{
				"worker":        "scout-a",
				"leg_status":    "partial",
				"result_handle": "r-a",
				"disposition":   "pending",
				"acknowledged":  false,
			},
		})
		testutil.FailErr(t, "RenderPendingNudgeParts", err)
		if !ok {
			t.Fatal("expected rendered kick")
		}
		inst, data := assertKickSplitParts(t, rendered.Parts)
		if !strings.Contains(data, "scout-a") || !strings.Contains(data, "r-a") {
			t.Fatalf("data part missing worker or handle: %q", data)
		}
		for _, forbidden := range []string{"request_tools", "instruct_worker", "promote_overlay", "answer_decision"} {
			if strings.Contains(inst, forbidden) {
				t.Fatalf("restricted phase must not offer unavailable tool %s: %q", forbidden, inst)
			}
		}
	})

	t.Run("suppress_group_action omits instruction part while keeping attributed data part", func(t *testing.T) {
		t.Parallel()
		r := readerForPlan(t, []string{"instruct_worker", "update_progress"}, nil)
		kicks := &kick.KickEngine{}
		kicks.SetPromptEngine(engine)
		kicks.QueueDeferred("s1", "coordinator-worker-task-finished", kick.WithSubject("job-2"))
		kicks.TakePendingKickIDUnless("s1", nil)
		rendered, _, ok, err := kicks.RenderPendingNudgeParts(t.Context(), "s1", kick.CoordinatorKickRenderContext{
			Reader:              r,
			SuppressGroupAction: true,
			CompletedResult: map[string]any{
				"worker":        "scout-b",
				"leg_status":    "partial",
				"result_handle": "r-b",
				"disposition":   "none",
				"acknowledged":  false,
			},
		})
		testutil.FailErr(t, "RenderPendingNudgeParts", err)
		if !ok {
			t.Fatal("expected rendered data-only kick")
		}
		if len(rendered.Parts) != 1 || rendered.Parts[0].Source != api.ContentSourceWorkerResultData ||
			rendered.Parts[0].Authority != api.ContentAuthorityNone {
			t.Fatalf("expected single data part, got %+v", rendered.Parts)
		}
		if !strings.Contains(rendered.Parts[0].Content, "scout-b") || !strings.Contains(rendered.Parts[0].Content, "r-b") {
			t.Fatalf("data part missing worker or handle: %q", rendered.Parts[0].Content)
		}
	})

	t.Run("fallback render without valid reader never emits untagged trusted directive", func(t *testing.T) {
		t.Parallel()
		kicks := &kick.KickEngine{}
		kicks.SetPromptEngine(engine)
		kicks.QueueDeferred("s1", "coordinator-worker-task-finished", kick.WithSubject("job-fallback"))
		kicks.TakePendingKickIDUnless("s1", nil)
		rendered, _, ok, err := kicks.RenderPendingNudgeParts(t.Context(), "s1", kick.CoordinatorKickRenderContext{})
		testutil.FailErr(t, "RenderPendingNudgeParts fallback", err)
		if !ok {
			t.Fatal("expected fallback render")
		}
		if len(rendered.Parts) != 1 || rendered.Parts[0].Authority != api.ContentAuthorityNone ||
			rendered.Parts[0].Source != api.ContentSourceWorkerResultData {
			t.Fatalf("fallback worker-finished kick must be none-authority data, got %+v", rendered.Parts)
		}
	})
}
