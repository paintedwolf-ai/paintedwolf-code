package events

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestActivitySnapshotsReplaceMissedEdges(t *testing.T) {
	for _, kind := range []api.ActivityKind{"running_tool", "awaiting_wake", "preparing_context"} {
		t.Run(string(kind), func(t *testing.T) {
			publisher := &Publisher{}
			lease := api.ActivityEvent{ActivityID: "lease", Kind: kind, Status: api.ActivityStatusActive, StartedAt: time.Now(), WaitTriggers: []string{"timer"}}
			publisher.PublishActivity(t.Context(), "project", "session", lease)
			publisher.PublishActivity(t.Context(), "project", "other", lease)
			lease.WaitTriggers[0] = "changed"
			snapshot := publisher.SessionActivities("session")
			if len(snapshot) != 1 || snapshot[0].WaitTriggers[0] != "timer" {
				t.Fatalf("active snapshot lost lease ownership: %+v", snapshot)
			}
			snapshot[0].WaitTriggers[0] = "mutated snapshot"
			if publisher.SessionActivities("session")[0].WaitTriggers[0] != "timer" {
				t.Fatal("snapshot mutation changed the publisher's active lease")
			}
			lease.Status = api.ActivityStatusDone
			publisher.PublishActivity(t.Context(), "project", "session", lease)
			publisher.PublishActivity(t.Context(), "project", "session", lease)
			if got := publisher.SessionActivities("session"); len(got) != 0 {
				t.Fatalf("settled lease survived: %+v", got)
			}
			if got := publisher.SessionActivities("other"); len(got) != 1 {
				t.Fatalf("settlement changed another session: %+v", got)
			}
			if got := (&Publisher{}).SessionActivities("other"); len(got) != 0 {
				t.Fatalf("new host inherited process-local work: %+v", got)
			}
		})
	}
}

