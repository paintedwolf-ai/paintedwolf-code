package command

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// TestHoldWinsAdmissionHandshake covers the two-sided callback installation and
// stop delivery handshake across all three required orderings: stop before
// callback installation, callback installed before stop, and registration failure.
func TestHoldWinsAdmissionHandshake(t *testing.T) {
	t.Run("stop_before_setStop", func(t *testing.T) {
		completed := make(chan bgprocess.Completion, 2)
		registry := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{
			Complete: func(_ context.Context, c bgprocess.Completion) { completed <- c },
		})
		t.Cleanup(func() { _ = registry.Lifecycle.Close(context.Background()) })
		supervisor := &ProgramSupervisor{Background: registry}
		jobs := supervisor.Jobs("sess-1", "proj-1")
		admitted, err := jobs.BeginProgram(t.Context(), ProgramJobOrigin{Tool: "command", ToolCallID: "call-1", RootSessionID: "sess-1"})
		testutil.FailErr(t, "begin program", err)

		paused := make(chan string, 1)
		release := make(chan struct{})
		jobs.mu.Lock()
		jobs.beforeSetStop = func(handle string) {
			paused <- handle
			<-release
		}
		jobs.mu.Unlock()

		var bodyCalled atomic.Int32
		var bodyStarted atomic.Bool
		root := toolcontract.OperationInvocation{SessionID: "sess-1", Identity: toolcontract.ExecutionIdentity{ProgramID: "prog-handshake-1", ExecutionID: "root"}}
		runDone := make(chan error, 1)
		go func() {
			_, runErr := supervisor.RunProgram(admitted, root, func(runCtx context.Context) (toolcontract.ProducerResult, error) {
				_, startErr := supervisor.StartJob(runCtx, root, "held-job", nil, func(jobCtx context.Context, _ string, _ commandprogram.Streams) (toolcontract.ProducerResult, error) {
					bodyCalled.Add(1)
					if jobCtx.Err() != nil {
						return toolcontract.ProducerResult{Terminal: toolcontract.ProducerInterrupted}, jobCtx.Err()
					}
					bodyStarted.Store(true)
					return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted}, nil
				})
				return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted}, startErr
			})
			runDone <- runErr
		}()

		handle := testutil.Receive(t, "paused before setStop", paused)
		supervisor.StopProgram("prog-handshake-1", bgprocess.TerminationStoppedByUser)
		close(release)

		<-runDone
		c := testutil.Receive(t, "job completion", completed)
		if c.Handle != handle {
			t.Fatalf("completed handle=%q, want %q", c.Handle, handle)
		}
		if c.TerminationReason != bgprocess.TerminationStoppedByUser {
			t.Fatalf("job termination reason = %q, want stopped_by_user", c.TerminationReason)
		}
		if bodyCalled.Load() != 1 {
			t.Fatalf("job body called %d times, want 1", bodyCalled.Load())
		}
		if bodyStarted.Load() {
			t.Fatal("job body started new work despite pending stop")
		}
		testutil.WaitFor(t, "registry capacity returns to baseline", func() bool {
			return len(registry.ActiveJobs("sess-1")) == 0
		})
		supervisor.mu.Lock()
		remainingHolds := 0
		if prog := supervisor.programs["prog-handshake-1"]; prog != nil {
			remainingHolds = len(prog.jobs)
		}
		supervisor.mu.Unlock()
		if remainingHolds != 0 {
			t.Fatalf("remaining holds = %d, want 0", remainingHolds)
		}
	})

	t.Run("setStop_before_stop", func(t *testing.T) {
		completed := make(chan bgprocess.Completion, 2)
		registry := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{
			Complete: func(_ context.Context, c bgprocess.Completion) { completed <- c },
		})
		t.Cleanup(func() { _ = registry.Lifecycle.Close(context.Background()) })
		supervisor := &ProgramSupervisor{Background: registry}
		jobs := supervisor.Jobs("sess-1", "proj-1")
		admitted, err := jobs.BeginProgram(t.Context(), ProgramJobOrigin{Tool: "command", ToolCallID: "call-2", RootSessionID: "sess-1"})
		testutil.FailErr(t, "begin program", err)

		entered := make(chan struct{})
		root := toolcontract.OperationInvocation{SessionID: "sess-1", Identity: toolcontract.ExecutionIdentity{ProgramID: "prog-handshake-2", ExecutionID: "root"}}
		runDone := make(chan error, 1)
		var causeReason atomic.Value
		go func() {
			_, runErr := supervisor.RunProgram(admitted, root, func(runCtx context.Context) (toolcontract.ProducerResult, error) {
				_, startErr := supervisor.StartJob(runCtx, root, "held-job", nil, func(jobCtx context.Context, _ string, _ commandprogram.Streams) (toolcontract.ProducerResult, error) {
					noteJobNative(jobCtx, []string{"held-job"})
					close(entered)
					<-jobCtx.Done()
					causeReason.Store(bgprocess.TerminationReasonFromContext(jobCtx, bgprocess.TerminationStoppedByAgent))
					return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted}, jobCtx.Err()
				})
				if startErr != nil {
					return toolcontract.ProducerResult{}, startErr
				}
				<-runCtx.Done()
				return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted}, runCtx.Err()
			})
			runDone <- runErr
		}()

		testutil.AwaitClosed(t, "held job running", entered)
		supervisor.StopProgram("prog-handshake-2", bgprocess.TerminationStoppedByUser)
		<-runDone

		c := testutil.Receive(t, "job completion", completed)
		if c.TerminationReason != bgprocess.TerminationStoppedByUser {
			t.Fatalf("job termination reason = %q, want stopped_by_user", c.TerminationReason)
		}
		if got := causeReason.Load(); got != bgprocess.TerminationStoppedByUser {
			t.Fatalf("job context reason = %v, want stopped_by_user", got)
		}
		testutil.WaitFor(t, "registry capacity returns to baseline", func() bool {
			return len(registry.ActiveJobs("sess-1")) == 0
		})
	})

	t.Run("registration_failure_releases_hold_and_capacity", func(t *testing.T) {
		registry := bgprocess.NewRegistry(bgprocess.Config{MaxBackground: 1}, bgprocess.Hooks{})
		t.Cleanup(func() { _ = registry.Lifecycle.Close(context.Background()) })
		testutil.FailErr(t, "close registry", registry.Lifecycle.Close(t.Context()))
		supervisor := &ProgramSupervisor{Background: registry}
		jobs := supervisor.Jobs("sess-1", "proj-1")
		admitted, err := jobs.BeginProgram(t.Context(), ProgramJobOrigin{Tool: "command", ToolCallID: "call-3", RootSessionID: "sess-1"})
		testutil.FailErr(t, "begin program", err)

		root := toolcontract.OperationInvocation{SessionID: "sess-1", Identity: toolcontract.ExecutionIdentity{ProgramID: "prog-reg-fail", ExecutionID: "root"}}
		_, err = supervisor.RunProgram(admitted, root, func(runCtx context.Context) (toolcontract.ProducerResult, error) {
			_, startErr := supervisor.StartJob(runCtx, root, "will-fail", nil, func(context.Context, string, commandprogram.Streams) (toolcontract.ProducerResult, error) {
				t.Error("body ran despite registration failure")
				return toolcontract.ProducerResult{}, nil
			})
			if !errors.Is(startErr, bgprocess.ErrRegistryClosed) {
				t.Errorf("startErr = %v, want ErrRegistryClosed", startErr)
			}
			supervisor.mu.Lock()
			holds := len(supervisor.programs["prog-reg-fail"].jobs)
			supervisor.mu.Unlock()
			if holds != 0 {
				t.Errorf("holds after registration failure = %d, want 0", holds)
			}
			return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted}, nil
		})
		testutil.FailErr(t, "run program", err)
		if len(registry.ActiveJobs("sess-1")) != 0 {
			t.Fatal("registration failure left active jobs")
		}
	})
}

