package bgprocess

import (
	"context"
	"io"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func runCompletedProgramChunk(t *testing.T, reg *Registry, sessionID, projectID, payload string) string {
	t.Helper()
	done := make(chan struct{})
	handle, err := reg.StartProgram(t.Context(), ProgramJobSpec{
		SessionID:   sessionID,
		ProjectID:   projectID,
		CommandLine: "emit " + payload,
		Run: func(_ context.Context, stdout, _ io.Writer) (ProgramJobResult, error) {
			defer close(done)
			_, _ = io.WriteString(stdout, payload)
			return ProgramJobResult{ExitCode: 0}, nil
		},
	})
	testutil.FailErr(t, "start program job", err)
	testutil.AwaitClosed(t, "program job completion", done)
	return handle
}

func TestLivingChatDisposalKeepsOutputSequenceAndGapHistory(t *testing.T) {
	cases := []struct {
		name   string
		reason TerminationReason
	}{
		{name: "worker_round_completed", reason: TerminationWorkerCompleted},
		{name: "worker_cancelled", reason: TerminationWorkerCancelled},
		{name: "folder_detached", reason: TerminationRootDetached},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg := NewRegistry(Config{}, Hooks{})
			t.Cleanup(func() { _ = reg.Lifecycle.Close(context.Background()) })
			sessionID := "chat-" + tc.name

			h1 := runCompletedProgramChunk(t, reg, sessionID, "proj-1", "round-one\n")
			last1 := reg.jobs.lastOutput()[sessionID]
			if last1 == 0 {
				t.Fatalf("last output of %q after round 1 = 0, want > 0", sessionID)
			}

			testutil.FailErr(t, "dispose living session ("+string(tc.reason)+")",
				reg.Lifecycle.DisposeSession(t.Context(), sessionID, tc.reason))

			// Round 1's dropped job must remain in the window so readers report the gap.
			if forgotten := reg.Output.Window(sessionID, nil, reg.jobs.lastOutput()[sessionID]).Placed; forgotten[h1] != last1 {
				t.Fatalf("Placed(%q)[%q] after %s = %d, want %d (full=%v)", sessionID, h1, tc.reason, forgotten[h1], last1, forgotten)
			}

			// A subsequent round in the same chat must continue strictly above last1.
			h2 := runCompletedProgramChunk(t, reg, sessionID, "proj-1", "round-two\n")
			last2 := reg.jobs.lastOutput()[sessionID]
			known := map[string]bool{h2: true}
			if prior := reg.Output.Window(sessionID, known, last2); prior.Last != 0 {
				t.Fatalf("continued beyond invisible evicted output to %d", prior.Last)
			}
			known[h1] = true
			if current := reg.Output.Window(sessionID, known, last2); current.Last != last2 {
				t.Fatalf("known evicted job blocked sequence at %d", current.Last)
			}
			if last2 <= last1 {
				t.Fatalf("last output of %q after round 2 = %d, want > %d (must not reset after %s)", sessionID, last2, last1, tc.reason)
			}
			if forgotten := reg.Output.Window(sessionID, nil, reg.jobs.lastOutput()[sessionID]).Placed; forgotten[h1] != last1 {
				t.Fatalf("Placed(%q)[%q] after round 2 = %d, want %d", sessionID, h1, forgotten[h1], last1)
			}
		})
	}
}

func TestDeletedChatOrProjectReleasesOutputSequenceAfterRunningJobEnds(t *testing.T) {
	cases := []struct {
		name   string
		reason TerminationReason
	}{
		{name: "chat_deleted", reason: TerminationChatDeleted},
		{name: "project_deleted", reason: TerminationProjectDeleted},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg := NewRegistry(Config{}, Hooks{})
			t.Cleanup(func() { _ = reg.Lifecycle.Close(context.Background()) })
			sessionID := "deleted-" + tc.name

			wrote := make(chan struct{})
			canceled := make(chan struct{})
			release := make(chan struct{})
			_, err := reg.StartProgram(t.Context(), ProgramJobSpec{
				SessionID:   sessionID,
				ProjectID:   "proj-del",
				CommandLine: "long running job",
				Run: func(ctx context.Context, stdout, _ io.Writer) (ProgramJobResult, error) {
					_, _ = io.WriteString(stdout, "running-output\n")
					close(wrote)
					<-ctx.Done()
					close(canceled)
					<-release
					return ProgramJobResult{ExitCode: 130}, ctx.Err()
				},
			})
			testutil.FailErr(t, "start running job", err)
			testutil.AwaitClosed(t, "initial output written", wrote)

			if got := reg.jobs.lastOutput()[sessionID]; got == 0 {
				t.Fatalf("last output of %q while running = 0, want > 0", sessionID)
			}

			disposeDone := make(chan error, 1)
			go func() {
				disposeDone <- reg.Lifecycle.DisposeSession(t.Context(), sessionID, tc.reason)
			}()
			testutil.AwaitClosed(t, "running job canceled by disposal", canceled)

			// While the running job has not yet ended, disposal has not completed.
			assertDrainPending(t, disposeDone)
			window := reg.Output.Window(sessionID, map[string]bool{}, reg.jobs.lastOutput()[sessionID])
			if window.Last != 0 {
				t.Errorf("read beyond unknown job in drain at sequence %d", window.Last)
			}

			// Let the running job end; disposal must finish and release the sequence.
			close(release)
			testutil.FailErr(t, "dispose "+tc.name, <-disposeDone)

			if got := reg.jobs.lastOutput()[sessionID]; got != 0 {
				t.Fatalf("last output of %q after %s = %d, want 0", sessionID, tc.reason, got)
			}
			if forgotten := reg.Output.Window(sessionID, nil, reg.jobs.lastOutput()[sessionID]).Placed; len(forgotten) != 0 {
				t.Fatalf("Placed(%q) after %s = %v, want empty", sessionID, tc.reason, forgotten)
			}
			reg.jobs.mu.Lock()
			_, retained := reg.jobs.sequences[sessionID]
			reg.jobs.mu.Unlock()
			if retained {
				t.Fatalf("sequences map still retains %q after %s and read-only lookups", sessionID, tc.reason)
			}
		})
	}
}

