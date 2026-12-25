//go:build integration

package session_test

import (
	"context"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/settings"
)

// A save that asked while a wake was pending hears of the end of the round,
// whether the wake led to a turn or was dropped.
func TestEndOfARoundIsReportedOnceNothingIsLeftOfIt(t *testing.T) {
	limits := settings.DefaultSessionLimits()
	limits.MaxCoordinatorLoopCycles = 1
	fix := setupLoopFixture(t, limits)
	var mu sync.Mutex
	var complete []bool
	fix.mgr.Admission.SetPromotion(func(ctx context.Context, _ string) {
		roundComplete := fix.mgr.Admission.RoundComplete(ctx, fix.sess.ID)
		mu.Lock()
		defer mu.Unlock()
		complete = append(complete, roundComplete)
	})
	wake := func(leg string) {
		fix.mgr.Coordinator.Runtime.CoordinatorLoop().Nudges.Nudge(t.Context(), fix.sess.ID, anchor.LegFinished, anchor.LegFinished, leg, anchor.Envelope{})
		fix.mgr.Coordinator.WaitForTurns(t.Context())
	}
	for _, tc := range []struct {
		name  string
		turns bool
	}{{"a turn answers the wake", true}, {"the wake is dropped", false}} {
		t.Run(tc.name, func(t *testing.T) {
			mu.Lock()
			complete = nil
			mu.Unlock()
			before := len(fix.rec.AllRequests())
			wake(tc.name)
			if ran := len(fix.rec.AllRequests()) > before; ran != tc.turns {
				t.Fatalf("a turn ran = %v want %v", ran, tc.turns)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(complete) == 0 || !complete[len(complete)-1] {
				t.Fatalf("reports with the round complete = %v, want one at its end", complete)
			}
		})
	}
}
