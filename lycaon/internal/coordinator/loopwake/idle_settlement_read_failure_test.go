package loopwake

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testutil"
)

// An idle settlement whose version check cannot read state, before or after the
// sleep registers, goes to bounded read recovery instead of being treated as a
// version change, and leaves no idle sleep behind.
func TestIdleSettlementReadFailureTakesReadRecovery(t *testing.T) {
	for _, phase := range []string{"before_tx_verify", "after_register"} {
		t.Run(phase, func(t *testing.T) {
			h := newWholeSetHarness(t, "sess-idle-unreadable-"+phase)
			h.loop.Nudges.retryBaseDelay = time.Hour
			h.setReading(workeroutcomes.ParentReading{Known: true, Generation: 0}, nil)
			_, err := h.db.ExecContext(t.Context(),
				`INSERT INTO session_progress(session_id, workflow_run_id, updated_at, document_version, next_item_seq)
				 VALUES(?, 'run-1', '2026-12-12T20:48:00Z', 1, 1)`, h.sessionID)
			testutil.FailErr(t, "seed session_progress", err)

			var fired atomic.Bool
			h.loop.Waits.idleArmHook = func(p string) {
				if p != phase || !fired.CompareAndSwap(false, true) {
					return
				}
				if _, execErr := h.db.ExecContext(t.Context(), `ALTER TABLE session_progress RENAME TO session_progress_unreadable`); execErr != nil {
					t.Errorf("make progress unreadable: %v", execErr)
				}
			}

			cont := h.loop.Waits.OnTurnComplete(t.Context(), h.sessionID, TurnSettlementFacts{
				Origin:             TurnOriginHost,
				TurnID:             "turn-unreadable",
				RunID:              "run-1",
				ProgressSessionID:  h.sessionID,
				ProgressVersion:    1,
				HasProgressVersion: true,
			})
			if cont != UserTurnSettleOnQuiescence || !h.loop.Nudges.readRetryArmed(h.sessionID) {
				t.Fatalf("continuation = %v, read retry armed = %v; want bounded read recovery", cont, h.loop.Nudges.readRetryArmed(h.sessionID))
			}
			if h.loop.Waits.IsSleeping(h.sessionID) {
				rec, _ := h.loop.Waits.ActiveSleepRecord(h.sessionID)
				t.Fatalf("unreadable idle settlement left a sleep: %+v", rec)
			}
		})
	}
}

func TestIdleSettlementSurvivesDrainWithoutSuccessor(t *testing.T) {
	h := newWholeSetHarness(t, "idle-drain")
	facts := TurnSettlementFacts{Origin: TurnOriginHost}
	h.loop.Waits.idleArmHook = func(phase string) {
		if phase == "after_register" {
			h.loop.Nudges.pendingDrain.Store(h.sessionID, struct{}{})
		}
	}
	got := h.loop.Waits.OnTurnComplete(t.Context(), h.sessionID, facts)
	if got != UserTurnSettleOnQuiescence || h.loop.Waits.IsSleeping(h.sessionID) {
		t.Fatalf("overlapping drain left continuation %v, sleeping %t", got, h.loop.Waits.IsSleeping(h.sessionID))
	}

	h.loop.Waits.idleArmHook = nil
	h.loop.Nudges.pendingDrain.Delete(h.sessionID)
	got = h.loop.Waits.OnTurnComplete(t.Context(), h.sessionID, facts)
	if got != UserTurnSettled || !h.loop.Waits.IsSleeping(h.sessionID) || h.promptCount.Load() != 0 {
		t.Fatalf("empty drain left continuation %v, sleeping %t, prompts %d", got, h.loop.Waits.IsSleeping(h.sessionID), h.promptCount.Load())
	}
}