// TestStopProgramAfterForegroundDoneClosesFurtherHoldsAndSettlesStopped verifies
// closure after foreground completion while a held job still keeps the program alive.
func TestStopProgramAfterForegroundDoneClosesFurtherHoldsAndSettlesStopped(t *testing.T) {
	completed := make(chan bgprocess.Completion, 2)
	registry := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{
		Complete: func(_ context.Context, c bgprocess.Completion) { completed <- c },
	})
	t.Cleanup(func() { _ = registry.Lifecycle.Close(context.Background()) })
	supervisor := &ProgramSupervisor{Background: registry}
	jobs := supervisor.Jobs("sess-1", "proj-1")
	admitted, err := jobs.BeginProgram(t.Context(), ProgramJobOrigin{Tool: "command", ToolCallID: "call-fg-done", RootSessionID: "sess-1"})
	testutil.FailErr(t, "begin program", err)

	var retainedCtx context.Context
	jobStarted := make(chan struct{})
	releaseCleanup := make(chan struct{})
	var releaseOnce sync.Once
	unlockCleanup := func() { releaseOnce.Do(func() { close(releaseCleanup) }) }
	t.Cleanup(unlockCleanup)

	root := toolcontract.OperationInvocation{SessionID: "sess-1", Identity: toolcontract.ExecutionIdentity{ProgramID: "prog-fg-done", ExecutionID: "root"}}
	_, err = supervisor.RunProgram(admitted, root, func(runCtx context.Context) (toolcontract.ProducerResult, error) {
		retainedCtx = runCtx
		_, startErr := supervisor.StartJob(runCtx, root, "held-after-fg", nil, func(jobCtx context.Context, _ string, _ commandprogram.Streams) (toolcontract.ProducerResult, error) {
			noteJobNative(jobCtx, []string{"held-after-fg"})
			close(jobStarted)
			<-jobCtx.Done()
			<-releaseCleanup
			return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted}, jobCtx.Err()
		})
		return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted}, startErr
	})
	testutil.FailErr(t, "foreground completed", err)
	testutil.AwaitClosed(t, "held job running", jobStarted)

	settled := make(chan bool, 1)
	supervisor.AfterJobs("prog-fg-done", func(stopped bool) { settled <- stopped })

	// Stop the retained program after foreground completion.
	supervisor.StopProgram("prog-fg-done", bgprocess.TerminationStoppedByUser)

	// Further Hold and AdmitChild for the same program must immediately fail.
	if _, _, _, holdErr := supervisor.Hold(retainedCtx); holdErr == nil {
		t.Fatal("Hold succeeded after StopProgram on foreground-done program")
	}
	if admitErr := supervisor.AdmitChild(retainedCtx); admitErr == nil {
		t.Fatal("AdmitChild succeeded after StopProgram on foreground-done program")
	}

	unlockCleanup()
	if !testutil.Receive(t, "AfterJobs settlement", settled) {
		t.Fatal("AfterJobs reported stopped=false after StopProgram")
	}
	c := testutil.Receive(t, "held job completion", completed)
	if c.TerminationReason != bgprocess.TerminationStoppedByUser {
		t.Fatalf("held job reason = %q, want stopped_by_user", c.TerminationReason)
	}
}