func TestSessionLLMCallSnapshotAndMonotonicSeq(t *testing.T) {
	pub := &Publisher{}
	started := time.Date(2026, 12, 13, 5, 0, 0, 0, time.UTC)
	nextRetry := started.Add(18 * time.Second)

	pub.PublishLLM(t.Context(), "project", "sess-1", api.LLMCallEvent{
		CallID:           "call-1",
		Provider:         "openai-1",
		Model:            "gpt-5",
		Status:           api.LLMCallStatusActive,
		WaitPhase:        api.LLMCallWaitPhaseCapacityBackoff,
		StartedAt:        &started,
		NextRetryAt:      &nextRetry,
		Writes:           1,
		ScheduledAttempt: 2,
		Attempt:          2,
		RetryReason:      api.LLMRetryReasonCapacity,
	})
	snap, seq, epoch := pub.SessionLLMCallSnapshot("sess-1")
	if snap == nil {
		t.Fatal("expected active LLM call snapshot")
	}
	if seq != 1 || epoch == "" {
		t.Fatalf("unexpected snapshot floor/epoch: seq=%d epoch=%q", seq, epoch)
	}
	if snap.CallID != "call-1" || snap.WaitPhase != api.LLMCallWaitPhaseCapacityBackoff || snap.Seq != 1 || snap.Writes != 1 || snap.MaxAttempts != 0 {
		t.Fatalf("unexpected snapshot: %+v", snap)
	}
	if snap.StartedAt == nil || !snap.StartedAt.Equal(started) || snap.NextRetryAt == nil || !snap.NextRetryAt.Equal(nextRetry) {
		t.Fatalf("unexpected snapshot timestamps: %+v", snap)
	}
	// Mutating returned snapshot must not mutate stored state.
	*snap.NextRetryAt = started.Add(time.Hour)
	if cur, _, _ := pub.SessionLLMCallSnapshot("sess-1"); !cur.NextRetryAt.Equal(nextRetry) {
		t.Fatal("snapshot mutation leaked into publisher state")
	}

	// Replacement call receives strictly higher seq.
	pub.PublishLLM(t.Context(), "project", "sess-1", api.LLMCallEvent{
		CallID:    "call-2",
		Provider:  "openai-1",
		Model:     "gpt-5",
		Status:    api.LLMCallStatusActive,
		WaitPhase: api.LLMCallWaitPhaseAwaitingResponse,
		StartedAt: &started,
		Writes:    1,
	})
	snap2, seq2, epoch2 := pub.SessionLLMCallSnapshot("sess-1")
	if snap2 == nil || snap2.CallID != "call-2" || snap2.Seq <= snap.Seq || seq2 != snap2.Seq || epoch2 != epoch {
		t.Fatalf("expected call-2 with higher seq and same epoch, got snap=%+v seq=%d epoch=%q", snap2, seq2, epoch2)
	}

	// Terminal event for old call-1 must NOT clear active call-2.
	pub.PublishLLM(t.Context(), "project", "sess-1", api.LLMCallEvent{
		CallID:        "call-1",
		Status:        api.LLMCallStatusError,
		TerminalCause: api.LLMCallTerminalCauseCanceled,
	})
	if cur, _, _ := pub.SessionLLMCallSnapshot("sess-1"); cur == nil || cur.CallID != "call-2" {
		t.Fatalf("stale terminal call-1 cleared call-2: %+v", cur)
	}

	// Terminal event for active call-2 clears snapshot.
	pub.PublishLLM(t.Context(), "project", "sess-1", api.LLMCallEvent{
		CallID:            "call-2",
		Status:            api.LLMCallStatusError,
		TerminalCause:     api.LLMCallTerminalCauseResponseHeaderTimeout,
		UncertainDelivery: true,
	})
	if cur, _, _ := pub.SessionLLMCallSnapshot("sess-1"); cur != nil {
		t.Fatalf("expected cleared snapshot after terminal event, got %+v", cur)
	}

	// Late active callback for terminated call-2 must be dropped (cannot resurrect or advance seq).
	_, seqBefore := pub.order.floor()
	pub.PublishLLM(t.Context(), "project", "sess-1", api.LLMCallEvent{
		CallID:    "call-2",
		Status:    api.LLMCallStatusActive,
		WaitPhase: api.LLMCallWaitPhaseAwaitingResponse,
		Writes:    1,
	})
	if cur, _, _ := pub.SessionLLMCallSnapshot("sess-1"); cur != nil {
		t.Fatalf("late active callback resurrected terminated call-2: %+v", cur)
	}
	if _, seqAfter := pub.order.floor(); seqAfter != seqBefore {
		t.Fatalf("late active callback for terminated call advanced seq from %d to %d", seqBefore, seqAfter)
	}
}

func TestSessionLLMCallConcurrentTransitionsAndReplacement(t *testing.T) {
	pub := &Publisher{}
	started := time.Date(2026, 12, 13, 5, 0, 0, 0, time.UTC)

	// Start call-A, then concurrently emit write/header/Stop on call-A while call-B replaces it.
	pub.PublishLLM(t.Context(), "project", "sess-race", api.LLMCallEvent{
		CallID:    "call-A",
		Status:    api.LLMCallStatusActive,
		StartedAt: &started,
	})

	var wg sync.WaitGroup
	wg.Add(3)
	go func() {
		defer wg.Done()
		pub.PublishLLM(t.Context(), "project", "sess-race", api.LLMCallEvent{
			CallID:    "call-A",
			Status:    api.LLMCallStatusActive,
			WaitPhase: api.LLMCallWaitPhaseAwaitingResponse,
			StartedAt: &started,
			Writes:    1,
		})
	}()
	go func() {
		defer wg.Done()
		pub.PublishLLM(t.Context(), "project", "sess-race", api.LLMCallEvent{
			CallID:        "call-A",
			Status:        api.LLMCallStatusError,
			TerminalCause: api.LLMCallTerminalCauseCanceled,
		})
	}()
	go func() {
		defer wg.Done()
		pub.PublishLLM(t.Context(), "project", "sess-race", api.LLMCallEvent{
			CallID:    "call-B",
			Status:    api.LLMCallStatusActive,
			WaitPhase: api.LLMCallWaitPhaseAwaitingResponse,
			StartedAt: &started,
			Writes:    1,
		})
	}()
	wg.Wait()

	// After concurrent Stop/replacement, call-A must never be active in the snapshot;
	// either call-B is active or snapshot is nil if call-B ran before call-A's replacement.
	if cur, _, _ := pub.SessionLLMCallSnapshot("sess-race"); cur != nil && cur.CallID == "call-A" {
		t.Fatalf("terminated/replaced call-A remained active in snapshot: %+v", cur)
	}
}

