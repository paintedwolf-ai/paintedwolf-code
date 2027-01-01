package bgprocess

import (
	"context"
	"io"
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
	last := reg.jobs.lastOutput()[session]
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
	if got := reg.Output.Window(session, nil, 0).Placed[finished]; got != last {
		t.Errorf("hidden job gap ends at %d while sibling still drains, want %d", got, last)
	}
	if got := reg.jobs.lastOutput()[session]; got != last {
		t.Errorf("chat position during physical drain = %d, want %d", got, last)
	}
	blocked.release()
	testutil.FailErr(t, "complete drain", <-done)
}

func TestForgottenJobRaisesNumberWhileStillWriting(t *testing.T) {
	reg := NewRegistry(DefaultConfig(), Hooks{})
	t.Cleanup(func() { _ = reg.Lifecycle.Close(context.Background()) })
	const session = "draining-late-write"

	started := make(chan struct{})
	canceled := make(chan struct{})
	writeLate := make(chan struct{})
	wroteLate := make(chan struct{})
	release := make(chan struct{})
	handle, err := reg.StartProgram(t.Context(), ProgramJobSpec{
		SessionID:   session,
		ProjectID:   "project",
		CommandLine: "late writer",
		Run: func(ctx context.Context, stdout, _ io.Writer) (ProgramJobResult, error) {
			_, _ = io.WriteString(stdout, "first\n")
			close(started)
			<-ctx.Done()
			close(canceled)
			<-writeLate
			_, _ = io.WriteString(stdout, "second\n")
			close(wroteLate)
			<-release
			return ProgramJobResult{ExitCode: 130}, ctx.Err()
		},
	})
	testutil.FailErr(t, "start job", err)
	testutil.AwaitClosed(t, "job started", started)
	firstSeq := reg.jobs.lastOutput()[session]
	if firstSeq == 0 {
		t.Fatal("first write had no sequence number")
	}

	done := make(chan error, 1)
	go func() {
		done <- reg.Lifecycle.DisposeProject(t.Context(), "project", TerminationProjectDeleted)
	}()
	testutil.AwaitClosed(t, "job canceled during drain", canceled)

	if got := reg.Output.Window(session, nil, 0).Placed[handle]; got != firstSeq {
		t.Fatalf("position of %q in %q after cancel = %d, want %d", handle, session, got, firstSeq)
	}

	// While still draining, the stopped job writes another chunk.
	close(writeLate)
	testutil.AwaitClosed(t, "late chunk written", wroteLate)

	secondSeq := reg.jobs.lastOutput()[session]
	if secondSeq <= firstSeq {
		t.Fatalf("last number of %q after late write = %d, want > %d", session, secondSeq, firstSeq)
	}
	if got := reg.Output.Window(session, nil, 0).Placed[handle]; got != secondSeq {
		t.Fatalf("position of %q in %q while stopped job still writes = %d, want %d", handle, session, got, secondSeq)
	}

	close(release)
	testutil.FailErr(t, "complete drain", <-done)
}
