package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/shellcontract"
)

// The shell shutdown budget includes every graceful phase before forced termination.
func TestShellShutdownBudgetMatchesTheDrainPhases(t *testing.T) {
	t.Parallel()
	if got := time.Duration(shellcontract.Values.ShutdownBudgetSeconds) * time.Second; got != ShutdownBudget {
		t.Fatalf("the shell contract states %v but the phases sum to %v; "+
			"the shell sizes its graceful-stop wait from the contract", got, ShutdownBudget)
	}
}

// Runner draining fits within the HTTP drain budget.
func TestRunnerDrainFitsInsideTheServeDrain(t *testing.T) {
	t.Parallel()
	if serveRunnerDrainTimeout > serveDrainTimeout {
		t.Fatalf("runner drain %v exceeds the serve drain %v", serveRunnerDrainTimeout, serveDrainTimeout)
	}
}

// The serve loop drains runners under the same deadline it gives the HTTP
// shutdown, so an unresponsive runner cannot push the engine past the budget.
func TestStopRunnersWithinHonorsTheCallerDeadline(t *testing.T) {
	app := &ServeApp{}
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	app.registerRunner("stubborn", func(context.Context) error {
		<-release
		return context.Canceled
	})
	if err := app.startRunners(context.Background()); err != nil {
		t.Fatalf("start runners: %v", err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	done := make(chan struct{})
	go func() {
		app.stopRunnersWithin(ctx)
		close(done)
	}()
	limit := serveRunnerDrainTimeout / 2
	select {
	case <-done:
	case <-time.After(limit):
		t.Fatalf("stopRunnersWithin ignored the 100ms caller deadline and ran past %v", limit)
	}
	if elapsed := time.Since(start); elapsed >= limit {
		t.Fatalf("stopRunnersWithin took %v, want return near the caller deadline before fallback %v", elapsed, serveRunnerDrainTimeout)
	}

	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("caller ctx err = %v, want deadline exceeded", ctx.Err())
	}
	if names := app.unfinishedRunners(); len(names) != 1 || names[0] != "stubborn" {
		t.Fatalf("unfinished runners = %v, want [stubborn]", names)
	}
}
