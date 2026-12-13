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

func TestWorkerTaskFinishedGatesToolsAndResumeByProviderOffer(t *testing.T) {
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configRoot(t)})

	t.Run("offered instruct_worker names worker and instructions never message", func(t *testing.T) {
		r := readerForPlan(t, []string{"instruct_worker", "wait", "update_progress"}, nil)
		kicks := &kick.KickEngine{}
		kicks.SetPromptEngine(engine)
		kicks.QueueDeferred("s1", "coordinator-worker-task-finished", kick.WithSubject("job-1"))
		kicks.TakePendingKickIDUnless("s1", nil)
		rendered, _, ok, err := kicks.RenderPendingNudgeParts(t.Context(), "s1", kick.CoordinatorKickRenderContext{
			Reader:          r,
			PartialWorkers:  2,
			WorkersInFlight: 1,
			CanResumeWait:   false,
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
		if !strings.Contains(rendered.Text, "`instruct_worker`") ||
			!strings.Contains(rendered.Text, "`worker`") ||
			!strings.Contains(rendered.Text, "`instructions`") {
			t.Fatalf("offered instruct_worker must name worker and instructions:\n%s", rendered.Text)
		}
		if strings.Contains(rendered.Text, "`message`") {
			t.Fatalf("must never teach alternate message argument:\n%s", rendered.Text)
		}
		if strings.Contains(rendered.Text, "wait(resume=true)") {
			t.Fatalf("must not prescribe wait(resume=true) without CanResumeWait:\n%s", rendered.Text)
		}
	})

	t.Run("can_resume_wait true with wait offered permits wait(resume=true)", func(t *testing.T) {
		r := readerForPlan(t, []string{"wait", "update_progress"}, nil)
		kicks := &kick.KickEngine{}
		kicks.SetPromptEngine(engine)
		kicks.QueueDeferred("s1", "coordinator-worker-task-finished", kick.WithSubject("job-1"))
		kicks.TakePendingKickIDUnless("s1", nil)
		rendered, _, ok, err := kicks.RenderPendingNudgeParts(t.Context(), "s1", kick.CoordinatorKickRenderContext{
			Reader:          r,
			WorkersInFlight: 1,
			CanResumeWait:   true,
			CompletedResult: map[string]any{
				"worker":        "scout-a",
				"leg_status":    "complete",
				"result_handle": "r-a",
				"disposition":   "none",
				"acknowledged":  true,
			},
		})
		testutil.FailErr(t, "RenderPendingNudgeParts", err)
		if !ok || !strings.Contains(rendered.Text, "wait(resume=true)") {
			t.Fatalf("expected wait(resume=true) when CanResumeWait and wait offered:\n%s", rendered.Text)
		}
	})

	t.Run("deferred tools render exact discovery calls only when request_tools offered", func(t *testing.T) {
		r := readerForPlan(t, []string{"request_tools", "update_progress"}, []string{"instruct_worker", "wait", "answer_decision", "task"})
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
		for _, want := range []string{
			`request_tools(need="instruct_worker")`,
			`request_tools(need="wait")`,
			`request_tools(need="answer_decision")`,
			`request_tools(need="task")`,
		} {
			if !strings.Contains(rendered.Text, want) {
				t.Fatalf("missing exact discovery call %s:\n%s", want, rendered.Text)
			}
		}
	})
}

func TestWorkerTaskFinishedRestrictedAndSuppressedGroup(t *testing.T) {
	t.Parallel()
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})

	t.Run("restricted phase omits unavailable tools and discovery calls", func(t *testing.T) {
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
		for _, forbidden := range []string{"request_tools(", "`instruct_worker`", "`wait`", "`promote_overlay`", "`task`"} {
			if strings.Contains(rendered.Text, forbidden) {
				t.Fatalf("restricted phase must not name %s:\n%s", forbidden, rendered.Text)
			}
		}
	})

	t.Run("suppress_group_action omits instruction part while keeping attributed data part", func(t *testing.T) {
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
