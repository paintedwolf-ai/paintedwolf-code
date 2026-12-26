package loopwake

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func (h *wholeSetHarness) pass() {
	h.loop.Subscriptions.AskAgain(h.t.Context())
	h.loop.Turns.WaitForAsyncTurns(h.t.Context())
}

func (h *wholeSetHarness) reports() *atomic.Int32 {
	var reported atomic.Int32
	h.deps.OnStateNeedsRepair = func(context.Context, string, error) { reported.Add(1) }
	h.loop.SetDeps(h.deps)
	return &reported
}

func (h *wholeSetHarness) nudgeBoth() []*actionoutcome.Ticket {
	tickets := []*actionoutcome.Ticket{
		h.loop.Nudges.Nudge(h.t.Context(), h.sessionID, anchor.LoopWake, anchor.LoopWake, "", anchor.Envelope{}),
		h.loop.Nudges.Nudge(h.t.Context(), h.sessionID, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{}),
	}
	h.loop.Turns.WaitForAsyncTurns(h.t.Context())
	return tickets
}

func (h *wholeSetHarness) readable() workeroutcomes.ParentReading {
	return workeroutcomes.ParentReading{ProjectID: h.projectID, CoordinatorSessionID: h.sessionID, Known: true, Generation: 2}
}

// However long the store does not answer, each wake arrives once when it does, and nobody is told of a failure.
func TestWakesOutlastAStoreThatDoesNotAnswer(t *testing.T) {
	for _, atTheTurn := range []bool{false, true} {
		t.Run(fmt.Sprintf("fails at the turn=%t", atTheTurn), func(t *testing.T) {
			h := newWholeSetHarness(t, "unanswered")
			reported := h.reports()
			var answers atomic.Bool
			h.onRead = func(int) {
				if answers.Load() || atTheTurn && !h.loop.Turns.Active(h.sessionID) {
					h.setReading(h.readable(), nil)
					return
				}
				h.setReading(workeroutcomes.ParentReading{}, errors.New("the store does not answer"))
			}
			h.nudgeBoth()
			for range 20 {
				h.pass()
				if h.promptCount.Load() != 0 || reported.Load() != 0 || !h.loop.Nudges.HasPendingLoopWakes(h.sessionID) {
					t.Fatalf("prompts=%d reported=%d pending=%t", h.promptCount.Load(), reported.Load(), h.loop.Nudges.HasPendingLoopWakes(h.sessionID))
				}
			}
			answers.Store(true)
			h.pass()
			h.pass()
			if h.promptCount.Load() != 2 || reported.Load() != 0 || h.loop.Nudges.HasPendingLoopWakes(h.sessionID) {
				t.Fatalf("prompts=%d reported=%d pending=%t", h.promptCount.Load(), reported.Load(), h.loop.Nudges.HasPendingLoopWakes(h.sessionID))
			}
		})
	}
}

// State that only a repair can make readable is reported once and does not keep the session busy. Its
// wakes arrive after the repair.
func TestStateThatNeedsRepairIsReportedOnceAndKeepsItsWakes(t *testing.T) {
	var number int
	for name, cause := range map[string]error{
		"undecodable value":    fmt.Errorf("read the wait: %w", json.Unmarshal([]byte(`"x"`), &number)),
		"damaged value":        fmt.Errorf("read the job: %w", db.ErrDamaged),
		"unrecovered worker":   &workeroutcomes.ReadUnknownError{Kind: workeroutcomes.ReadUnknownRecoveryRequired},
		"no worker state":      &workeroutcomes.ReadUnknownError{Kind: workeroutcomes.ReadUnknownMissingDependencies},
		"damage behind a read": &workeroutcomes.ReadUnknownError{Kind: workeroutcomes.ReadUnknownReadFailed, Err: db.ErrDamaged},
	} {
		t.Run(name, func(t *testing.T) {
			h := newWholeSetHarness(t, "damaged")
			reported := h.reports()
			h.setReading(workeroutcomes.ParentReading{}, cause)
			h.nudgeBoth()
			for range 3 {
				h.pass()
			}
			if h.promptCount.Load() != 0 || reported.Load() != 1 || h.loop.Nudges.HasPendingLoopWakes(h.sessionID) {
				t.Fatalf("prompts=%d reported=%d pending=%t", h.promptCount.Load(), reported.Load(), h.loop.Nudges.HasPendingLoopWakes(h.sessionID))
			}
			if got := h.loop.Waits.OnTurnComplete(t.Context(), h.sessionID, HostTurnFacts()); got != UserTurnReadFailed {
				t.Fatalf("a turn beside damaged state ended as %v", got)
			}
			h.setReading(h.readable(), nil)
			h.pass()
			h.pass()
			if h.promptCount.Load() != 2 || reported.Load() != 1 {
				t.Fatalf("after the repair prompts=%d reported=%d", h.promptCount.Load(), reported.Load())
			}
		})
	}
}