// TestDisposeSessionPreservesChatDeletedReasonOnHeldJobs verifies disposal paths
// carry their own reason rather than overwriting with stopped_by_agent.
func TestDisposeSessionPreservesChatDeletedReasonOnHeldJobs(t *testing.T) {
	registry := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	t.Cleanup(func() { _ = registry.Lifecycle.Close(context.Background()) })
	supervisor := &ProgramSupervisor{Background: registry}
	jobs := supervisor.Jobs("sess-dispose", "proj-1")
	admitted, err := jobs.BeginProgram(t.Context(), ProgramJobOrigin{Tool: "command", ToolCallID: "call-disp", RootSessionID: "sess-dispose"})
	testutil.FailErr(t, "begin program", err)

	started := make(chan struct{})
	var gotReason atomic.Value
	root := toolcontract.OperationInvocation{SessionID: "sess-dispose", Identity: toolcontract.ExecutionIdentity{ProgramID: "prog-disp", ExecutionID: "root"}}
	_, err = supervisor.RunProgram(admitted, root, func(runCtx context.Context) (toolcontract.ProducerResult, error) {
		_, startErr := supervisor.StartJob(runCtx, root, "held-dispose", nil, func(jobCtx context.Context, _ string, _ commandprogram.Streams) (toolcontract.ProducerResult, error) {
			noteJobNative(jobCtx, []string{"held-dispose"})
			close(started)
			<-jobCtx.Done()
			gotReason.Store(bgprocess.TerminationReasonFromContext(jobCtx, bgprocess.TerminationStoppedByAgent))
			return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted}, jobCtx.Err()
		})
		return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted}, startErr
	})
	testutil.FailErr(t, "run program", err)
	testutil.AwaitClosed(t, "held job started", started)

	testutil.FailErr(t, "dispose session", supervisor.DisposeSession(t.Context(), "sess-dispose"))
	if got := gotReason.Load(); got != bgprocess.TerminationChatDeleted {
		t.Fatalf("disposed job reason = %v, want chat_deleted", got)
	}
}

