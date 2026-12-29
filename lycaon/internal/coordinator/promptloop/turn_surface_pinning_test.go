package promptloop

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
	"github.com/lycaon/lycaon/pkg/api"
)

type surfacePinningTestLLM struct {
	calls int
}

func (l *surfacePinningTestLLM) Complete(context.Context, modelcall.CompletionRequest) (*modelcall.Completion, error) {
	return &modelcall.Completion{Content: "done"}, nil
}

func (l *surfacePinningTestLLM) Stream(_ context.Context, _ modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	l.calls++
	ch := make(chan modelcall.StreamChunk, 1)
	if l.calls == 1 {
		ch <- modelcall.StreamChunk{
			ToolCalls: []api.ToolCall{{
				ID:   "tc-surface-1",
				Name: "recall",
				Args: map[string]any{"query": "status"},
			}},
			Done: true,
		}
	} else {
		ch <- modelcall.StreamChunk{Content: "done", Done: true}
	}
	close(ch)
	return ch, nil
}

type flippingFrameSource struct {
	phaseHostHeld bool
	calls         int
}

func (f *flippingFrameSource) BuildCoordinatorTurnFrame(_ context.Context, _ string, _ *api.Session) (inject.CoordinatorTurnFrame, error) {
	f.calls++
	held := f.phaseHostHeld
	if f.calls > 1 {
		held = !f.phaseHostHeld
	}
	return inject.CoordinatorTurnFrame{
		RunContext: api.CoordinatorRunContext{
			RunID:                   "run-1",
			PhaseCoordinatorSurface: "plan_execute",
			PhaseHostHeld:           held,
		},
	}, nil
}

func TestTurnPinsStartSurfaceAcrossRealToolCall(t *testing.T) {
	runCase := func(t *testing.T, phaseHostHeld bool, wantSurface string) {
		t.Helper()
		var observedToolSurface string
		var pinnedSurfaces []string
		reg := toolstest.NewRegistry()
		testutil.FailErr(t, "register recall", reg.Register("recall", func(_ context.Context, _ map[string]any, tctx tools.ToolContext) (string, error) {
			observedToolSurface = tctx.Turn.TurnSurfaceID
			return `{"ok":true}`, nil
		}))

		loop := NewPromptLoopForTest(PromptLoopDeps{
			Context: ContextDeps{
				Tools:  reg,
				Policy: registryTestPolicy{metas: []tools.ToolMeta{{Name: "recall"}}},
				Limits: func(context.Context, *api.Session) settings.SessionLimits {
					return settings.DefaultSessionLimits()
				},
				BuildMessages: func(_ context.Context, _ *api.Session, history []api.Message, _ *inject.CoordinatorTurnFrame) ([]api.Message, error) {
					return append([]api.Message(nil), history...), nil
				},
				ProjectRootCount: func(context.Context, *api.Session) int { return 1 },
				ContextSurfaceDeps: ContextSurfaceDeps{
					CoordinatorFrame: &flippingFrameSource{phaseHostHeld: phaseHostHeld},
					SetPromptTurnSurface: func(_ string, surfaceID string) {
						pinnedSurfaces = append(pinnedSurfaces, surfaceID)
					},
				},
			},
			Model: ModelDeps{
				LLM: &surfacePinningTestLLM{},
			},
			Projection: ProjectionDeps{
				AppendMessages: func(context.Context, string, ...api.Message) error { return nil },
				UpdateMessage:  func(context.Context, string, string, api.Message) error { return nil },
			},
		})

		sess := &api.Session{
			ID:        "sess-surface-pin",
			ProjectID: "proj-1",
			Posture:   api.SessionPostureBuild,
			AgentType: "coordinator",
		}
		history := []api.Message{
			{ID: "u1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "check status"},
		}
		_, err := loop.Run(t.Context(), PromptRunInput{
			SessionID:  sess.ID,
			Session:    sess,
			History:    history,
			ProfileID:  "coordinator",
			UserPrompt: "check status",
		})
		testutil.FailErr(t, "loop.Run", err)
		if observedToolSurface != wantSurface {
			t.Fatalf("tool call observed TurnSurfaceID = %q, want %q", observedToolSurface, wantSurface)
		}
		if len(pinnedSurfaces) == 0 || pinnedSurfaces[0] != wantSurface {
			t.Fatalf("SetPromptTurnSurface recorded %v, want first=%q", pinnedSurfaces, wantSurface)
		}
	}

	t.Run("host_held_user_turn_pins_await_host", func(t *testing.T) {
		runCase(t, true, toolcontract.SurfaceAwaitHost)
	})

	t.Run("ordinary_user_turn_pins_manifest_surface", func(t *testing.T) {
		runCase(t, false, "plan_execute")
	})
}