// A wake of a closed session is dropped with the session's reason, at whatever point its read is.
func TestAClosedSessionTakesBackItsUnreadWakes(t *testing.T) {
	for _, reason := range []api.WakeReason{api.WakeReasonRewound, api.WakeReasonPromptInterrupted} {
		for _, during := range []string{"first read", "hold", "pass"} {
			t.Run(string(reason)+"/"+during, func(t *testing.T) {
				h := newWholeSetHarness(t, "closed")
				reported := h.reports()
				h.setReading(workeroutcomes.ParentReading{}, errors.New("the store does not answer"))
				closeOn := map[string]int{"first read": 1, "pass": 2}[during]
				h.onRead = func(attempt int) {
					if attempt == closeOn {
						h.loop.Nudges.ClearPending(h.sessionID, reason)
					}
				}
				ticket := h.loop.Nudges.Nudge(t.Context(), h.sessionID, anchor.LoopWake, anchor.LoopWake, "", anchor.Envelope{})
				if during == "hold" {
					h.loop.Nudges.ClearPending(h.sessionID, reason)
				}
				h.pass()
				result, err := ticket.Await(t.Context())
				testutil.FailErr(t, "await the wake", err)
				if result.State != api.WakeStateDropped || result.Reason != reason || h.loop.Nudges.HasPendingLoopWakes(h.sessionID) {
					t.Fatalf("the wake ended as %+v", result)
				}
				h.onRead = nil
				h.setReading(h.readable(), nil)
				h.pass()
				if h.promptCount.Load() != 0 || reported.Load() != 0 {
					t.Fatalf("prompts=%d reported=%d", h.promptCount.Load(), reported.Load())
				}
				h.loop.Nudges.Nudge(t.Context(), h.sessionID, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})
				h.loop.Turns.WaitForAsyncTurns(t.Context())
				if h.promptCount.Load() != 1 {
					t.Fatalf("the next wake gave %d prompts", h.promptCount.Load())
				}
			})
		}
	}
}

// A wake that waits for a worker is not lost to an unreadable one, and goes on with it.
func TestAnUnreadWakeLeavesADeferredOne(t *testing.T) {
	h := newWholeSetHarness(t, "deferred")
	h.setReading(runningWorkerReading(h.projectID, h.sessionID, false, false), nil)
	h.loop.Nudges.Nudge(t.Context(), h.sessionID, anchor.LoopWake, anchor.LoopWake, "", anchor.Envelope{})
	h.setReading(workeroutcomes.ParentReading{}, errors.New("the store does not answer"))
	h.loop.Nudges.Nudge(t.Context(), h.sessionID, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})
	h.pass()
	if h.promptCount.Load() != 0 || !h.loop.Nudges.sessionPendingQueue(h.sessionID).hasDeferred() {
		t.Fatalf("prompts=%d", h.promptCount.Load())
	}
	h.setReading(h.readable(), nil)
	h.pass()
	h.pass()
	if h.promptCount.Load() != 2 || h.loop.Nudges.HasPendingLoopWakes(h.sessionID) {
		t.Fatalf("prompts=%d", h.promptCount.Load())
	}
}