// TestProgramSupervisorDisposeSessionKeepsOutputNumbersUntilChatDeleted verifies
// that ProgramSupervisor.DisposeSession drains the session without dropping
// its output sequence numbers or forgotten-job history until the chat itself is
// deleted from the background registry.
func TestProgramSupervisorDisposeSessionKeepsOutputNumbersUntilChatDeleted(t *testing.T) {
	registry := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	t.Cleanup(func() { _ = registry.Lifecycle.Close(context.Background()) })
	supervisor := &ProgramSupervisor{Background: registry}
	const sessionID = "sess-dispose-seq"
	jobs := supervisor.Jobs(sessionID, "proj-1")
	admitted, err := jobs.BeginProgram(t.Context(), ProgramJobOrigin{Tool: "command", ToolCallID: "call-seq", RootSessionID: sessionID})
	testutil.FailErr(t, "begin program", err)

	var handle string
	root := toolcontract.OperationInvocation{SessionID: sessionID, Identity: toolcontract.ExecutionIdentity{ProgramID: "prog-seq", ExecutionID: "root"}}
	_, err = supervisor.RunProgram(admitted, root, func(runCtx context.Context) (toolcontract.ProducerResult, error) {
		started, startErr := supervisor.StartJob(runCtx, root, "emit-seq", nil, func(jobCtx context.Context, _ string, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
			noteJobNative(jobCtx, []string{"emit-seq"})
			_, writeErr := streams.Output.Write([]byte("before-dispose\n"))
			return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted}, writeErr
		})
		handle = started.Handle
		return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted}, startErr
	})
	testutil.FailErr(t, "run program", err)
	_, _, err = registry.Lifecycle.Wait(t.Context(), sessionID, handle)
	testutil.FailErr(t, "wait job", err)

	last := registry.Output.Window(sessionID, nil, 0).Placed[handle]
	if last == 0 {
		t.Fatal("job wrote no numbered output")
	}

	testutil.FailErr(t, "supervisor dispose session", supervisor.DisposeSession(t.Context(), sessionID))
	if got := registry.Output.Window(sessionID, nil, 0).Placed[handle]; got != last {
		t.Fatalf("output ends at %d after ProgramSupervisor.DisposeSession, want %d", got, last)
	}

	// Only actual chat deletion releases the sequence and forgotten-job history.
	testutil.FailErr(t, "registry dispose deleted chat", registry.Lifecycle.DisposeSession(t.Context(), sessionID, bgprocess.TerminationChatDeleted))
	if placed := registry.Output.Window(sessionID, nil, 0).Placed; len(placed) != 0 {
		t.Fatalf("output after chat deletion = %v, want none", placed)
	}
}

