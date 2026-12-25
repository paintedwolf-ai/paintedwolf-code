package promptloop

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A repeated notice replaces the earlier one only while no request has carried
// it, whether or not a draft is open.
func TestRepeatedNoticeReplacesOnlyWhatNoRequestCarried(t *testing.T) {
	const code = "SOURCE_EVIDENCE_UNMET_BEFORE_CLOSEOUT"
	for _, drafting := range []bool{false, true} {
		for _, carried := range []bool{false, true} {
			t.Run(fmt.Sprintf("drafting=%v/carried=%v", drafting, carried), func(t *testing.T) {
				stored := map[string]api.Message{}
				loop := NewPromptLoopForTest(PromptLoopDeps{
					Projection: ProjectionDeps{
						AppendMessages: func(_ context.Context, _ string, msgs ...api.Message) error {
							for _, msg := range msgs {
								stored[msg.ID] = msg
							}
							return nil
						},
						UpdateMessage: func(_ context.Context, _, id string, msg api.Message) error {
							stored[id] = msg
							return nil
						},
					},
				})
				st := &promptLoopTurnState{history: []api.Message{{ID: "u1", Role: api.MessageRoleUser, Content: "go"}}}
				st.markCarried(st.history)
				if drafting {
					st.draftSlotID, st.draftSlotAppended = "slot-1", true
				}
				notice := func(content string) {
					var err error
					st.history, err = loop.Nudges.appendHostNudge(t.Context(), "s1", st.history,
						HostNudge{Content: content, Feedback: &api.ToolFeedback{Code: code}}, api.MessageKindCoordinatorGuidance, st)
					testutil.FailErr(t, "append notice", err)
				}
				notice("first")
				before := api.FilterPromptHistory(st.history)
				if carried {
					st.markCarried(st.history)
				}
				notice("second")
				after := api.FilterPromptHistory(st.history)
				if carried {
					if len(after) != 3 || !reflect.DeepEqual(after[:2], before) {
						t.Fatalf("history = %+v, want %+v and the second notice", after, before)
					}
				} else if len(after) != 2 || after[1].Content != "second" {
					t.Fatalf("history = %+v, want only the second notice", after)
				}
				for _, msg := range after[1:] {
					if row, ok := stored[msg.ID]; !ok || row.DraftStatus.IsDiscarded() {
						t.Fatalf("stored row of %q = %+v", msg.Content, row)
					}
				}
			})
		}
	}
}

func TestAppendHostNudgeKeepsDifferentCodes(t *testing.T) {
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Projection: ProjectionDeps{
			AppendMessages: func(_ context.Context, _ string, _ ...api.Message) error { return nil },
		},
	})
	history, err := loop.Nudges.appendHostNudge(context.Background(), "s1", nil, HostNudge{Content: "Rejected: a\nCode: ALPHA\n"}, "", nil)
	testutil.FailErr(t, "alpha", err)
	history, err = loop.Nudges.appendHostNudge(context.Background(), "s1", history, HostNudge{Content: "Rejected: b\nCode: BETA\n"}, "", nil)
	testutil.FailErr(t, "beta", err)
	if len(history) != 2 {
		t.Fatalf("different codes must both stay, history = %d", len(history))
	}
}

func TestFilterPromptHistoryKeepsToolGroupContiguousForWire(t *testing.T) {
	history := []api.Message{
		{
			ID:   "a1",
			Role: api.MessageRoleAssistant,
			ToolCalls: []api.ToolCall{
				{ID: "call_a", Name: "grep"},
				{ID: "call_b", Name: "read"},
			},
		},
		{ID: "n1", Role: api.MessageRoleUser, Content: "[host:coordinator-citation-grounding]", Visibility: api.MessageVisibilityInternal},
		{ID: "t1", Role: api.MessageRoleTool, ToolResult: &api.ToolResult{ToolCallID: "call_a", Tool: "grep"}, Content: "grep ok"},
		{ID: "t2", Role: api.MessageRoleTool, ToolResult: &api.ToolResult{ToolCallID: "call_b", Tool: "read"}, Content: "read ok"},
	}
	out := api.FilterPromptHistory(history)
	if len(out) != 4 || out[3].ID != "n1" {
		t.Fatalf("filtered order = %v want nudge after tools", []string{out[0].ID, out[1].ID, out[2].ID, out[3].ID})
	}
}