func TestDisposeProjectPreservesOutputSequenceUntilChatDeleted(t *testing.T) {
	reg := NewRegistry(Config{}, Hooks{})
	t.Cleanup(func() { _ = reg.Lifecycle.Close(context.Background()) })
	sessionID := "chat-aborted-project-delete"

	h1 := runCompletedProgramChunk(t, reg, sessionID, "proj-abort", "before-abort\n")
	last1 := reg.jobs.lastOutput()[sessionID]
	if last1 == 0 {
		t.Fatalf("last number of %q = 0, want > 0", sessionID)
	}

	// Start a second job so DisposeProject actively drains the session.
	started := make(chan struct{})
	canceled := make(chan struct{})
	_, err := reg.StartProgram(t.Context(), ProgramJobSpec{
		SessionID:   sessionID,
		ProjectID:   "proj-abort",
		CommandLine: "running during pre-commit project stop",
		Run: func(ctx context.Context, stdout, _ io.Writer) (ProgramJobResult, error) {
			_, _ = io.WriteString(stdout, "running-before-abort\n")
			close(started)
			<-ctx.Done()
			close(canceled)
			return ProgramJobResult{ExitCode: 130}, ctx.Err()
		},
	})
	testutil.FailErr(t, "start running job", err)
	testutil.AwaitClosed(t, "running job started", started)
	last2 := reg.jobs.lastOutput()[sessionID]
	if last2 <= last1 {
		t.Fatalf("running job left output number at %d after %d", last2, last1)
	}

	// Pre-commit project background stop drains jobs, but the chat is not yet deleted.
	testutil.FailErr(t, "dispose project background",
		reg.Lifecycle.DisposeProject(t.Context(), "proj-abort", TerminationProjectDeleted))
	testutil.AwaitClosed(t, "project stop canceled the running job", canceled)

	if got := reg.jobs.lastOutput()[sessionID]; got < last2 {
		t.Fatalf("last number of %q after DisposeProject = %d, want >= %d (chat still alive)", sessionID, got, last2)
	}
	if forgotten := reg.Output.Window(sessionID, nil, 0).Placed; forgotten[h1] != last1 {
		t.Fatalf("position of %q in %q after DisposeProject = %d, want %d", h1, sessionID, forgotten[h1], last1)
	}

	// The project fence is released asynchronously after the physical drain.
	testutil.WaitFor(t, "project admits commands again", func() bool {
		reg.jobs.mu.Lock()
		defer reg.jobs.mu.Unlock()
		_, admitted := reg.jobs.checkAdmissionLocked("proj-abort", sessionID, sessionID, Folder{})
		return admitted
	})
	_ = runCompletedProgramChunk(t, reg, sessionID, "proj-abort", "after-abort\n")
	if last3 := reg.jobs.lastOutput()[sessionID]; last3 <= last2 {
		t.Fatalf("last number of %q after subsequent run = %d, want > %d", sessionID, last3, last2)
	}

	// Once the chat itself is actually deleted, its sequence and gap history are released.
	testutil.FailErr(t, "dispose deleted chat",
		reg.Lifecycle.DisposeSession(t.Context(), sessionID, TerminationProjectDeleted))
	if got := reg.jobs.lastOutput()[sessionID]; got != 0 {
		t.Fatalf("last number of %q after chat deletion = %d, want 0", sessionID, got)
	}
	if forgotten := reg.Output.Window(sessionID, nil, 0).Placed; len(forgotten) != 0 {
		t.Fatalf("positions of %q after chat deletion = %v, want empty", sessionID, forgotten)
	}
}
