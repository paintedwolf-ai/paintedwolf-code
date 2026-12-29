package promptloop

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestProvisionalAssistantStreamsInternalUntilCommit(t *testing.T) {
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Projection: ProjectionDeps{
			UpdateMessage: func(_ context.Context, _, messageID string, msg api.Message) error {
				if messageID != "a1" {
					t.Fatalf("messageID = %q want a1", messageID)
				}
				if msg.Visibility != api.MessageVisibilityTranscript {
					t.Fatalf("update visibility = %q want transcript", msg.Visibility)
				}
				return nil
			},
		},
	})
	msg := newProvisionalAssistantMessage(api.Message{ID: "a1", Content: "draft summary"})
	if msg.Visibility != api.MessageVisibilityInternal {
		t.Fatalf("visibility = %q want internal", msg.Visibility)
	}
	committed, err := loop.Projection.commitProvisionalAssistantTurnWithGuard(context.Background(), "s1", msg, nil)
	testutil.FailErr(t, "loop.commitProvisionalAssistantTurnWithGuard failed", err)
	if committed.Visibility != api.MessageVisibilityTranscript {
		t.Fatalf("committed visibility = %q want transcript", committed.Visibility)
	}
	if committed.Content != "draft summary" {
		t.Fatalf("committed content = %q", committed.Content)
	}
}

func TestCommitProvisionalAssistantInHistorySkipsAlreadyTranscript(t *testing.T) {
	updateCalls := 0
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Projection: ProjectionDeps{
			UpdateMessage: func(_ context.Context, _, _ string, _ api.Message) error {
				updateCalls++
				return nil
			},
		},
	})
	history := []api.Message{
		{ID: "a1", Role: api.MessageRoleAssistant, Content: "ok", Visibility: api.MessageVisibilityTranscript},
	}
	out, err := loop.Projection.commitProvisionalAssistantInHistory(context.Background(), &api.Session{}, "s1", history, "", "a1")
	testutil.FailErr(t, "loop.commitProvisionalAssistantInHistory failed", err)
	if updateCalls != 0 {
		t.Fatalf("update calls = %d want 0 for already-transcript row", updateCalls)
	}
	if out[0].Visibility != api.MessageVisibilityTranscript {
		t.Fatalf("visibility = %q", out[0].Visibility)
	}
}

// A row the closeout path grounded commits as that grounding says.
func TestCommitProvisionalAssistantInHistoryKeepsAttachedGrounding(t *testing.T) {
	var committed api.Message
	grounding := &api.CitationGrounding{Traced: true}
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Projection: ProjectionDeps{
			UpdateMessage: func(_ context.Context, _, _ string, msg api.Message) error {
				committed = msg
				return nil
			},
		},
	})
	history := []api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Content: "go"},
		{ID: "a1", Role: api.MessageRoleAssistant, Content: "the fix landed", Visibility: api.MessageVisibilityInternal, Grounding: grounding},
	}
	out, err := loop.Projection.commitProvisionalAssistantInHistory(
		context.Background(), &api.Session{}, "s1", history, "implement_synthesis", "a1",
	)
	testutil.FailErr(t, "commitProvisionalAssistantInHistory", err)
	if committed.Grounding != grounding || committed.Visibility != api.MessageVisibilityTranscript {
		t.Fatalf("committed = %+v", committed)
	}
	if out[1].Grounding != grounding || out[1].Kind != "" {
		t.Fatalf("history row = %+v", out[1])
	}
}

