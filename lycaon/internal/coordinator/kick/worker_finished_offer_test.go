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
		Profiles:    profiles,
		RootCount:   1,
		WebSearch:   true,
		SessionMode: "agent",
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

func TestWorkerTaskFinishedFollowsWhatTheReaderCanWrite(t *testing.T) {
	t.Parallel()
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configRoot(t)})

	t.Run("a reader that writes rows is told another way than one that cannot", func(t *testing.T) {
		t.Parallel()
		rRows := readerForPlan(t, []string{"command"}, nil)
		rRestricted := readerForPlan(t, []string{"recall"}, nil)
		decisionOpt := kick.WithWorkerDecisionRequest(api.WorkerDecisionRequest{
			BlockerClass: "decision",
			Question:     "Proceed?",
		}, "scout-a")
		rc := kick.CoordinatorKickRenderContext{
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
		}
		rc.Reader = rRows
		rowsRendered := renderWorkerFinishedForTest(t, engine, rc, kick.WithSubject("job-1"), decisionOpt)
		rc.Reader = rRestricted
		resRendered := renderWorkerFinishedForTest(t, engine, rc, kick.WithSubject("job-1"), decisionOpt)

		instRows, dataRows := assertKickSplitParts(t, rowsRendered)
		instRes, dataRes := assertKickSplitParts(t, resRendered)
		if !strings.Contains(dataRows, "r-a") || !strings.Contains(dataRes, "r-a") {
			t.Fatalf("data part missing handle r-a: rows=%q restricted=%q", dataRows, dataRes)
		}
		if instRows == instRes {
			t.Fatal("a reader that can answer by a row and one that cannot are told the same")
		}
	})
}

func TestWorkerTaskFinishedRestrictedAndSuppressedGroup(t *testing.T) {
	t.Parallel()
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configRoot(t)})

	t.Run("suppress_group_action omits instruction part while keeping attributed data part", func(t *testing.T) {
		t.Parallel()
		r := readerForPlan(t, []string{"command"}, nil)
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
