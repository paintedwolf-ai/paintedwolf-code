package loopwake_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// takeUp starts an engine that takes up the stored waits. One that cannot read
// them does not serve, and is started again.
func (f *endingFixture) takeUp() {
	f.t.Helper()
	for range 3 {
		if f.stop != nil {
			// Nothing of an engine outlives it, so what it started ends first.
			f.join()
			f.stop()
			f.join()
		}
		ctx, stop := context.WithCancel(f.t.Context())
		f.stop = stop
		f.visible.Store(0)
		f.start()
		f.loop.Subscriptions.SetLostProgramResult(func(ctx context.Context, _, _ string, _ json.RawMessage) (tools.ProgramReceipt, error) {
			return tools.ProgramReceipt{State: api.CommandProgramStateCompleted, Result: endingResult}, f.ask(ctx)
		})
		if f.probed {
			f.loop.Subscriptions.SetClock(hurriedClock{commandprogram.SystemClock()})
		}
		if loopwake.RecoverWaitLeases(ctx, f.loop.Subscriptions, f.waits) == nil {
			return
		}
	}
	f.t.Fatal("the engine does not take up its waits")
}

// hurriedClock repeats a probe at once.
type hurriedClock struct{ commandprogram.Clock }

func (c hurriedClock) AfterFunc(_ time.Duration, f func()) func() bool {
	return c.Clock.AfterFunc(time.Millisecond, f)
}

// wokenHost is a host whose every answer comes from the store. It stores a
// receipt for each turn before the turn begins.
type wokenHost struct {
	f       *endingFixture
	receipt string
	turns   int
	// asked is each fact the host was asked for, damaged the one that only a
	// repair can make readable, and reported how often the person heard of it.
	mu       sync.Mutex
	asked    map[string]bool
	damaged  string
	reported int
}

func (h *wokenHost) read(ctx context.Context, fact string) error {
	h.mu.Lock()
	h.asked[fact] = true
	h.mu.Unlock()
	if h.damaged == fact {
		return fmt.Errorf("read %s: %w", fact, db.ErrDamaged)
	}
	return h.f.ask(ctx)
}

func (h *wokenHost) ActiveBySession(ctx context.Context, _ string) (*api.WorkflowRun, error) {
	return &api.WorkflowRun{ID: "run", Revision: 1, CurrentPhase: "work", Status: api.WorkflowRunStatusRunning}, h.read(ctx, "the run")
}

func (h *wokenHost) GetScaffoldVars(ctx context.Context, _ string) (map[string]any, error) {
	return map[string]any{}, h.read(ctx, "its variables")
}

func (h *wokenHost) HumanApprovalAwaiting(ctx context.Context, _ string) (bool, error) {
	return false, h.read(ctx, "the approval")
}

func (h *wokenHost) HostObligationHeld(ctx context.Context, _ string) (bool, error) {
	return false, h.read(ctx, "the obligation")
}

func (h *wokenHost) HostObligationHoldKinds(context.Context, string) []string { return nil }

// run stores the receipt of a turn, unless it is stored, and begins the turn.
func (h *wokenHost) run(ctx context.Context, receiptID string) error {
	if receiptID != h.receipt {
		h.f.t.Errorf("receipt %q was asked for, not %q", receiptID, h.receipt)
	}
	if h.receipt == "" {
		if err := h.f.ask(ctx); err != nil {
			return loopwake.UnbegunTurn("", err)
		}
		h.receipt, h.f.owed = "receipt", nil
	}
	if err := h.f.ask(ctx); err != nil {
		return loopwake.UnbegunTurn(h.receipt, err)
	}
	h.receipt = ""
	h.turns++
	actionoutcome.BeginTurn(ctx, h.f.loop.Outcomes.For(endingSession).Turns, endingSession, fmt.Sprintf("turn-%d", h.turns))
	return nil
}

func (h *wokenHost) blocked(ctx context.Context, _ string) (bool, error) {
	return false, h.read(ctx, "whether the chat is blocked")
}

func newWokenHost(t *testing.T) *wokenHost {
	t.Helper()
	h := &wokenHost{f: newEndingFixture(t, false), asked: map[string]bool{}}
	h.f.host = func(deps *loopwake.LoopDeps) {
		deps.WorkflowSource = &loopwake.WorkflowDomains{Runs: h, Approvals: h, Obligations: h}
		deps.WorkflowObligationsOpen = h.blocked
		deps.HostTurnBlockedStatus = h.blocked
		deps.HostTurnBlocked = func(ctx context.Context, sessionID string) bool {
			blocked, err := h.blocked(ctx, sessionID)
			return blocked || err != nil
		}
		deps.HostWakeActionable = func(ctx context.Context, _ loopwake.HostWakeActionableInput) (api.WakeReason, error) {
			if err := h.read(ctx, "whether there is work"); err != nil {
				return api.WakeReasonLookupFailed, err
			}
			return "", nil
		}
		deps.OnStateNeedsRepair = func(context.Context, string, error) { h.reported++ }
		deps.RunPrompt = func(ctx context.Context, wake loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
			return &promptresult.Result{}, h.run(ctx, wake.ReceiptID)
		}
	}
	h.f.start()
	return h
}
