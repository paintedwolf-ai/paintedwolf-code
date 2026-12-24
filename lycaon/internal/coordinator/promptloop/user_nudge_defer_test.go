package promptloop

import (
	"context"
	"fmt"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestAppendUserNudgeDefersStoreWhileDraftSlotOpen(t *testing.T) {
	var appended []api.Message
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Projection: ProjectionDeps{
			AppendMessages: func(_ context.Context, _ string, msgs ...api.Message) error {
				appended = append(appended, msgs...)
				return nil
			},
		},
	})
	st := &promptLoopTurnState{draftSlotID: "slot-1", draftSlotAppended: true}
	history, err := loop.Nudges.appendHostNudge(context.Background(), "s1", nil, HostNudge{Content: "Rejected: cite evidence"}, "", st)
	testutil.FailErr(t, "append host nudge", err)
	if len(history) != 1 || history[0].Content != "Rejected: cite evidence" {
		t.Fatalf("history = %+v want one in-memory nudge", history)
	}
	if len(appended) != 0 {
		t.Fatalf("store append = %d want 0 while slot open", len(appended))
	}
	if len(st.deferredUserNudges) != 1 {
		t.Fatalf("deferred = %d want 1", len(st.deferredUserNudges))
	}
	if err := loop.Nudges.closeCoordinatorDraftSlot(context.Background(), "s1", st, "slot-1"); err != nil {
		testutil.FailErr(t, "closeCoordinatorDraftSlot", err)
	}
	if len(appended) != 1 {
		t.Fatalf("store append after close = %d want 1", len(appended))
	}
	if appended[0].Content != "Rejected: cite evidence" {
		t.Fatalf("persisted nudge = %q", appended[0].Content)
	}
}

// A repeated notice replaces the earlier one only while no request has carried
// it, wherever the earlier one is held.
func TestRepeatedNoticeReplacesOnlyWhatNoRequestCarried(t *testing.T) {
	const code = "SOURCE_EVIDENCE_UNMET_BEFORE_CLOSEOUT"
	for _, deferred := range []bool{false, true} {
		for _, carried := range []bool{false, true} {
			t.Run(fmt.Sprintf("deferred=%v/carried=%v", deferred, carried), func(t *testing.T) {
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
				if deferred {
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
				testutil.FailErr(t, "close slot", loop.Nudges.closeCoordinatorDraftSlot(t.Context(), "s1", st, st.draftSlotID))
				for _, msg := range after[1:] {
					if row, ok := stored[msg.ID]; !ok || row.DraftStatus.IsDiscarded() {
						t.Fatalf("stored row of %q = %+v", msg.Content, row)
					}
				}
			})
		}
	}
}

func TestFlushDeferredUserNudgesOneBatch(t *testing.T) {
	var batches []int
	loop := NewPromptLoopForTest(PromptLoopDeps{
		Projection: ProjectionDeps{
			AppendMessages: func(_ context.Context, _ string, msgs ...api.Message) error {
				batches = append(batches, len(msgs))
				return nil
			},
		},
	})
	st := &promptLoopTurnState{draftSlotID: "slot-1", draftSlotAppended: true}
	history, err := loop.Nudges.appendHostNudge(context.Background(), "s1", nil, HostNudge{Content: "Rejected: a\nCode: ALPHA\n"}, "", st)
	testutil.FailErr(t, "alpha", err)
	_, err = loop.Nudges.appendHostNudge(context.Background(), "s1", history, HostNudge{Content: "Rejected: b\nCode: BETA\n"}, "", st)
	testutil.FailErr(t, "beta", err)
	if err := loop.Nudges.closeCoordinatorDraftSlot(context.Background(), "s1", st, "slot-1"); err != nil {
		testutil.FailErr(t, "close slot", err)
	}
	if len(batches) != 1 || batches[0] != 2 {
		t.Fatalf("flush batches = %v want one batch of 2", batches)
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
	if len(stored) != 1 || len(st.deferredUserNudges) != 0 {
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

func TestAppendAndFlushHostNudgesStampCanonicalOrdinals(t *testing.T) {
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
	st.history, err = loop.Nudges.appendHostNudge(t.Context(), "s1", st.history, HostNudge{Content: "Deferred nudge\nCode: DEFERRED\n"}, "", st)
	testutil.FailErr(t, "append deferred nudge", err)
	if len(st.history) != 2 || st.history[1].Ord != 0 {
		t.Fatalf("deferred nudge before flush = %+v, want Ord=0", st.history[1])
	}
	testutil.FailErr(t, "close draft slot and flush deferred nudges", loop.Nudges.closeCoordinatorDraftSlot(t.Context(), "s1", st, "slot-1"))
	if st.history[1].Ord != 2 || st.history[1].Seq != 2 {
		t.Fatalf("flushed deferred nudge in history = (ord=%d, seq=%d), want (2, 2)", st.history[1].Ord, st.history[1].Seq)
	}
}