func TestDraftRecoveryPersistsBeforeRetryAndKeepsOneActiveRepair(t *testing.T) {
	var stored []api.Message
	loop := NewPromptLoopForTest(PromptLoopDeps{Projection: ProjectionDeps{
		AppendMessages: func(_ context.Context, _ string, messages ...api.Message) error {
			stored = append(stored, messages...)
			return nil
		},
		UpdateMessage: func(_ context.Context, _, _ string, _ api.Message) error { return nil },
	}})
	st := &promptLoopTurnState{draftSlotID: "draft", draftSlotAppended: true}
	nudge := HostNudge{DraftID: "draft", Content: "retry", Feedback: &api.ToolFeedback{Code: "TEST_RECOVERY"}}
	history, err := loop.Nudges.appendHostNudge(t.Context(), "session", nil, nudge, api.MessageKindCoordinatorGuidance, st)
	testutil.FailErr(t, "persist recovery", err)
	if len(stored) != 1 {
		t.Fatal("recovery must survive interruption before the retry finishes")
	}
	nudge.Content = "revised recovery"
	history, err = loop.Nudges.appendHostNudge(t.Context(), "session", history, nudge, api.MessageKindCoordinatorGuidance, st)
	testutil.FailErr(t, "supersede same draft recovery", err)
	nudge.DraftID = "later-draft"
	nudge.Content = "later recovery"
	history, err = loop.Nudges.appendHostNudge(t.Context(), "session", history, nudge, api.MessageKindCoordinatorGuidance, st)
	testutil.FailErr(t, "append later draft recovery", err)
	if len(stored) != 3 {
		t.Fatalf("stored = %d want every repair retained for audit", len(stored))
	}
	active := 0
	for _, msg := range history {
		if api.IsActiveRepair(msg) {
			active++
			if msg.Content != "later recovery" {
				t.Fatalf("active repair = %q want the latest", msg.Content)
			}
		}
	}
	if active != 1 {
		t.Fatalf("active repairs = %d want 1", active)
	}
}

func TestHostNudgesCarryTheirStoredOrdinals(t *testing.T) {
	var nextOrd int64
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Projection: ProjectionDeps{
			AppendMessages: func(_ context.Context, _ string, msgs ...api.Message) error {
				for i := range msgs {
					nextOrd++
					msgs[i].Ord = nextOrd
					msgs[i].Seq = nextOrd
				}
				return nil
			},
		},
	})
	st := &promptLoopTurnState{}
	var err error
	st.history, err = loop.Nudges.appendHostNudge(t.Context(), "s1", st.history, HostNudge{Content: "Immediate nudge\nCode: IMMEDIATE\n"}, "", st)
	testutil.FailErr(t, "append immediate nudge", err)
	if len(st.history) != 1 || st.history[0].Ord != 1 || st.history[0].Seq != 1 {
		t.Fatalf("immediate nudge = (ord=%d, seq=%d), want (1, 1)", st.history[0].Ord, st.history[0].Seq)
	}

	st.draftSlotID = "slot-1"
	st.draftSlotAppended = true
	st.history, err = loop.Nudges.appendHostNudge(t.Context(), "s1", st.history, HostNudge{Content: "Nudge while drafting\nCode: DRAFTING\n"}, "", st)
	testutil.FailErr(t, "append nudge while drafting", err)
	if len(st.history) != 2 || st.history[1].Ord != 2 || st.history[1].Seq != 2 {
		t.Fatalf("nudge while drafting = %+v, want ord 2 and seq 2", st.history[1:])
	}
}