type recordingActivityObserver struct {
	events []api.ActivityEvent
}

func (r *recordingActivityObserver) ObserveActivity(ev api.ActivityEvent) {
	r.events = append(r.events, ev)
}

func TestActivitySnapshotRejectsReorderedActiveAndStaleProgress(t *testing.T) {
	obs := &recordingActivityObserver{}
	publisher := &Publisher{ActivityObserver: obs}
	started := time.Now().UTC()

	first := api.ActivityEvent{
		ActivityID: "lease-cred-1",
		SessionID:  "sess-1",
		Kind:       api.ActivityKindIndexingCredentials,
		Status:     api.ActivityStatusActive,
		StartedAt:  started,
		Role:       api.ActivityCallRoleCoordinator,
		Indexing: &api.CredentialIndexingProgress{
			RootID:                        "r1",
			RootLabel:                     "repo",
			DirectoriesVisited:            25,
			CredentialFilesRead:           2,
			StepSequence:                  2,
			CumulativeDirectoriesVisited:  80,
			CumulativeCredentialFilesRead: 4,
		},
	}
	publisher.PublishActivity(t.Context(), "project", "sess-1", first)

	// Stale earlier step_sequence must be rejected.
	staleStep := first
	staleStep.Indexing = &api.CredentialIndexingProgress{
		RootID:                        "r1",
		RootLabel:                     "repo",
		DirectoriesVisited:            10,
		CredentialFilesRead:           1,
		StepSequence:                  1,
		CumulativeDirectoriesVisited:  10,
		CumulativeCredentialFilesRead: 1,
	}
	publisher.PublishActivity(t.Context(), "project", "sess-1", staleStep)
	if len(obs.events) != 1 {
		t.Fatalf("stale step should not publish; got %d events", len(obs.events))
	}

	// Next step with lower reported cumulative count preserves monotonic high-water mark.
	nextStep := first
	nextStep.Indexing = &api.CredentialIndexingProgress{
		RootID:                        "r1",
		RootLabel:                     "repo",
		DirectoriesVisited:            3,
		CredentialFilesRead:           0,
		StepSequence:                  3,
		CumulativeDirectoriesVisited:  50,
		CumulativeCredentialFilesRead: 2,
	}
	publisher.PublishActivity(t.Context(), "project", "sess-1", nextStep)
	snap := publisher.SessionActivities("sess-1")
	if len(snap) != 1 || snap[0].Indexing == nil {
		t.Fatalf("expected 1 active indexing lease, got %+v", snap)
	}
	if snap[0].Indexing.CumulativeDirectoriesVisited != 80 || snap[0].Indexing.CumulativeCredentialFilesRead != 4 {
		t.Fatalf("cumulative counters regressed: %+v", snap[0].Indexing)
	}
	// Mutating snapshot must not mutate stored Indexing.
	snap[0].Indexing.DirectoriesVisited = 999
	if publisher.SessionActivities("sess-1")[0].Indexing.DirectoriesVisited != 3 {
		t.Fatal("snapshot mutation altered stored Indexing")
	}

	// Terminal done edge closes lease; subsequent reordered active edge must not resurrect it.
	done := first
	done.Status = api.ActivityStatusDone
	publisher.PublishActivity(t.Context(), "project", "sess-1", done)
	publisher.PublishActivity(t.Context(), "project", "sess-1", first)
	if got := publisher.SessionActivities("sess-1"); len(got) != 0 {
		t.Fatalf("reordered active edge resurrected closed lease: %+v", got)
	}
}

