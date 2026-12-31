package cacherefresh

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
)

func TestStartSchedulerDoesNotBlockTicksOnSlowRefreshAndDeduplicatesInFlightKey(t *testing.T) {
	t0 := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	clk := newManualClock(t0)

	aStarted := make(chan struct{}, 4)
	releaseA := make(chan struct{})
	bDone := make(chan struct{}, 4)
	var aCalls, bCalls atomic.Int32

	ledger := &fakeLedgerTracker{}
	hooks := completeHooks(ledger, func(ctx context.Context, req modelcall.CompletionRequest) DispatchResult {
		switch req.Debug.SessionID {
		case "sess-a":
			aCalls.Add(1)
			select {
			case aStarted <- struct{}{}:
			default:
			}
			<-releaseA
			if ctx.Err() != nil {
				return DispatchResult{Err: ctx.Err()}
			}
			return DispatchResult{
				Accepted: true,
				Usage:    modelcall.TokenUsage{Present: true, PromptTokens: 10100, CacheReadInputTokens: 10000},
			}
		case "sess-b":
			bCalls.Add(1)
			select {
			case bDone <- struct{}{}:
			default:
			}
			return DispatchResult{
				Accepted: true,
				Usage:    modelcall.TokenUsage{Present: true, PromptTokens: 10100, CacheReadInputTokens: 10000},
			}
		default:
			return DispatchResult{Accepted: true}
		}
	})

	mgr := NewManager(clk, hooks)
	defer mgr.Stop()

	candA := baseCandidate(t0)
	candA.SessionID = "sess-a"
	candA.AgentID = "agent-a"
	candA.HistoryTTL = 5 * time.Minute
	if !mgr.RecordForegroundSuccess(candA) {
		t.Fatal("expected foreground handoff A accepted")
	}
	if !mgr.TransferToPark(Lease{SessionID: "sess-a", AgentID: "agent-a", LeaseID: "L-a", Triggers: []WaitTriggerKind{TriggerLocalProcess}}) {
		t.Fatal("expected park transfer A")
	}

	candB := baseCandidate(t0)
	candB.SessionID = "sess-b"
	candB.AgentID = "agent-b"
	candB.HistoryTTL = 6 * time.Minute
	if !mgr.RecordForegroundSuccess(candB) {
		t.Fatal("expected foreground handoff B accepted")
	}
	if !mgr.TransferToPark(Lease{SessionID: "sess-b", AgentID: "agent-b", LeaseID: "L-b", Triggers: []WaitTriggerKind{TriggerLocalProcess}}) {
		t.Fatal("expected park transfer B")
	}

	tickCh := make(chan time.Time, 4)
	done := mgr.StartScheduler(t.Context(), tickCh)

	// Advance so only A is due, then tick.
	clk.Advance(4*time.Minute + 35*time.Second)
	tickCh <- clk.Now()

	select {
	case <-aStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for agent A refresh to start")
	}

	// While A is still blocked, advance so B is also due, and fire another tick.
	clk.Advance(1 * time.Minute)
	tickCh <- clk.Now()

	select {
	case <-bDone:
	case <-time.After(2 * time.Second):
		close(releaseA)
		t.Fatal("slow refresh for agent A blocked subsequent tick for agent B")
	}

	if got := aCalls.Load(); got != 1 {
		close(releaseA)
		t.Fatalf("agent A concurrent refresh calls = %d, want 1", got)
	}
	if got := bCalls.Load(); got != 1 {
		close(releaseA)
		t.Fatalf("agent B refresh calls = %d, want 1", got)
	}

	// Keep A blocked across Stop to prove the scheduler waits for in-flight workers.
	mgr.Stop()
	select {
	case <-done:
		close(releaseA)
		t.Fatal("scheduler exited before in-flight refresh A completed")
	case <-time.After(50 * time.Millisecond):
	}

	close(releaseA)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("scheduler did not exit after in-flight refresh finished")
	}
}