// TestProgramExplicitStopOverlappingSessionTeardown exercises explicit program
// handle Stop overlapping with DisposeSession, verifying one terminal outcome
// per handle, no duplicate settlement, no stranded waiter, and sibling isolation.
func TestProgramExplicitStopOverlappingSessionTeardown(t *testing.T) {
	completed := make(chan bgprocess.Completion, 4)
	registry := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{
		Complete: func(_ context.Context, c bgprocess.Completion) { completed <- c },
	})
	t.Cleanup(func() { _ = registry.Lifecycle.Close(context.Background()) })
	supervisor := &ProgramSupervisor{Background: registry}

	ownedJobs := supervisor.Jobs("sess-overlap", "proj-1")
	siblingJobs := supervisor.Jobs("sess-sibling", "proj-1")
	admitted, err := ownedJobs.BeginProgram(t.Context(), ProgramJobOrigin{Tool: "command", ToolCallID: "call-ov", RootSessionID: "sess-overlap"})
	testutil.FailErr(t, "begin owned program", err)
	sibAdmitted, err := siblingJobs.BeginProgram(t.Context(), ProgramJobOrigin{Tool: "command", ToolCallID: "call-sib", RootSessionID: "sess-sibling"})
	testutil.FailErr(t, "begin sibling program", err)

	heldStarted := make(chan struct{})
	releaseCleanup := make(chan struct{})
	var releaseOnce sync.Once
	unlock := func() { releaseOnce.Do(func() { close(releaseCleanup) }) }
	t.Cleanup(unlock)

	root := toolcontract.OperationInvocation{SessionID: "sess-overlap", Identity: toolcontract.ExecutionIdentity{ProgramID: "prog-overlap", ExecutionID: "root"}}
	var jobHandle string
	fgDone := make(chan error, 1)
	go func() {
		_, runErr := supervisor.RunProgram(admitted, root, func(runCtx context.Context) (toolcontract.ProducerResult, error) {
			started, startErr := supervisor.StartJob(runCtx, root, "held-overlap", nil, func(jobCtx context.Context, _ string, _ commandprogram.Streams) (toolcontract.ProducerResult, error) {
				noteJobNative(jobCtx, []string{"held-overlap"})
				close(heldStarted)
				<-jobCtx.Done()
				<-releaseCleanup
				return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted}, jobCtx.Err()
			})
			if startErr != nil {
				return toolcontract.ProducerResult{}, startErr
			}
			jobHandle = started.Handle
			<-runCtx.Done()
			return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted}, runCtx.Err()
		})
		fgDone <- runErr
	}()
	testutil.AwaitClosed(t, "held job started", heldStarted)

	// Start a sibling held job in another session to verify teardown isolation.
	sibStarted := make(chan struct{})
	sibRelease := make(chan struct{})
	t.Cleanup(func() { close(sibRelease) })
	sibRoot := toolcontract.OperationInvocation{SessionID: "sess-sibling", Identity: toolcontract.ExecutionIdentity{ProgramID: "prog-sib", ExecutionID: "root"}}
	_, err = supervisor.RunProgram(sibAdmitted, sibRoot, func(runCtx context.Context) (toolcontract.ProducerResult, error) {
		_, startErr := supervisor.StartJob(runCtx, sibRoot, "sib-job", nil, func(jobCtx context.Context, _ string, _ commandprogram.Streams) (toolcontract.ProducerResult, error) {
			noteJobNative(jobCtx, []string{"sib-job"})
			close(sibStarted)
			select {
			case <-sibRelease:
				return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted}, nil
			case <-jobCtx.Done():
				return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted}, jobCtx.Err()
			}
		})
		return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted}, startErr
	})
	testutil.FailErr(t, "start sibling job", err)
	testutil.AwaitClosed(t, "sibling job started", sibStarted)

	var settleCalls atomic.Int32
	settled := make(chan bool, 2)
	supervisor.AfterJobs("prog-overlap", func(stopped bool) {
		settleCalls.Add(1)
		settled <- stopped
	})

	// Race explicit StopProgram and DisposeSession concurrently.
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		supervisor.StopProgram("prog-overlap", bgprocess.TerminationStoppedByUser)
	}()
	disposeErr := make(chan error, 1)
	go func() {
		defer wg.Done()
		disposeErr <- supervisor.DisposeSession(t.Context(), "sess-overlap")
	}()

	// Wait for foreground unwind, then release held job cleanup so both callers converge.
	<-fgDone
	unlock()
	wg.Wait()
	testutil.FailErr(t, "dispose session", <-disposeErr)

	if !testutil.Receive(t, "AfterJobs settled", settled) {
		t.Fatal("expected stopped=true on AfterJobs settlement")
	}
	if settleCalls.Load() != 1 {
		t.Fatalf("AfterJobs settled %d times, want 1", settleCalls.Load())
	}
	if registry.HasRunning("sess-overlap") {
		t.Fatalf("sess-overlap still has running jobs after stop+dispose (handle=%s)", jobHandle)
	}
	if !registry.HasRunning("sess-sibling") {
		t.Fatal("sibling session job was unexpectedly stopped by sess-overlap teardown")
	}
}

