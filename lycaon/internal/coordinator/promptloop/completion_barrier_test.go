package promptloop

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestNoToolTurnAndCompletionBarrierCarryFrozenCallReach(t *testing.T) {
	var seenNoTool, seenCompletion toolreach.Request
	store := &inPlaceStore{}
	draft := api.Message{ID: "draft", Role: api.MessageRoleAssistant, Content: "All done.", DraftStatus: api.DraftStatusLive, Visibility: api.MessageVisibilityInternal}
	store.Append(draft)
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Closeout: CloseoutDeps{
			CloseoutTrackingDeps: CloseoutTrackingDeps{
				BeforeFinishNoToolTurn: func(ctx context.Context, _ *api.Session, _ []api.Message, _ string, _ guidance.CloseoutDraft, _ string, _ bool, _ []string, _ bool) (*guidance.Refusal, bool) {
					seenNoTool = toolreach.FromContext(ctx)
					return nil, false
				},
			},
			AssertCompletion: func(ctx context.Context, _ *api.Session, _ promptresult.CompletionBarrierMode) error {
				seenCompletion = toolreach.FromContext(ctx)
				return nil
			},
			AssembleLedgerCloseout: func(context.Context, string, string, []string, guidance.CloseoutDraft, int) (guidance.CoordinatorCompletionReport, *api.CitationGrounding) {
				return guidance.CoordinatorCompletionReport{Synthesis: "All done."}, &api.CitationGrounding{HostAssembled: true}
			},
		},
		Projection: ProjectionDeps{
			UpdateMessage:      store.Update,
			AppendDraftVersion: func(context.Context, string, string, string, string) (int, error) { return 1, nil },
		},
	})
	st := &promptLoopTurnState{
		draftSlotID:       "draft",
		draftSlotAppended: true,
		turnStreamState: turnStreamState{
			offeredToolNames: []string{"update_progress", "promote_overlay"},
		},
	}
	if _, _, _, err := loop.Tools.tryRejectNoToolTurn(t.Context(), &api.Session{ID: "session"}, store.All(), draft.Content, guidance.CloseoutDraft{}, "implement_investigate", nil, "session", "draft", st, true, nil); err != nil {
		t.Fatalf("tryRejectNoToolTurn: %v", err)
	}
	if seenNoTool.Status("update_progress") != toolreach.Callable {
		t.Fatalf("BeforeFinishNoToolTurn reach = %+v", seenNoTool)
	}
	if _, err := loop.Closeout.emitAssembledCloseout(t.Context(), &api.Session{ID: "session"}, "session", "implement_investigate", markdownRead(draft.Content, false).Draft, nil, st, store.All()); err != nil {
		t.Fatalf("emitAssembledCloseout: %v", err)
	}
	if seenCompletion.Status("promote_overlay") != toolreach.Callable {
		t.Fatalf("AssertCompletion reach = %+v", seenCompletion)
	}
}

func TestCompletionBarrierRejectsOrdinaryAndAssembledProse(t *testing.T) {
	for _, assembled := range []bool{false, true} {
		name := "ordinary"
		if assembled {
			name = "assembled"
		}
		t.Run(name, func(t *testing.T) {
			refusal := guidance.NewRefusal(policycode.WorkflowGatesOpenBeforeCloseout, "Open workflow requirements").WithCause(guidance.ErrCloseoutStopped)
			store := &inPlaceStore{}
			draft := api.Message{ID: "draft", Role: api.MessageRoleAssistant, Content: "The host will advance.", DraftStatus: api.DraftStatusLive, Visibility: api.MessageVisibilityInternal}
			store.Append(draft)
			versions := 0
			loop := NewPromptLoopForTest(PromptLoopDeps{
				Closeout: CloseoutDeps{
					AssertCompletion: func(context.Context, *api.Session, promptresult.CompletionBarrierMode) error { return refusal },
					AssembleLedgerCloseout: func(context.Context, string, string, []string, guidance.CloseoutDraft, int) (guidance.CoordinatorCompletionReport, *api.CitationGrounding) {
						return guidance.CoordinatorCompletionReport{Synthesis: "The host will advance."}, &api.CitationGrounding{HostAssembled: true}
					},
				},
				Projection: ProjectionDeps{UpdateMessage: store.Update, AppendDraftVersion: func(context.Context, string, string, string, string) (int, error) { versions++; return versions, nil }},
			})
			var err error
			if assembled {
				st := &promptLoopTurnState{draftSlotID: "draft", draftSlotAppended: true}
				_, err = loop.Closeout.emitAssembledCloseout(t.Context(), &api.Session{ID: "session"}, "session", "implement_investigate", markdownRead(draft.Content, false).Draft, nil, st, store.All())
			} else {
				_, err = loop.Projection.commitGuardedAssistantTurn(t.Context(), &api.Session{ID: "session"}, "session", store.All(), "", draft)
			}
			if !errors.Is(err, guidance.ErrCloseoutStopped) {
				t.Fatalf("completion error=%v", err)
			}
			retained := store.Find("draft")
			if retained.Visibility != api.MessageVisibilityInternal || retained.DraftStatus != api.DraftStatusRejected || versions != 1 {
				t.Fatalf("rejected draft=%+v versions=%d", retained, versions)
			}
		})
	}
}

func TestHasTrailingStructuredRemedy_InconsistentKindAndPayload(t *testing.T) {
	t.Parallel()

	userIntent := api.Message{ID: "u-1", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "Do work"}

	cases := []struct {
		name string
		msg  api.Message
		want bool
	}{
		{
			name: "host kick without tool result classifies as remedy by kind",
			msg: api.Message{
				ID:         "k-1",
				Role:       api.MessageRoleUser,
				Origin:     api.MessageOriginHost,
				Visibility: api.MessageVisibilityInternal,
				Kind:       api.MessageKindHostKick,
			},
			want: true,
		},
		{
			name: "non-remedy host kind with inconsistent rejected tool result is not a remedy",
			msg: api.Message{
				ID:         "w-1",
				Role:       api.MessageRoleUser,
				Origin:     api.MessageOriginHost,
				Visibility: api.MessageVisibilityInternal,
				Kind:       api.MessageKindHostLoopWake,
				ToolResult: &api.ToolResult{Outcome: api.ToolResultOutcomeRejected},
			},
			want: false,
		},
		{
			name: "tool role with rejected tool result classifies as remedy",
			msg: api.Message{
				ID:         "t-1",
				Role:       api.MessageRoleTool,
				Origin:     api.MessageOriginTool,
				ToolResult: &api.ToolResult{Outcome: api.ToolResultOutcomeRejected},
			},
			want: true,
		},
		{
			name: "tool role with nil tool result and non-host origin is not a remedy even with kick kind",
			msg: api.Message{
				ID:     "t-2",
				Role:   api.MessageRoleTool,
				Origin: api.MessageOriginTool,
				Kind:   api.MessageKindHostKick,
			},
			want: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got := hasTrailingStructuredRemedy([]api.Message{userIntent, tc.msg}, nil)
			if got != tc.want {
				t.Fatalf("hasTrailingStructuredRemedy = %v, want %v", got, tc.want)
			}
		})
	}
}
