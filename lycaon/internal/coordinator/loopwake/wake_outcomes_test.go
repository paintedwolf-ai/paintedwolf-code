//go:build !race

package loopwake_test

import (
	"context"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/db"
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

func (h *wokenHost) blocked(ctx context.Context, _ string) (bool, error) {
	return false, h.read(ctx, "whether the chat is blocked")
}

func newWokenHost(t *testing.T) *wokenHost {
	t.Helper()
	h := &wokenHost{f: newEndingFixture(t, false), asked: map[string]bool{}}
	h.f.finished = true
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
				h.f.owed = append(h.f.owed, loopwake.OwedResult{Wake: id, Subject: "job-1", Env: anchor.Envelope{WorkerAttempt: 1}, EndsWait: true, StartsTurn: true})
				h.f.loop.Owed.Ask(t.Context(), endingSession)
			}
		}
	}
	return sources
}

// A wake ends only with its turn, whichever step of the store fails on the way.
func TestAWakeHasItsTurnWhicheverStepFails(t *testing.T) {
	t.Parallel()
	sources := wakeSources(t)
	for _, name := range slices.Sorted(maps.Keys(sources)) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			eachStepFails(t, func(t *testing.T, nth int) bool {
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
					t.Errorf("the wake had %d turns", h.turns)
				}
				return failed
			})
		})
	}
}

// Whichever fact about a session is damaged, a wake that does not need it has
// its turn. Of any other the person hears once: it does not keep the session
// busy, and has its turn after the repair.
func TestAWakeOutlastsWhateverIsDamaged(t *testing.T) {
	sources := wakeSources(t)
	delete(sources, "a watch")
	for _, name := range slices.Sorted(maps.Keys(sources)) {
		t.Run(name, func(t *testing.T) {
			healthy := newWokenHost(t)
			sources[name](t, healthy)
			healthy.f.join()
			healthy.f.pass()
			if len(healthy.asked) == 0 {
				t.Fatalf("%s asked the host nothing", name)
			}
			for _, fact := range slices.Sorted(maps.Keys(healthy.asked)) {
				t.Run(fact, func(t *testing.T) {
					h := newWokenHost(t)
					h.damaged = fact
					sources[name](t, h)
					h.f.join()
					for range 3 {
						h.f.pass()
					}
					if h.turns+h.reported != 1 || h.f.loop.Nudges.HasPendingLoopWakes(endingSession) {
						t.Fatalf("turns=%d reported=%d busy=%t", h.turns, h.reported, h.f.loop.Nudges.HasPendingLoopWakes(endingSession))
					}
					reported := h.reported
					h.damaged = ""
					for range 4 {
						h.f.pass()
					}
					if h.turns != 1 || h.reported != reported {
						t.Fatalf("after the repair turns=%d reported=%d", h.turns, h.reported)
					}
				})
			}
		})
	}
}