// A settlement that could not be read is checked again without a prompt, once.
func TestAnUnreadSettlementIsCheckedAgainOnce(t *testing.T) {
	h := newWholeSetHarness(t, "settlement")
	var checks atomic.Int32
	h.deps.OnLoopQuiescent = func(context.Context, string) { checks.Add(1) }
	h.loop.SetDeps(h.deps)
	h.setReading(workeroutcomes.ParentReading{}, errors.New("the store does not answer"))
	if got := h.loop.Nudges.RetrySettlementCheck(h.sessionID, errors.New("the store does not answer")); got != UserTurnSettleOnQuiescence {
		t.Fatalf("the settlement went on as %v", got)
	}
	if h.loop.Nudges.takeSettlementCheck(h.sessionID) {
		t.Fatal("the settlement was checked before the store was asked again")
	}
	h.pass()
	h.pass()
	if checks.Load() != 1 || h.promptCount.Load() != 0 || h.loop.Nudges.HasPendingLoopWakes(h.sessionID) {
		t.Fatalf("checks=%d prompts=%d", checks.Load(), h.promptCount.Load())
	}
}

// While a pass reads, the session stays busy, a wake that arrives is kept, and a session that closes takes
// back everything that is held.
func TestAPassThatStillReadsLosesNothing(t *testing.T) {
	for _, closes := range []bool{false, true} {
		t.Run(fmt.Sprintf("the session closes=%t", closes), func(t *testing.T) {
			h := newWholeSetHarness(t, "reading")
			h.setReading(workeroutcomes.ParentReading{}, errors.New("the store does not answer"))
			held := h.loop.Nudges.Nudge(t.Context(), h.sessionID, anchor.LoopWake, anchor.LoopWake, "", anchor.Envelope{})
			h.loop.Nudges.RetrySettlementCheck(h.sessionID, errors.New("the store does not answer"))

			reads, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			h.mu.Lock()
			h.onRead = func(int) {
				once.Do(func() {
					close(reads)
					select {
					case <-release:
					case <-t.Context().Done():
					}
				})
			}
			h.mu.Unlock()
			passed := make(chan struct{})
			go func() {
				defer close(passed)
				h.loop.Subscriptions.AskAgain(t.Context())
			}()
			testutil.AwaitClosed(t, "the pass reads", reads)
			h.mu.Lock()
			h.onRead = nil
			h.mu.Unlock()
			arrived := h.loop.Nudges.Nudge(t.Context(), h.sessionID, anchor.PhaseAdvanced, anchor.PhaseAdvanced, "", anchor.Envelope{})
			if !h.loop.Nudges.HasPendingLoopWakes(h.sessionID) || h.loop.Nudges.takeSettlementCheck(h.sessionID) {
				t.Fatal("the session was settled while the pass still read")
			}
			if closes {
				h.loop.Nudges.ClearPending(h.sessionID, api.WakeReasonRewound)
			}
			h.setReading(h.readable(), nil)
			close(release)
			testutil.AwaitClosed(t, "the pass ends", passed)
			h.pass()
			h.pass()

			want := int32(2)
			if closes {
				want = 0
				for _, ticket := range []*actionoutcome.Ticket{held, arrived} {
					result, err := ticket.Await(t.Context())
					testutil.FailErr(t, "await the wake", err)
					if result.State != api.WakeStateDropped || result.Reason != api.WakeReasonRewound {
						t.Errorf("a wake of the closed session ended as %+v", result)
					}
				}
			}
			if h.promptCount.Load() != want || h.loop.Nudges.HasPendingLoopWakes(h.sessionID) || h.loop.Nudges.takeSettlementCheck(h.sessionID) {
				t.Fatalf("prompts=%d, want %d", h.promptCount.Load(), want)
			}
		})
	}
}