type bgStopTestDispatch struct {
	mu       sync.Mutex
	forked   int
	released int
	ranSleep atomic.Int32
	pub      commandprogram.OutputPublication
}

func (d *bgStopTestDispatch) Files() commandprogram.FrameFiles {
	return commandprogram.FrameFiles{
		FileIO: commandprogram.FileIO{Publication: d.pub},
		Globs:  bgStopTestFiles{},
	}
}

func (d *bgStopTestDispatch) Invoke(_ context.Context, req commandprogram.OperationRequest, _ commandprogram.Streams) (commandprogram.CallOutcome, error) {
	if len(req.Argv) > 0 && req.Argv[0].Value == "sleep" {
		d.ranSleep.Add(1)
	}
	return commandprogram.Produced(toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectNone}, nil)
}

func (d *bgStopTestDispatch) Launch(_ context.Context, req commandprogram.OperationRequest, _ commandprogram.Streams) (commandprogram.CallOutcome, error) {
	if len(req.Argv) > 0 && req.Argv[0].Value == "sleep" {
		d.ranSleep.Add(1)
	}
	return commandprogram.Produced(toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectNone}, nil)
}

func (d *bgStopTestDispatch) Fork(context.Context) (commandprogram.Dispatch, func(), error) {
	d.mu.Lock()
	d.forked++
	d.mu.Unlock()
	var once sync.Once
	return d, func() {
		once.Do(func() {
			d.mu.Lock()
			d.released++
			d.mu.Unlock()
		})
	}, nil
}

func (*bgStopTestDispatch) InvokeEvaluator(ctx context.Context, _ commandprogram.OperationRequest, streams commandprogram.Streams, fn func(context.Context, commandprogram.Streams) (toolcontract.ProducerResult, error)) (commandprogram.CallOutcome, error) {
	return commandprogram.Produced(fn(ctx, streams))
}

type bgStopTestStaged struct {
	file       *os.File
	stagedPath string
	targetPath string
}

func (s *bgStopTestStaged) Write(p []byte) (int, error) { return s.file.Write(p) }

func (s *bgStopTestStaged) Publish(context.Context) (commandprogram.OutputPublished, error) {
	if err := s.file.Close(); err != nil {
		return commandprogram.OutputPublished{}, err
	}
	return commandprogram.OutputPublished{}, os.Rename(s.stagedPath, s.targetPath)
}