// What the closeout path did not accept on a report surface is at most a draft,
// and never shows a protocol node. D15: opening with a fence is ordinary Markdown.
func TestCommitOfUnacceptedReportSurfaceReply(t *testing.T) {
	for _, tc := range []struct {
		name, content, want string
		visible             bool
	}{
		{"prose", "Plain answer.", "Plain answer.", true},
		{"fence-led Markdown", "```\nexample\n```\n\nDone.", "```\nexample\n```\n\nDone.", true},
		{"protocol nodes leave", "Done [read#1].\n[artifact:11111111-1111-1111-1111-111111111111]", "Done.", true},
		{"directives alone stay internal", "[artifact:11111111-1111-1111-1111-111111111111]", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var committed api.Message
			loop := NewPromptLoopForTest(PromptLoopDeps{
				Projection: ProjectionDeps{
					UpdateMessage: func(_ context.Context, _, _ string, msg api.Message) error {
						committed = msg
						return nil
					},
				},
			})
			history := []api.Message{
				{ID: "u1", Role: api.MessageRoleUser, Content: "go"},
				{ID: "a1", Role: api.MessageRoleAssistant, Content: tc.content, Visibility: api.MessageVisibilityInternal},
			}
			_, err := loop.Projection.commitProvisionalAssistantInHistory(context.Background(), &api.Session{}, "s1", history, "implement_investigate", "a1")
			testutil.FailErr(t, "commitProvisionalAssistantInHistory", err)
			if tc.visible {
				if committed.Visibility != api.MessageVisibilityTranscript || committed.Kind != api.MessageKindDraft || committed.Content != tc.want || committed.CompletionReport != nil {
					t.Fatalf("committed = %+v", committed)
				}
			} else if committed.Visibility != api.MessageVisibilityInternal {
				t.Fatalf("committed = %+v, want internal", committed)
			}
		})
	}
}

func TestCommitProvisionalAssistantInHistoryStampsDraftOnOrchestrationSurface(t *testing.T) {
	var committed api.Message
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Projection: ProjectionDeps{
			UpdateMessage: func(_ context.Context, _, _ string, msg api.Message) error {
				committed = msg
				return nil
			},
		},
	})
	history := []api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Content: "go"},
		{
			ID:         "a1",
			Role:       api.MessageRoleAssistant,
			Content:    "The scan completed and the build baseline was collected.",
			Visibility: api.MessageVisibilityInternal,
		},
	}
	out, err := loop.Projection.commitProvisionalAssistantInHistory(
		context.Background(), &api.Session{}, "s1", history, "implement_dispatch", "a1",
	)
	testutil.FailErr(t, "commitProvisionalAssistantInHistory", err)
	if committed.Kind != api.MessageKindDraft {
		t.Fatalf("committed kind = %q want draft", committed.Kind)
	}
	if out[1].Kind != api.MessageKindDraft {
		t.Fatalf("history kind = %q want draft", out[1].Kind)
	}
}

func TestCommitProvisionalAssistantInHistoryStampsDraftOnInvestigateOrchestration(t *testing.T) {
	var committed api.Message
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Projection: ProjectionDeps{
			UpdateMessage: func(_ context.Context, _, _ string, msg api.Message) error {
				committed = msg
				return nil
			},
		},
	})
	history := []api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Content: "go"},
		{
			ID:         "a1",
			Role:       api.MessageRoleAssistant,
			Content:    "The scan completed and the build baseline was collected.",
			Visibility: api.MessageVisibilityInternal,
		},
	}
	out, err := loop.Projection.commitProvisionalAssistantInHistory(
		context.Background(), &api.Session{}, "s1", history, "implement_investigate", "a1",
	)
	testutil.FailErr(t, "commitProvisionalAssistantInHistory", err)
	if committed.Kind != api.MessageKindDraft {
		t.Fatalf("committed kind = %q want draft", committed.Kind)
	}
	if out[1].Kind != api.MessageKindDraft {
		t.Fatalf("history kind = %q want draft", out[1].Kind)
	}
}

func TestCommitProvisionalAssistantInHistoryDoesNotStampDraftOnWorkerChild(t *testing.T) {
	var committed api.Message
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Projection: ProjectionDeps{
			UpdateMessage: func(_ context.Context, _, _ string, msg api.Message) error {
				committed = msg
				return nil
			},
		},
	})
	report := `{"leg_status":"complete","brief":"## Summary\n\nAll set."}`
	history := []api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Content: "go"},
		{
			ID:         "a1",
			Role:       api.MessageRoleAssistant,
			Content:    report,
			Visibility: api.MessageVisibilityInternal,
		},
	}
	child := &api.Session{ID: "child", ParentSessionID: "parent"}
	out, err := loop.Projection.commitProvisionalAssistantInHistory(
		context.Background(), child, "child", history, "", "a1",
	)
	testutil.FailErr(t, "commitProvisionalAssistantInHistory", err)
	if committed.Kind != "" {
		t.Fatalf("committed kind = %q want empty for worker prose", committed.Kind)
	}
	if out[1].Kind != "" {
		t.Fatalf("history kind = %q want empty for worker prose", out[1].Kind)
	}
}

