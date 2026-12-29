package cacherefresh

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func TestStartSchedulerDoesNotBlockTicksOnSlowRefreshAndDeduplicatesInFlightKey(t *testing.T) {
	start := time.Unix(1000, 0)
	clk := newManualClock(start)

	aStarted := make(chan struct{}, 4)
	releaseA := make(chan struct{})
	bDone := make(chan struct{}, 4)
	var aCalls, bCalls atomic.Int32

	hooks := Hooks{
		LeadTime:    10 * time.Second,
		HandoffTTL:  time.Minute,
		MaxSpendUSD: 1.0,
		Refresh: func(ctx context.Context, _ Lease, prefix CandidatePrefix) (RefreshCallResult, error) {
			switch prefix.SessionID {
			case "sess-a":
				aCalls.Add(1)
				select {
				case aStarted <- struct{}{}:
				default:
				}
				select {
				case <-releaseA:
				case <-ctx.Done():
					return RefreshCallResult{}, ctx.Err()
				}
				return RefreshCallResult{Success: true}, nil
			case "sess-b":
				bCalls.Add(1)
				select {
				case bDone <- struct{}{}:
				default:
				}
				return RefreshCallResult{Success: true}, nil
			default:
				return RefreshCallResult{Success: true}, nil
			}
		},
	}

	mgr := New(clk, hooks, &fakeLedgerTracker{})
	defer mgr.Stop()

	prefA := CandidatePrefix{
		SessionID:  "sess-a",
		AgentID:    "agent-a",
		Scope:      baseScope(),
		HistoryTTL: time.Minute,
	}
	prefB := CandidatePrefix{
		SessionID:  "sess-b",
		AgentID:    "agent-b",
		Scope:      baseScope(),
		HistoryTTL: 2 * time.Minute,
	}
	mgr.RecordCandidate(prefA)
	mgr.Park("sess-a", "agent-a", Lease{SessionID: "sess-a", AgentID: "agent-a"})
	mgr.RecordCandidate(prefB)
	mgr.Park("sess-b", "agent-b", Lease{SessionID: "sess-b", AgentID: "agent-b"})

	tickCh := make(chan time.Time, 4)
	done := mgr.StartScheduler(t.Context(), tickCh)

	// Advance so only A is due, then tick.
	clk.Advance(55 * time.Second)
	tickCh <- clk.Now()

	select {
	case <-aStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for agent A refresh to start")
	}

	// While A is still blocked, advance so B is also due, and fire another tick.
	clk.Advance(65 * time.Second)
	tickCh <- clk.Now()

	select {
	case <-bDone:
	case <-time.After(2 * time.Second):
		close(releaseA)
		t.Fatal("slow refresh for agent A blocked subsequent tick for agent B")
	}

	// Agent A must not have been dispatched a second time while still in flight.
	if got := aCalls.Load(); got != 1 {
		close(releaseA)
		t.Fatalf("agent A concurrent refresh calls = %d, want 1", got)
	}
	if got := bCalls.Load(); got != 1 {
		close(releaseA)
		t.Fatalf("agent B refresh calls = %d, want 1", got)
	}

	close(releaseA)
	mgr.Stop()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("scheduler did not exit after Stop")
	}
}