func (s *bgStopTestStaged) Abandon(context.Context) error {
	_ = s.file.Close()
	err := os.Remove(s.stagedPath)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

type bgStopTestPublication struct {
	dir        string
	stagedPath string
}

func (p *bgStopTestPublication) Open(_ context.Context, dest commandprogram.OutputDestination) (commandprogram.StagedOutput, error) {
	f, err := os.Create(p.stagedPath)
	if err != nil {
		return nil, err
	}
	return &bgStopTestStaged{
		file:       f,
		stagedPath: p.stagedPath,
		targetPath: filepath.Join(p.dir, dest.Target.Value),
	}, nil
}

type bgStopTestWaits struct {
	open atomic.Int32
}

func (w *bgStopTestWaits) Block(context.Context, commandprogram.WaitState) (func(), error) {
	w.open.Add(1)
	var once sync.Once
	return func() { once.Do(func() { w.open.Add(-1) }) }, nil
}

type bgStopTestFiles struct{}

func (bgStopTestFiles) ReservedFolder(string) bool { return false }
func (bgStopTestFiles) ListDir(context.Context, string, int) ([]commandsurface.GlobEntry, error) {
	return nil, nil
}
func (bgStopTestFiles) Entry(context.Context, string) (commandsurface.GlobEntry, bool, error) {
	return commandsurface.GlobEntry{}, false, nil
}
func (bgStopTestFiles) Admit(context.Context, string) (bool, error) { return true, nil }

func TestAcceptedBackgroundJobStoppedBeforeReadyReleasesResources(t *testing.T) {
	const source = "{ sleep 1 & } > file"
	dir := t.TempDir()
	targetPath := filepath.Join(dir, "file")
	stagedPath := filepath.Join(dir, "file.staged")
	testutil.FailErr(t, "seed target file", os.WriteFile(targetPath, []byte("original\n"), 0o600))

	completed := make(chan bgprocess.Completion, 2)
	registry := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{
		Complete: func(_ context.Context, c bgprocess.Completion) { completed <- c },
	})
	t.Cleanup(func() { _ = registry.Lifecycle.Close(context.Background()) })
	supervisor := &ProgramSupervisor{Background: registry}
	jobs := supervisor.Jobs("sess-bg-stop", "proj-1")
	admitted, err := jobs.BeginProgram(t.Context(), ProgramJobOrigin{Tool: "command", ToolCallID: "call-bg-stop", RootSessionID: "sess-bg-stop"})
	testutil.FailErr(t, "begin program", err)

	paused := make(chan string, 1)
	release := make(chan struct{})
	jobs.mu.Lock()
	jobs.beforeSetStop = func(handle string) {
		paused <- handle
		<-release
	}
	jobs.mu.Unlock()

	memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 1 << 20, State: 1 << 20})
	testutil.FailErr(t, "new program memory", err)
	parsed, err := commandsurface.ParseAdmitted(t.Context(), memory, []byte(source), commandsurface.ParseOptions{SourceName: "submitted"})
	testutil.FailErr(t, "parse program", err)
	t.Cleanup(func() { _ = parsed.Close() })
	lease, err := parsed.SnapshotWithMemory(t.Context(), memory)
	testutil.FailErr(t, "snapshot program", err)
	t.Cleanup(func() { _ = lease.Close() })

	pub := &bgStopTestPublication{dir: dir, stagedPath: stagedPath}
	dispatch := &bgStopTestDispatch{pub: pub}
	waits := &bgStopTestWaits{}
	root := toolcontract.OperationInvocation{
		Kind:          toolcontract.ProgramChildInvocation,
		Identity:      toolcontract.ExecutionIdentity{ProgramID: "prog-bg-stop-before-ready", NodeID: "program", ExecutionID: "root"},
		ActorID:       "person-1",
		SessionID:     "sess-bg-stop",
		Scope:         toolcontract.OperationScope{Kind: toolcontract.ProjectOperationScope, ProjectID: "proj-1", RootID: "root-1", BranchID: "trunk", Directory: dir},
		SourceUnitID:  "submitted",
		Span:          toolcontract.SourceSpan{Line: 1, Column: 1},
		CatalogDigest: lease.Plan.CatalogDigest,
	}
	ports := commandprogram.EvaluationPorts{
		Invocation:  root,
		Dispatch:    dispatch,
		Binder:      commandprogram.CatalogBinder{},
		Supervision: runSupervision{ProgramSupervisor: supervisor, run: &programRun{source: source}},
		Waits:       waits,
		Memory:      memory,
	}

	evalDone := make(chan error, 1)
	go func() {
		_, runErr := supervisor.RunProgram(admitted, root, func(runCtx context.Context) (toolcontract.ProducerResult, error) {
			_, evalErr := commandprogram.Evaluate(runCtx, lease.Plan, ports)
			return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted}, evalErr
		})
		evalDone <- runErr
	}()

	var handle string
	select {
	case handle = <-paused:
	case runErr := <-evalDone:
		t.Fatalf("Evaluate ended before beforeSetStop fired: err=%v", runErr)
	case <-t.Context().Done():
		t.Fatalf("timed out waiting for beforeSetStop: %v", t.Context().Err())
	}
	supervisor.StopProgram(root.Identity.ProgramID, bgprocess.TerminationStoppedByUser)
	close(release)

	<-evalDone
	c := testutil.Receive(t, "job completion", completed)
	if c.Handle != handle {
		t.Fatalf("completed handle = %q, want %q", c.Handle, handle)
	}
	if dispatch.ranSleep.Load() != 0 {
		t.Fatalf("sleep ran %d times despite stop before ready", dispatch.ranSleep.Load())
	}
	if _, statErr := os.Stat(stagedPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("staged redirect file still exists after stopped background job: err=%v", statErr)
	}
	gotTarget, err := os.ReadFile(targetPath)
	testutil.FailErr(t, "read target file", err)
	if string(gotTarget) != "original\n" {
		t.Fatalf("target file = %q, want %q", string(gotTarget), "original\n")
	}
	if openWaits := waits.open.Load(); openWaits != 0 {
		t.Fatalf("open waits = %d, want 0", openWaits)
	}
	dispatch.mu.Lock()
	forked, released := dispatch.forked, dispatch.released
	dispatch.mu.Unlock()
	if forked != released {
		t.Fatalf("isolated frame leak: forked=%d released=%d", forked, released)
	}
	snap, err := registry.Output.ReadRawOutput("sess-bg-stop", handle, 0)
	testutil.FailErr(t, "read stopped job output", err)
	if snap.Unstarted.Count == 0 || snap.Unstarted.First != "sleep 1" {
		t.Fatalf("unstarted statements = %+v, want First=%q Count>=1", snap.Unstarted, "sleep 1")
	}
}