func TestCommitDoesNotStampDraftOnToolStep(t *testing.T) {
	for _, prose := range []string{"", "internal routing explanation"} {
		t.Run(prose, func(t *testing.T) {
			var committed api.Message
			loop := NewPromptLoopForTest(PromptLoopDeps{
				Projection: ProjectionDeps{
					CountDraftVersions: func(_ context.Context, _, _ string) (int, error) { return 0, nil },
					UpdateMessage: func(_ context.Context, _, _ string, msg api.Message) error {
						committed = msg
						return nil
					},
				},
			})
			history := []api.Message{
				{ID: "u1", Role: api.MessageRoleUser, Content: "go"},
				{
					ID:          "a1",
					Role:        api.MessageRoleAssistant,
					Visibility:  api.MessageVisibilityInternal,
					Content:     prose,
					DraftStatus: api.DraftStatusLive,
					ToolCalls:   []api.ToolCall{{ID: "call_1", Name: "read", Args: map[string]any{"path": "a.go"}}},
				},
			}
			out, err := loop.Projection.commitProvisionalAssistantInHistory(
				context.Background(), &api.Session{ID: "s1"}, "s1", history, "implement_dispatch", "a1",
			)
			testutil.FailErr(t, "commitProvisionalAssistantInHistory", err)
			if committed.Kind != "" {
				t.Fatalf("committed kind = %q want empty for tool-call-only step", committed.Kind)
			}
			if committed.DraftStatus != api.DraftStatusStep {
				t.Fatalf("draft_status = %q want step", committed.DraftStatus)
			}
			if out[1].Kind != "" {
				t.Fatalf("history kind = %q want empty", out[1].Kind)
			}
			if committed.Content != prose || out[1].Content != prose {
				t.Fatal("tool-step classification changed model history")
			}
		})
	}
}

func TestRejectBlockedAssistantTurnRetractsProvisionalRow(t *testing.T) {
	var patched api.Message
	var nudged []api.Message
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Closeout: CloseoutDeps{
			HintConfig: loadCoordinatorTestHintConfig(t),
		},
		Projection: ProjectionDeps{
			UpdateMessage: func(_ context.Context, _, _ string, msg api.Message) error {
				patched = msg
				return nil
			},
			AppendMessages: func(_ context.Context, _ string, msgs ...api.Message) error {
				nudged = append(nudged, msgs...)
				return nil
			},
			AppendDraftVersion: func(context.Context, string, string, string, string) (int, error) { return 1, nil },
		},
	})
	history := []api.Message{
		{ID: "u1", Role: api.MessageRoleUser, Content: "go"},
		{ID: "a1", Role: api.MessageRoleAssistant, Content: "bad synthesis", Visibility: api.MessageVisibilityInternal},
	}
	out, err := loop.Tools.rejectBlockedAssistantTurn(
		context.Background(),
		"s1",
		history,
		"a1",
		"",
		guidance.NewRefusal(policycode.SynthHandleNotInLegs, "Code: SYNTH_HANDLE_NOT_IN_LEGS — handle not in legs"),
		nil,
	)
	testutil.FailErr(t, "rejectBlockedAssistantTurn", err)
	if len(out) != 2 {
		t.Fatalf("history len = %d want 2 (user + nudge)", len(out))
	}
	if out[1].Role != api.MessageRoleUser || out[1].Visibility != api.MessageVisibilityInternal {
		t.Fatalf("nudge row = %+v", out[1])
	}
	if patched.ID != "a1" || patched.DraftStatus != api.DraftStatusRejected {
		t.Fatalf("patched = %+v want id=a1 draft_status=rejected", patched)
	}
	if len(nudged) != 1 {
		t.Fatalf("nudged = %d want 1", len(nudged))
	}
}
