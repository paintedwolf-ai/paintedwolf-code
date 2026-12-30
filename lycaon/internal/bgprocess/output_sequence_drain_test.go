package bgprocess

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestHiddenJobReportsGapBeforeSiblingDrainEnds(t *testing.T) {
	reg := NewRegistry(DefaultConfig(), Hooks{})
	t.Cleanup(func() { _ = reg.Lifecycle.Close(context.Background()) })
	const session = "draining"
	finished := runCompletedProgramChunk(t, reg, session, "project", "finished\n")
	_, _, err := reg.Lifecycle.Wait(t.Context(), session, finished)
	testutil.FailErr(t, "settle first job", err)
	last := reg.Output.LastNumber(session)
	if last == 0 {
		t.Fatal("finished job had no output")
	}
	blocked := startControlledDrainJob(t, reg, session, "project")
	done := make(chan error, 1)
	go func() {
		done <- reg.Lifecycle.DisposeProject(t.Context(), "project", TerminationProjectDeleted)
	}()
	testutil.AwaitClosed(t, "draining sibling", blocked.canceled)
	if len(reg.Output.List(t.Context(), session)) != 0 {
		t.Error("draining jobs are still visible")
	}
	if got := reg.Output.Forgotten(session)[finished]; got != last {
		t.Errorf("hidden job gap ends at %d while sibling still drains, want %d", got, last)
	}
	if got := reg.Output.LastNumber(session); got != last {
		t.Errorf("chat position during physical drain = %d, want %d", got, last)
	}
	blocked.release()
	testutil.FailErr(t, "complete drain", <-done)
}
