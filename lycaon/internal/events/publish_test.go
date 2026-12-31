package events

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func testPublisher(t *testing.T) (*Publisher, *MemoryHub, <-chan api.EventEnvelope, func()) {
	t.Helper()
	hub := NewMemoryHub()
	pub := &Publisher{
		Hub: hub,
		SessionProject: func(_ context.Context, sessionID string) (string, bool) {
			return "84a676a3-ccd2-5967-97ed-fd384c0b9003", sessionID != ""
		},
	}
	ctx := context.Background()
	ch, unsub, err := hub.Subscribe(ctx, Subscription{Project: "84a676a3-ccd2-5967-97ed-fd384c0b9003", Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "hub.Subscribe failed", err)
	return pub, hub, ch, unsub
}

func expectTopic(t *testing.T, ch <-chan api.EventEnvelope, topic api.EventTopic) api.EventEnvelope {
	t.Helper()
	select {
	case envelope := <-ch:
		if envelope.Topic != topic {
			t.Fatalf("topic = %q want %s", envelope.Topic, topic)
		}
		return envelope
	case <-t.Context().Done():
		t.Fatalf("timeout waiting for %s event", topic)
	}
	return api.EventEnvelope{}
}

func expectTopicAfterFlush(t *testing.T, hub *MemoryHub, ch <-chan api.EventEnvelope, topic api.EventTopic) api.EventEnvelope {
	t.Helper()
	hub.FlushDebounced()
	return expectTopic(t, ch, topic)
}

func TestPublisherPublishSession(t *testing.T) {
	pub, hub, ch, unsub := testPublisher(t)
	defer unsub()
	pub.PublishSession(context.Background(), "84a676a3-ccd2-5967-97ed-fd384c0b9003", "sess-1", api.SessionStatusIdle, "hi")
	expectTopicAfterFlush(t, hub, ch, api.EventTopicSession)
}

func TestPublisherPublishLLM(t *testing.T) {
	pub, hub, ch, unsub := testPublisher(t)
	defer unsub()
	pub.PublishLLM(context.Background(), "84a676a3-ccd2-5967-97ed-fd384c0b9003", "sess-1", api.LLMCallEvent{Status: api.LLMCallStatusOK})
	expectTopicAfterFlush(t, hub, ch, api.EventTopicLLM)
}

func TestPublisherPublishOAR(t *testing.T) {
	pub, _, ch, unsub := testPublisher(t)
	defer unsub()
	want := api.OAROnFireEvent{Rule: "publisher/RULE", Anchor: "tool.pre_invoke", Effect: "warn"}
	testutil.FailErr(t, "publish OAR event", pub.PublishOAR(t.Context(), "sess-1", want))
	envelope := expectTopic(t, ch, api.EventTopicOAR)
	if envelope.Scope.Kind != api.EventScopeSession || envelope.Scope.ProjectID != "84a676a3-ccd2-5967-97ed-fd384c0b9003" || envelope.Scope.SessionID != "sess-1" {
		t.Fatalf("scope = %#v", envelope.Scope)
	}
	var got api.OAROnFireEvent
	testutil.FailErr(t, "decode OAR event", json.Unmarshal(envelope.Data, &got))
	want.SessionID = "sess-1"
	if got != want {
		t.Fatalf("event = %#v, want %#v", got, want)
	}
}

// Session identity separates turns on the project-scoped stream.
func TestPublisherPublishLLMStampsSessionID(t *testing.T) {
	pub, hub, ch, unsub := testPublisher(t)
	defer unsub()
	pub.PublishLLM(context.Background(), "84a676a3-ccd2-5967-97ed-fd384c0b9003", "sess-1", api.LLMCallEvent{Status: api.LLMCallStatusActive})
	env := expectTopicAfterFlush(t, hub, ch, api.EventTopicLLM)
	var ev api.LLMCallEvent
	if err := json.Unmarshal(env.Data, &ev); err != nil {
		testutil.FailErr(t, "unmarshal JSON document", err)
	}
	if ev.SessionID != "sess-1" {
		t.Fatalf("SessionID = %q, want %q", ev.SessionID, "sess-1")
	}
}

func TestPublisherPublishCost(t *testing.T) {
	pub, hub, ch, unsub := testPublisher(t)
	defer unsub()
	summary := api.CostSummary{
		Scope:            api.CostScopeSession,
		SessionID:        "sess-1",
		EstimatedNanoUsd: 600_000_000,
		TokenTotals:      api.TokenTotals{Prompt: 1000, Completion: 250, CacheRead: 10_000},
		Coordinator: api.CostBreakdown{
			EstimatedNanoUsd: 400_000_000,
			TokenTotals:      api.TokenTotals{Prompt: 600, Completion: 150},
		},
		Workers: api.CostBreakdown{
			EstimatedNanoUsd: 100_000_000,
			TaskCount:        2,
			TokenTotals:      api.TokenTotals{Prompt: 300, Completion: 75},
		},
		Summarizer: api.CostBreakdown{
			EstimatedNanoUsd: 20_000_000,
			TokenTotals:      api.TokenTotals{Prompt: 100, Completion: 25},
		},
		CacheRefresh: &api.CostBreakdown{
			EstimatedNanoUsd: 80_000_000,
			TokenTotals:      api.TokenTotals{CacheRead: 10_000},
		},
	}
	pub.PublishCost(context.Background(), "84a676a3-ccd2-5967-97ed-fd384c0b9003", "sess-1", cost.CostEventFromSummary(summary))
	env := expectTopicAfterFlush(t, hub, ch, api.EventTopicCost)
	raw, err := json.Marshal(env.Data)
	testutil.FailErr(t, "marshal published cost event data", err)
	var got api.CostEvent
	testutil.FailErr(t, "unmarshal published cost event", json.Unmarshal(raw, &got))
	if got.Scope != api.CostScopeSession || got.SessionID != "sess-1" || got.EstimatedNanoUsd != 600_000_000 {
		t.Fatalf("published cost header = %+v", got)
	}
	if got.Coordinator.EstimatedNanoUsd != 400_000_000 || got.Coordinator.TokenTotals.Prompt != 600 {
		t.Fatalf("published coordinator = %+v", got.Coordinator)
	}
	if got.Workers.EstimatedNanoUsd != 100_000_000 || got.Workers.TaskCount != 2 || got.Workers.TokenTotals.Prompt != 300 {
		t.Fatalf("published workers = %+v", got.Workers)
	}
	if got.Summarizer.EstimatedNanoUsd != 20_000_000 || got.Summarizer.TokenTotals.Prompt != 100 {
		t.Fatalf("published summarizer = %+v", got.Summarizer)
	}
	if got.CacheRefresh == nil || got.CacheRefresh.EstimatedNanoUsd != 80_000_000 || got.CacheRefresh.TokenTotals.CacheRead != 10_000 {
		t.Fatalf("published cache_refresh = %+v", got.CacheRefresh)
	}
}

func TestPublisherPublishWorkflow(t *testing.T) {
	pub, _, ch, unsub := testPublisher(t)
	defer unsub()
	pub.PublishWorkflow(context.Background(), "84a676a3-ccd2-5967-97ed-fd384c0b9003", "sess-1", api.WorkflowEvent{WorkflowRunID: "run-1"})
	expectTopic(t, ch, api.EventTopicWorkflow)
}

func TestPublisherPublishGrounding(t *testing.T) {
	pub, _, ch, unsub := testPublisher(t)
	defer unsub()
	pub.PublishGrounding(context.Background(), "84a676a3-ccd2-5967-97ed-fd384c0b9003", "sess-1", "COORDINATOR_UNGROUNDED_CLAIM", "leg-1", "dep-1", false)
	expectTopic(t, ch, api.EventTopicGrounding)
}

func TestPublisherPublishProgress(t *testing.T) {
	pub, _, ch, unsub := testPublisher(t)
	defer unsub()
	pub.PublishProgress(context.Background(), "sess-1", 3)
	env := expectTopic(t, ch, api.EventTopicProgress)
	if env.Scope.Kind != api.EventScopeSession || env.Scope.ProjectID != "84a676a3-ccd2-5967-97ed-fd384c0b9003" || env.Scope.SessionID != "sess-1" {
		t.Fatalf("scope = %#v", env.Scope)
	}
}

func TestPublisherPublishGatePending(t *testing.T) {
	pub, _, ch, unsub := testPublisher(t)
	defer unsub()
	pub.PublishGatePending(context.Background(), "84a676a3-ccd2-5967-97ed-fd384c0b9003", "sess-1", api.WorkflowEvent{WorkflowRunID: "run-1", Event: "gate_pending"})
	expectTopic(t, ch, api.EventTopicWorkflow)
}

func TestPublisherPublishWorkflowPersisted(t *testing.T) {
	pub, _, ch, unsub := testPublisher(t)
	defer unsub()
	pub.PublishWorkflowPersisted(context.Background(), "84a676a3-ccd2-5967-97ed-fd384c0b9003", "sess-1", api.WorkflowEvent{WorkflowID: "wf-1"})
	expectTopic(t, ch, api.EventTopicWorkflow)
}

func TestPublisherPublishLLMAssignsCallID(t *testing.T) {
	pub, hub, ch, unsub := testPublisher(t)
	defer unsub()
	pub.PublishLLM(context.Background(), "84a676a3-ccd2-5967-97ed-fd384c0b9003", "sess-1", api.LLMCallEvent{Status: api.LLMCallStatusOK})
	hub.FlushDebounced()
	select {
	case envelope := <-ch:
		var ev api.LLMCallEvent
		if err := json.Unmarshal(envelope.Data, &ev); err != nil {
			testutil.FailErr(t, "unmarshal JSON document", err)
		}
		if ev.CallID == "" {
			t.Fatal("expected generated call_id")
		}
	case <-t.Context().Done():
		t.Fatal("timeout")
	}
}

// blockingSessionUI holds one session build open while another completes.
type blockingSessionUI struct {
	release chan struct{}
	entered chan struct{}
}

func (s *blockingSessionUI) ComputeSessionUI(context.Context, string) (*api.SessionUiState, error) {
	s.entered <- struct{}{}
	<-s.release
	return &api.SessionUiState{}, nil
}

type staticSessionUI struct{}

func (staticSessionUI) ComputeSessionUI(context.Context, string) (*api.SessionUiState, error) {
	return &api.SessionUiState{}, nil
}

// A delayed session build cannot replace a newer published revision.
func TestPublisherPublishSessionOrdersConcurrentBuildsByCallNotFinish(t *testing.T) {
	hub := NewMemoryHub()
	slow := &blockingSessionUI{release: make(chan struct{}), entered: make(chan struct{})}
	pub := &Publisher{Hub: hub, SessionUI: slow}
	ctx := context.Background()

	ch, unsub, err := hub.Subscribe(ctx, Subscription{Project: "84a676a3-ccd2-5967-97ed-fd384c0b9003", Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "hub.Subscribe failed", err)
	defer unsub()

	// The slow build is called first (lower revision) and blocks mid-build.
	done := make(chan struct{})
	go func() {
		pub.PublishSession(ctx, "84a676a3-ccd2-5967-97ed-fd384c0b9003", "sess-1", api.SessionStatusBusy, "")
		close(done)
	}()
	<-slow.entered

	// The fast build is called second (higher revision) and finishes first.
	pub.SessionUI = staticSessionUI{}
	pub.PublishSession(ctx, "84a676a3-ccd2-5967-97ed-fd384c0b9003", "sess-1", api.SessionStatusIdle, "done")

	// Release the stale build after the fresh revision publishes.
	close(slow.release)
	<-done

	hub.FlushDebounced()
	var (
		drained    int
		maxRev     uint64
		maxStatus  api.SessionStatus
		maxLastMsg string
		idleRev    uint64
		busyRev    uint64
	)
	for {
		select {
		case envelope := <-ch:
			if envelope.Topic != api.EventTopicSession {
				t.Fatalf("topic = %q, want %s", envelope.Topic, api.EventTopicSession)
			}
			var ev api.SessionEvent
			testutil.FailErr(t, "unmarshal session event", json.Unmarshal(envelope.Data, &ev))
			drained++
			if ev.Status == api.SessionStatusIdle {
				idleRev = envelope.EntityRevision
			}
			if ev.Status == api.SessionStatusBusy {
				busyRev = envelope.EntityRevision
			}
			if envelope.EntityRevision >= maxRev {
				maxRev = envelope.EntityRevision
				maxStatus = ev.Status
				maxLastMsg = ev.LastMessage
			}
		default:
			goto doneDraining
		}
	}
doneDraining:
	if drained != 2 {
		t.Fatalf("drained %d session envelopes, want 2 (idle edge followed by late busy edge)", drained)
	}
	if maxRev == 0 || maxStatus != api.SessionStatusIdle || maxLastMsg != "done" {
		t.Fatalf("maximal-revision session state = status %q msg %q rev %d, want idle \"done\"", maxStatus, maxLastMsg, maxRev)
	}
	if idleRev <= busyRev {
		t.Fatalf("idle revision %d must exceed stale busy revision %d", idleRev, busyRev)
	}
}

// blockingBoardSource lets a test hold one BuildView call open while another
// runs to completion, to reproduce a slow build finishing after a fast one.
type blockingBoardSource struct {
	release chan struct{}
	entered chan struct{}
}

func (s *blockingBoardSource) BuildView(_ context.Context, _, _, _ string, _ api.BoardDetailLevel) (api.BoardView, error) {
	if s.entered != nil {
		s.entered <- struct{}{}
	}
	if s.release != nil {
		<-s.release
	}
	return api.BoardView{Summary: "stale"}, nil
}

type staticBoardSource struct{ summary string }

func (s staticBoardSource) BuildView(_ context.Context, _, _, _ string, _ api.BoardDetailLevel) (api.BoardView, error) {
	return api.BoardView{Summary: s.summary}, nil
}

// A delayed board build cannot replace a newer published revision, even when
// the newer snapshot already flushed before the stale build finishes.
func TestPublisherPublishBoardOrdersConcurrentBuildsByCallNotFinish(t *testing.T) {
	hub := NewMemoryHub()
	slow := &blockingBoardSource{release: make(chan struct{}), entered: make(chan struct{})}
	pub := &Publisher{Hub: hub, Board: slow}
	ctx := context.Background()
	const project = "84a676a3-ccd2-5967-97ed-fd384c0b9003"

	ch, unsub, err := hub.Subscribe(ctx, Subscription{Project: project, Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "hub.Subscribe failed", err)
	defer unsub()

	// The slow build is called first (revision 1) and blocks mid-build.
	done := make(chan struct{})
	go func() {
		pub.PublishBoard(ctx, project, "sess-1")
		close(done)
	}()
	<-slow.entered

	// The fast build is called second (revision 2) and finishes and flushes first.
	pub.Board = staticBoardSource{summary: "fresh"}
	pub.PublishBoard(ctx, project, "sess-1")

	envelope := expectTopicAfterFlush(t, hub, ch, api.EventTopicBoard)
	var ev api.BoardEvent
	testutil.FailErr(t, "unmarshal fresh board event", json.Unmarshal(envelope.Data, &ev))
	if ev.Snapshot.Summary != "fresh" || envelope.EntityRevision != 2 {
		t.Fatalf("first board event = summary %q rev %d, want fresh rev 2", ev.Snapshot.Summary, envelope.EntityRevision)
	}

	// Release the stale build after revision 2 already flushed and flush again:
	// no stale snapshot may be published on the stream.
	close(slow.release)
	<-done
	hub.FlushDebounced()

	select {
	case stale := <-ch:
		t.Fatalf("stale board build published after newer snapshot flushed: %+v", stale)
	default:
	}

	// Another session facet and a newer revision on sess-1 still publish normally.
	pub.Board = staticBoardSource{summary: "other-session"}
	pub.PublishBoard(ctx, project, "sess-2")
	otherEnv := expectTopicAfterFlush(t, hub, ch, api.EventTopicBoard)
	var otherEv api.BoardEvent
	testutil.FailErr(t, "unmarshal other session board event", json.Unmarshal(otherEnv.Data, &otherEv))
	if otherEv.SessionID != "sess-2" || otherEv.Snapshot.Summary != "other-session" {
		t.Fatalf("other session board event = %+v", otherEv)
	}

	pub.Board = staticBoardSource{summary: "newest"}
	pub.PublishBoard(ctx, project, "sess-1")
	newestEnv := expectTopicAfterFlush(t, hub, ch, api.EventTopicBoard)
	var newestEv api.BoardEvent
	testutil.FailErr(t, "unmarshal newest board event", json.Unmarshal(newestEnv.Data, &newestEv))
	if newestEv.Snapshot.Summary != "newest" || newestEnv.EntityRevision <= envelope.EntityRevision {
		t.Fatalf("newest board event = summary %q rev %d, want newest rev > %d", newestEv.Snapshot.Summary, newestEnv.EntityRevision, envelope.EntityRevision)
	}
}

// Each session has its own board debounce window.
func TestPublisherPublishBoardFacetsBySession(t *testing.T) {
	hub := NewMemoryHub()
	pub := &Publisher{Hub: hub, Board: staticBoardSource{summary: "s"}}
	ctx := context.Background()

	ch, unsub, err := hub.Subscribe(ctx, Subscription{Project: "84a676a3-ccd2-5967-97ed-fd384c0b9003", Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "hub.Subscribe failed", err)
	defer unsub()

	pub.PublishBoard(ctx, "84a676a3-ccd2-5967-97ed-fd384c0b9003", "sess-1")
	pub.PublishBoard(ctx, "84a676a3-ccd2-5967-97ed-fd384c0b9003", "sess-2")
	hub.FlushDebounced()

	seen := map[string]bool{}
	for i := 0; i < 2; i++ {
		envelope := expectTopic(t, ch, api.EventTopicBoard)
		var ev api.BoardEvent
		testutil.FailErr(t, "unmarshal board event", json.Unmarshal(envelope.Data, &ev))
		seen[ev.SessionID] = true
	}
	if !seen["sess-1"] || !seen["sess-2"] {
		t.Fatalf("expected board events for both sessions, got %#v", seen)
	}
}

func TestPublisherPublishCheckpoint(t *testing.T) {
	hub := NewMemoryHub()
	pub := &Publisher{Hub: hub}
	ctx := context.Background()

	ch, unsub, err := hub.Subscribe(ctx, Subscription{Project: "84a676a3-ccd2-5967-97ed-fd384c0b9003", Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "hub.Subscribe failed", err)
	defer unsub()

	pub.PublishCheckpoint(ctx, "84a676a3-ccd2-5967-97ed-fd384c0b9003", "session-1", api.CheckpointEvent{
		ID:        "chk-1",
		SessionID: "session-1",
		Kind:      api.CheckpointKindToolApproval,
		Status:    api.CheckpointStatusPending,
		ToolApproval: &api.ToolApprovalPayload{
			Plan: api.ApprovalPlan{
				Presentation: api.ApprovalPlanPresentation{Tool: "write", Action: "Approve write"},
			},
		},
	})

	expectTopic(t, ch, api.EventTopicCheckpoint)
}

func TestPublisherPublishCheckpointImmediate(t *testing.T) {
	hub := NewMemoryHub()
	pub := &Publisher{Hub: hub}
	ctx := context.Background()

	ch, unsub, err := hub.Subscribe(ctx, Subscription{Project: "84a676a3-ccd2-5967-97ed-fd384c0b9003", Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "hub.Subscribe failed", err)
	defer unsub()

	for i := 0; i < 2; i++ {
		pub.PublishCheckpoint(ctx, "84a676a3-ccd2-5967-97ed-fd384c0b9003", "session-1", api.CheckpointEvent{
			ID:        "chk-1",
			SessionID: "session-1",
			Kind:      api.CheckpointKindToolApproval,
			Status:    api.CheckpointStatusPending,
		})
	}

	for i := 0; i < 2; i++ {
		expectTopic(t, ch, api.EventTopicCheckpoint)
	}
}

func TestPublisherPublishCheckpointPayload(t *testing.T) {
	hub := NewMemoryHub()
	pub := &Publisher{Hub: hub}
	ctx := context.Background()

	ch, unsub, err := hub.Subscribe(ctx, Subscription{Project: "84a676a3-ccd2-5967-97ed-fd384c0b9003", Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "hub.Subscribe failed", err)
	defer unsub()

	pub.PublishCheckpoint(ctx, "84a676a3-ccd2-5967-97ed-fd384c0b9003", "session-1", api.CheckpointEvent{
		ID:        "chk-1",
		SessionID: "session-1",
		Kind:      api.CheckpointKindToolApproval,
		Status:    api.CheckpointStatusPending,
		ToolApproval: &api.ToolApprovalPayload{
			Plan: api.ApprovalPlan{
				Presentation: api.ApprovalPlanPresentation{Tool: "write", Action: "Approve write"},
			},
		},
	})

	select {
	case envelope := <-ch:
		if envelope.Topic != api.EventTopicCheckpoint {
			t.Fatalf("topic = %q want checkpoint", envelope.Topic)
		}
		var ev api.CheckpointEvent
		if err := json.Unmarshal(envelope.Data, &ev); err != nil {
			testutil.FailErr(t, "unmarshal JSON document", err)
		}
		if ev.ID != "chk-1" || ev.ToolApproval == nil || ev.ToolApproval.Plan.Presentation.Tool != "write" || ev.Status != api.CheckpointStatusPending {
			t.Fatalf("event = %+v", ev)
		}
	case <-t.Context().Done():
		t.Fatal("timeout waiting for checkpoint event")
	}
}

// Den renders stopped versus broken from idle_disposition alone.
func TestPublisherPublishSessionIdleCarriesDisposition(t *testing.T) {
	cases := []struct {
		name        string
		disposition api.SessionIdleDisposition
	}{
		{"normal end", api.SessionIdleDispositionCompleted},
		{"user stop", api.SessionIdleDispositionUserStopped},
		{"caught turn failure", api.SessionIdleDispositionTurnError},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pub, hub, ch, unsub := testPublisher(t)
			defer unsub()
			pub.PublishSessionIdle(context.Background(), "84a676a3-ccd2-5967-97ed-fd384c0b9003", "sess-1", "hi", tc.disposition)
			envelope := expectTopicAfterFlush(t, hub, ch, api.EventTopicSession)
			var ev api.SessionEvent
			testutil.FailErr(t, "decode session event", json.Unmarshal(envelope.Data, &ev))
			if ev.Status != api.SessionStatusIdle {
				t.Fatalf("status = %q, want idle", ev.Status)
			}
			if ev.IdleDisposition != tc.disposition {
				t.Fatalf("idle_disposition = %q, want %q", ev.IdleDisposition, tc.disposition)
			}
		})
	}
}

// Idle disposition describes settled turns only.
func TestPublisherPublishSessionLeavesDispositionUnsetWhenBusy(t *testing.T) {
	pub, hub, ch, unsub := testPublisher(t)
	defer unsub()
	pub.PublishSession(context.Background(), "84a676a3-ccd2-5967-97ed-fd384c0b9003", "sess-1", api.SessionStatusBusy, "hi")
	envelope := expectTopicAfterFlush(t, hub, ch, api.EventTopicSession)
	var ev api.SessionEvent
	testutil.FailErr(t, "decode session event", json.Unmarshal(envelope.Data, &ev))
	if ev.IdleDisposition != "" {
		t.Fatalf("idle_disposition = %q, want empty on a busy event", ev.IdleDisposition)
	}
}

// A supplied call ID correlates every event for one provider call.
func TestPublishLLMPreservesCallID(t *testing.T) {
	ctx := context.Background()
	hub := NewMemoryHub()
	pub := &Publisher{Hub: hub}

	ch, unsubscribe, err := hub.Subscribe(ctx, Subscription{Project: "", Viewer: testutil.HostOwner()})
	testutil.FailErr(t, "subscribe", err)
	defer unsubscribe()

	const callID = "call-1"
	pub.PublishLLM(ctx, "d54876ce-88f5-573c-b1e0-763252826c33", "sess-1", api.LLMCallEvent{
		CallID: callID,
		Status: api.LLMCallStatusActive,
	})

	select {
	case env := <-ch:
		var ev api.LLMCallEvent
		testutil.FailErr(t, "unmarshal", json.Unmarshal(env.Data, &ev))
		if ev.CallID != callID {
			t.Fatalf("call_id = %q, want the supplied %q", ev.CallID, callID)
		}
	case <-t.Context().Done():
		t.Fatal("no llm event delivered")
	}
}

func TestContinuationAndNoticeReachTheSessionSubscriber(t *testing.T) {
	pub, _, ch, unsub := testPublisher(t)
	defer unsub()
	const project = "84a676a3-ccd2-5967-97ed-fd384c0b9003"
	a := api.ActionContinuation{ContinuationID: "approval", SessionID: "chat", State: api.ContinuationStatePending}
	pub.PublishContinuation(t.Context(), project, a)
	got := expectTopic(t, ch, api.EventTopicContinuation)
	var action api.ActionContinuation
	testutil.FailErr(t, "decode action", json.Unmarshal(got.Data, &action))
	if action.ContinuationID != a.ContinuationID || action.SessionID != a.SessionID {
		t.Fatalf("action = %+v", action)
	}
	n := api.ContinuationNotice{ContinuationID: a.ContinuationID, SessionID: a.SessionID, Revision: 2}
	pub.PublishContinuationNotice(t.Context(), project, n)
	got = expectTopic(t, ch, api.EventTopicContinuationNotice)
	var notice api.ContinuationNotice
	testutil.FailErr(t, "decode notice", json.Unmarshal(got.Data, &notice))
	if notice != n {
		t.Fatalf("notice = %+v", notice)
	}
}

func TestCloneCommandActivityProgramSharesNothing(t *testing.T) {
	exitCode := 7
	httpStatus := 201
	port := 8080
	wantDecidedAt := time.Date(2026, 12, 30, 10, 0, 0, 0, time.UTC)
	decidedAt := wantDecidedAt

	orig := &api.CommandProgramReceipt{
		ID: "prog-1",
		Activities: []api.CommandActivity{
			{
				ID: "act-1",
				Action: &api.ActionDescriptor{
					Label:  "Run",
					Status: "completed",
					Facts: []api.ActionFact{
						{
							Kind:           api.ActionFactResult,
							ExitCode:       &exitCode,
							HTTPStatus:     &httpStatus,
							Port:           &port,
							DecidedAt:      &decidedAt,
							Items:          []string{"a"},
							Sequence:       []string{"s1"},
							Hosts:          []string{"example.com"},
							SourceWindows:  []string{"win-1"},
							SourceCoverage: []api.CommandFolderCoverage{{Folder: "/repo", Boundaries: []api.SourceWindowBoundary{{}}}},
						},
					},
					Links: []api.ActionLink{
						{
							Kind: "receipt",
							ContentRef: &api.ChatContentReference{
								Field:       "output",
								PreviewRows: []api.ChatContentRow{{}},
							},
							Receipts: []api.ActionReceiptScope{{ProgramID: "prog-1", ActivityID: "act-1"}},
						},
					},
				},
			},
		},
	}

	cloned := cloneCommandActivityProgram(orig)
	if cloned == nil || len(cloned.Activities) != 1 || cloned.Activities[0].Action == nil {
		t.Fatalf("unexpected clone: %+v", cloned)
	}

	// Mutate every nested pointer and slice in the original.
	*orig.Activities[0].Action.Facts[0].ExitCode = 99
	*orig.Activities[0].Action.Facts[0].HTTPStatus = 500
	*orig.Activities[0].Action.Facts[0].Port = 9999
	*orig.Activities[0].Action.Facts[0].DecidedAt = wantDecidedAt.Add(time.Hour)
	orig.Activities[0].Action.Facts[0].Items[0] = "mutated"
	orig.Activities[0].Action.Facts[0].Sequence[0] = "mutated"
	orig.Activities[0].Action.Facts[0].Hosts[0] = "mutated"
	orig.Activities[0].Action.Facts[0].SourceWindows[0] = "mutated"
	orig.Activities[0].Action.Facts[0].SourceCoverage[0].Folder = "/mutated"
	orig.Activities[0].Action.Links[0].Receipts[0].ActivityID = "mutated"
	orig.Activities[0].Action.Links[0].ContentRef.Field = "mutated"

	fact := cloned.Activities[0].Action.Facts[0]
	if fact.ExitCode == nil || *fact.ExitCode != 7 {
		t.Fatalf("cloned ExitCode = %v, want 7", fact.ExitCode)
	}
	if fact.HTTPStatus == nil || *fact.HTTPStatus != 201 {
		t.Fatalf("cloned HTTPStatus = %v, want 201", fact.HTTPStatus)
	}
	if fact.Port == nil || *fact.Port != 8080 {
		t.Fatalf("cloned Port = %v, want 8080", fact.Port)
	}
	if fact.DecidedAt == nil || !fact.DecidedAt.Equal(wantDecidedAt) {
		t.Fatalf("cloned DecidedAt = %v, want %v", fact.DecidedAt, wantDecidedAt)
	}
	if fact.Items[0] != "a" || fact.Sequence[0] != "s1" || fact.Hosts[0] != "example.com" || fact.SourceWindows[0] != "win-1" || fact.SourceCoverage[0].Folder != "/repo" {
		t.Fatalf("cloned fact slices mutated: %+v", fact)
	}
	link := cloned.Activities[0].Action.Links[0]
	if link.Receipts[0].ActivityID != "act-1" {
		t.Fatalf("cloned link receipts mutated: %+v", link.Receipts)
	}
	if link.ContentRef == nil || link.ContentRef.Field != "output" {
		t.Fatalf("cloned link ContentRef mutated: %+v", link.ContentRef)
	}
}