func TestAwaitedCommandCleanupPreservesKnownAndUnknownRequesters(t *testing.T) {
	for _, cause := range []bgprocess.TerminationReason{"", bgprocess.TerminationStoppedByUser, bgprocess.TerminationStoppedByAgent, bgprocess.TerminationChatDeleted} {
		t.Run(string(cause), func(t *testing.T) {
			finished := make(chan bgprocess.Completion, 1)
			registry := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{
				Complete: func(_ context.Context, c bgprocess.Completion) { finished <- c },
			})
			t.Cleanup(func() { _ = registry.Lifecycle.Close(context.Background()) })
			handle, err := registry.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
				SessionID: "session", CommandLine: "job",
				Run: func(ctx context.Context, _, _ io.Writer) (bgprocess.ProgramJobResult, error) {
					<-ctx.Done()
					return bgprocess.ProgramJobResult{ExitCode: 23}, ctx.Err()
				},
			})
			testutil.FailErr(t, "start job", err)
			ctx, cancel := context.WithCancelCause(t.Context())
			cancel(bgprocess.WithCauseReason(context.Canceled, cause))
			testutil.FailErr(t, "release awaited command", stopAwaitedCommand(ctx, registry, "session", handle))
			got := testutil.Receive(t, "completion after cleanup", finished)
			want := cause
			if want == "" {
				want = bgprocess.TerminationStopped
			}
			if got.TerminationReason != want || !got.TerminationReason.IsStopped() || got.ExitCode != 23 {
				t.Fatalf("cleanup recorded %q and exit %d, want %q and exit 23", got.TerminationReason, got.ExitCode, want)
			}
		})
	}
}