func TestActivitySnapshotClosedHistoryRolloverAndDuplicateTerminal(t *testing.T) {
	publisher := &Publisher{}
	started := time.Now().UTC()
	closeLease := func(id string) api.ActivityEvent {
		ev := api.ActivityEvent{
			ActivityID: id,
			SessionID:  "sess-roll",
			Kind:       api.ActivityKindPreparingContext,
			Status:     api.ActivityStatusActive,
			StartedAt:  started,
		}
		publisher.PublishActivity(t.Context(), "project", "sess-roll", ev)
		done := ev
		done.Status = api.ActivityStatusDone
		publisher.PublishActivity(t.Context(), "project", "sess-roll", done)
		return ev
	}

	var lease256 api.ActivityEvent
	for i := 1; i <= maxClosedIDsPerSession; i++ {
		ev := closeLease(fmt.Sprintf("lease-%d", i))
		if i == maxClosedIDsPerSession {
			lease256 = ev
		}
	}

	// Duplicate terminal at capacity must NOT empty closed history.
	dupDone := lease256
	dupDone.Status = api.ActivityStatusDone
	publisher.PublishActivity(t.Context(), "project", "sess-roll", dupDone)
	publisher.PublishActivity(t.Context(), "project", "sess-roll", lease256)
	if got := publisher.SessionActivities("sess-roll"); len(got) != 0 {
		t.Fatalf("duplicate terminal at capacity permitted resurrection of lease-256: %+v", got)
	}

	// Closing lease 257 evicts only the oldest (lease-1), keeping lease-256 protected.
	closeLease("lease-257")
	publisher.PublishActivity(t.Context(), "project", "sess-roll", lease256)
	if got := publisher.SessionActivities("sess-roll"); len(got) != 0 {
		t.Fatalf("rollover at 257 permitted resurrection of recently closed lease-256: %+v", got)
	}
}

// Every delivered edge carries the publisher's epoch and a sequence that grows
// in delivery order, across leases and sessions.
func TestActivityEdgesCarryPublisherOrder(t *testing.T) {
	obs := &recordingActivityObserver{}
	publisher := &Publisher{ActivityObserver: obs}
	for i, sid := range []string{"sess-a", "sess-b", "sess-a"} {
		publisher.PublishActivity(t.Context(), "project", sid, api.ActivityEvent{
			ActivityID: fmt.Sprintf("lease-%d", i), Kind: api.ActivityKindRunningTool,
			Status: api.ActivityStatusActive, Role: api.ActivityCallRoleCoordinator,
		})
	}
	if len(obs.events) != 3 {
		t.Fatalf("delivered %d edges, want 3", len(obs.events))
	}
	epoch := obs.events[0].Epoch
	for i, ev := range obs.events {
		if ev.Epoch == "" || ev.Epoch != epoch || ev.Seq != int64(i+1) {
			t.Fatalf("edge %d order = (%q, %d), want (%q, %d)", i, ev.Epoch, ev.Seq, epoch, i+1)
		}
	}
	snap := publisher.SessionActivities("sess-a")
	if len(snap) != 2 || snap[0].Seq != 1 || snap[1].Seq != 3 {
		t.Fatalf("snapshot must keep each lease's latest order: %+v", snap)
	}
	publisher.PublishLLM(t.Context(), "project", "sess-a", api.LLMCallEvent{CallID: "call-1", Status: api.LLMCallStatusActive})
	if call, seq, callEpoch := publisher.SessionLLMCallSnapshot("sess-a"); call == nil || callEpoch != epoch || seq != 4 || call.Seq != 4 {
		t.Fatalf("model calls must share the activity order: call=%+v seq=%d epoch=%q", call, seq, callEpoch)
	}
	restarted := &Publisher{ActivityObserver: obs}
	restarted.PublishActivity(t.Context(), "project", "sess-a", api.ActivityEvent{ActivityID: "lease-new", Status: api.ActivityStatusActive})
	if got := obs.events[len(obs.events)-1]; got.Epoch == epoch || got.Seq != 1 {
		t.Fatalf("a new publisher must start a new epoch: %+v", got)
	}
}

