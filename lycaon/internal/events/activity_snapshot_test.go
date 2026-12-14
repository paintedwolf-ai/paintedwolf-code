package events

import (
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
	seqBefore := pub.llmCallSeq.Load()
	pub.PublishLLM(t.Context(), "project", "sess-1", api.LLMCallEvent{
		CallID:    "call-2",
		Status:    api.LLMCallStatusActive,
		WaitPhase: api.LLMCallWaitPhaseAwaitingResponse,
		Writes:    1,
	})
	if cur, _, _ := pub.SessionLLMCallSnapshot("sess-1"); cur != nil {
		t.Fatalf("late active callback resurrected terminated call-2: %+v", cur)
	}
	if pub.llmCallSeq.Load() != seqBefore {
		t.Fatalf("late active callback for terminated call advanced seq from %d to %d", seqBefore, pub.llmCallSeq.Load())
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
