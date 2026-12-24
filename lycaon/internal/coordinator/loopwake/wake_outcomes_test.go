//go:build !race

package loopwake_test

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// wokenHost is a host whose every answer comes from the store. It stores a
// receipt for each turn before the turn begins.
type wokenHost struct {
	f       *endingFixture
	receipt string
	turns   int
}

func (h *wokenHost) ActiveBySession(ctx context.Context, _ string) (*api.WorkflowRun, error) {
	return &api.WorkflowRun{ID: "run", Revision: 1, CurrentPhase: "work", Status: api.WorkflowRunStatusRunning}, h.f.ask(ctx)
}

func (h *wokenHost) GetScaffoldVars(ctx context.Context, _ string) (map[string]any, error) {
	return map[string]any{}, h.f.ask(ctx)
}

func (h *wokenHost) HumanApprovalAwaiting(ctx context.Context, _ string) (bool, error) {
	return false, h.f.ask(ctx)
}

func (h *wokenHost) HostObligationHeld(ctx context.Context, _ string) (bool, error) {
	return false, h.f.ask(ctx)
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
		h.receipt = "receipt"
	}
	if err := h.f.ask(ctx); err != nil {
		return loopwake.UnbegunTurn(h.receipt, err)
	}
	h.receipt = ""
	h.turns++
	actionoutcome.BeginTurn(ctx, h.f.loop.Outcomes.For(endingSession).Turns, endingSession, fmt.Sprintf("turn-%d", h.turns))
	return nil
}

func (h *wokenHost) blocked(ctx context.Context, _ string) (bool, error) { return false, h.f.ask(ctx) }

func newWokenHost(t *testing.T) *wokenHost {
	t.Helper()
	h := &wokenHost{f: newEndingFixture(t, false)}
	h.f.finished = true
	h.f.host = func(deps *loopwake.LoopDeps) {
		deps.WorkflowSource = &loopwake.WorkflowDomains{Runs: h, Approvals: h, Obligations: h}
		deps.WorkflowObligationsOpen = h.blocked
		deps.HostTurnBlockedStatus = h.blocked
		deps.HostTurnBlocked = func(ctx context.Context, sessionID string) bool {
			blocked, err := h.blocked(ctx, sessionID)
			return blocked || err != nil
		}
		deps.HostWakeActionable = func(ctx context.Context, _ loopwake.HostWakeActionableInput) api.WakeReason {
			if h.f.ask(ctx) != nil {
				return api.WakeReasonLookupFailed
			}
			return ""
		}
		deps.RunPrompt = func(ctx context.Context, wake loopwake.HostWakeActionableInput) (*promptresult.Result, error) {
			return &promptresult.Result{}, h.run(ctx, wake.ReceiptID)
		}
	}
	h.f.start()
	return h
}

// wakeSources is everything that asks a session for a turn: each anchor that
// can be nudged, and a watch, which brings its own request.
func wakeSources(t *testing.T) map[string]func(*testing.T, *wokenHost) {
	t.Helper()
	catalog, err := anchorcatalog.Load(filepath.Join(configlayout.FindModuleRoot(), "config", "packs", "painted-wolf", "platform", "host", "anchors", "catalog.yaml"))
	testutil.FailErr(t, "load the anchors", err)
	sources := map[string]func(*testing.T, *wokenHost){
		"a watch": func(t *testing.T, h *wokenHost) {
			ask := func() error {
				return h.f.loop.Nudges.RunWatchWake(t.Context(), endingSession, "watch", func(ctx context.Context) error { return h.run(ctx, "") })
			}
			// A watch asks again itself until its request is stored.
			if ask() != nil && h.receipt == "" {
				testutil.FailErr(t, "run the watch again", ask())
			}
		},
	}
	for name := range catalog.IDs {
		id := anchor.ID(name)
		sources[name] = func(t *testing.T, h *wokenHost) {
			h.f.loop.Nudges.Nudge(t.Context(), endingSession, id, id, "subject", anchor.Envelope{})
		}
		if id == anchor.WorkerTaskFinished {
			sources[name] = func(t *testing.T, h *wokenHost) {
				h.f.loop.Nudges.NudgeAfterWorkerJobTerminal(t.Context(), endingSession, "job-1", id, id, "", anchor.Envelope{WorkerAttempt: 1})
			}
		}
	}
	return sources
}

// A wake ends only with its turn, whichever step of the store fails on the way.
func TestAWakeHasItsTurnWhicheverStepFails(t *testing.T) {
	sources := wakeSources(t)
	for _, name := range slices.Sorted(maps.Keys(sources)) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for nth := 0; ; nth++ {
				h := newWokenHost(t)
				h.f.faults.ArmAny(nth)
				sources[name](t, h)
				h.f.join()
				failed := h.f.faults.Fired()
				h.f.faults.Disarm()
				for range 4 {
					h.f.pass()
				}
				if h.turns != 1 {
					t.Errorf("with step %d failing the wake had %d turns", nth, h.turns)
				}
				if nth > 0 && !failed {
					if nth == 1 {
						t.Fatal("the wake asked nothing of the store")
					}
					return
				}
			}
		})
	}
}