// Opening a lease for a newer foreground attempt closes the earlier attempt's
// foreground leases before the new edge, and their late updates are dropped.
// Leases without an attempt and secondary leases stay open.
func TestNewForegroundAttemptClosesSupersededLeases(t *testing.T) {
	obs := &recordingActivityObserver{}
	publisher := &Publisher{ActivityObserver: obs}
	lease := func(id, attempt string, role api.ActivityCallRole) api.ActivityEvent {
		return api.ActivityEvent{
			ActivityID: id, Kind: api.ActivityKindPreparingContext,
			Status: api.ActivityStatusActive, AttemptID: attempt, Role: role,
		}
	}
	old := lease("old-prep", "attempt-1", api.ActivityCallRoleCoordinator)
	for _, ev := range []api.ActivityEvent{
		old,
		lease("old-indexing", "attempt-1", api.ActivityCallRoleCoordinator),
		lease("wake", "", api.ActivityCallRoleCoordinator),
		lease("utility", "attempt-1", api.ActivityCallRoleUtility),
	} {
		publisher.PublishActivity(t.Context(), "project", "sess", ev)
	}
	before := len(obs.events)
	publisher.PublishActivity(t.Context(), "project", "sess", lease("new-prep", "attempt-2", api.ActivityCallRoleCoordinator))

	delivered := obs.events[before:]
	if len(delivered) != 3 {
		t.Fatalf("delivered %d edges, want two closures then the new lease: %+v", len(delivered), delivered)
	}
	for i, ev := range delivered[:2] {
		if ev.Status != api.ActivityStatusDone || ev.AttemptID != "attempt-1" {
			t.Fatalf("closure %d = %+v, want a done edge of attempt-1", i, ev)
		}
	}
	if last := delivered[2]; last.ActivityID != "new-prep" || last.Seq <= delivered[1].Seq {
		t.Fatalf("new lease must follow the closures: %+v", delivered)
	}
	open := map[string]bool{}
	for _, ev := range publisher.SessionActivities("sess") {
		open[ev.ActivityID] = true
	}
	if len(open) != 3 || !open["new-prep"] || !open["wake"] || !open["utility"] {
		t.Fatalf("open leases = %v, want new-prep, wake and utility", open)
	}

	before = len(obs.events)
	old.Stalled = true
	publisher.PublishActivity(t.Context(), "project", "sess", old)
	if len(obs.events) != before {
		t.Fatalf("late update of a superseded lease was delivered: %+v", obs.events[before:])
	}
}

// Closed-id memory is bounded across sessions for both streams, and a session
// with live state keeps its memory when the bound is reached.
func TestClosedIDMemoryIsBoundedAcrossSessions(t *testing.T) {
	publisher := &Publisher{}
	publisher.PublishLLM(t.Context(), "project", "sess-live", api.LLMCallEvent{CallID: "old", Status: api.LLMCallStatusActive})
	publisher.PublishLLM(t.Context(), "project", "sess-live", api.LLMCallEvent{CallID: "current", Status: api.LLMCallStatusActive})
	for i := range maxClosedIDSessions + 8 {
		sid := fmt.Sprintf("sess-%d", i)
		publisher.PublishLLM(t.Context(), "project", sid, api.LLMCallEvent{CallID: "call", Status: api.LLMCallStatusActive})
		publisher.PublishLLM(t.Context(), "project", sid, api.LLMCallEvent{CallID: "call", Status: api.LLMCallStatusOK})
		publisher.PublishActivity(t.Context(), "project", sid, api.ActivityEvent{ActivityID: "lease", Status: api.ActivityStatusDone})
	}
	if n := len(publisher.closedLLMCalls.sessions); n > maxClosedIDSessions {
		t.Fatalf("closed model calls span %d sessions, bound %d", n, maxClosedIDSessions)
	}
	if n := len(publisher.closedActivities.sessions); n > maxClosedIDSessions {
		t.Fatalf("closed activities span %d sessions, bound %d", n, maxClosedIDSessions)
	}
	publisher.PublishLLM(t.Context(), "project", "sess-live", api.LLMCallEvent{CallID: "old", Status: api.LLMCallStatusActive})
	if call, _, _ := publisher.SessionLLMCallSnapshot("sess-live"); call == nil || call.CallID != "current" {
		t.Fatalf("a live session lost its closed-call memory: %+v", call)
	}
}
