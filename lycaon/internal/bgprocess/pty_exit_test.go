package bgprocess

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type exitedPTY struct{ exec.PTY }

func (exitedPTY) Wait() error  { return nil }
func (exitedPTY) Close() error { return nil }

func TestPTYCompletionWaitsForTerminalOutput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg := NewRegistry(DefaultConfig(), Hooks{})
		proc := &Process{
			running:             true,
			silent:              true,
			processRuntimeState: processRuntimeState{done: make(chan struct{})},
			processIOState: processIOState{
				buffer:        testBuffer(DefaultRingBufferBytes),
				pty:           exitedPTY{},
				ptyOutputDone: make(chan struct{}),
				screen:        newPTYScreen(80, 24),
			},
		}
		go reg.Terminal.waitPTY(t.Context(), proc)
		synctest.Wait()
		select {
		case <-proc.done:
			t.Fatal("terminal completed before its output drained")
		default:
		}
		reg.Lifecycle.killProcess(proc, TerminationStoppedByUser)
		proc.screen.Write([]byte("READY\r\n"))
		close(proc.ptyOutputDone)
		synctest.Wait()
		select {
		case <-proc.done:
		default:
			t.Fatal("terminal did not complete after output drained")
		}
		if proc.reason != TerminationExited || proc.stopped || proc.exitCode != 0 {
			t.Fatalf("late stop replaced PTY exit: %q, stopped=%t, status=%d", proc.reason, proc.stopped, proc.exitCode)
		}
		if proc.finalScreen == nil || !strings.Contains(strings.Join(proc.finalScreen.Lines, "\n"), "READY") {
			t.Fatalf("final screen lost terminal output: %+v", proc.finalScreen)
		}
	})
}

func TestHasPTYHandlesRetainsExitedTerminalUntilClosed(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg := NewRegistry(DefaultConfig(), Hooks{})
		const sessionID = "sess-pty-retained"
		const handle = "pty-1"
		proc := &Process{
			Handle:              handle,
			SessionID:           sessionID,
			RootSessionID:       sessionID,
			kind:                processKindPTY,
			mode:                JobModeBackground,
			running:             true,
			processRuntimeState: processRuntimeState{done: make(chan struct{})},
			processIOState: processIOState{
				buffer:        testBuffer(DefaultRingBufferBytes),
				pty:           exitedPTY{},
				ptyOutputDone: make(chan struct{}),
				screen:        newPTYScreen(80, 24),
			},
		}
		reg.jobs.sessions[sessionID] = map[string]*Process{handle: proc}
		if !reg.HasPTYHandles(sessionID) || reg.CountLivePTYs(sessionID) != 1 {
			t.Fatalf("live pty: HasPTYHandles=%v CountLivePTYs=%d", reg.HasPTYHandles(sessionID), reg.CountLivePTYs(sessionID))
		}
		close(proc.ptyOutputDone)
		go reg.Terminal.waitPTY(t.Context(), proc)
		synctest.Wait()
		if reg.CountLivePTYs(sessionID) != 0 {
			t.Fatalf("CountLivePTYs after exit = %d, want 0", reg.CountLivePTYs(sessionID))
		}
		if !reg.HasPTYHandles(sessionID) {
			t.Fatal("HasPTYHandles after exit = false, want true while retained for terminal_read")
		}
		if _, err := reg.Terminal.ClosePTY(sessionID, handle); err != nil {
			t.Fatalf("ClosePTY: %v", err)
		}
		if reg.HasPTYHandles(sessionID) {
			t.Fatal("HasPTYHandles after ClosePTY = true, want false")
		}
	})
}

type unconfirmedStopPTY struct {
	exec.PTY
	release chan struct{}
}

func (p *unconfirmedStopPTY) Wait() error {
	<-p.release
	return nil
}

func (p *unconfirmedStopPTY) Close() error {
	select {
	case <-p.release:
		return nil
	default:
		return exec.ErrStopUnconfirmed
	}
}

func TestUnconfirmedPTYCloseRetainsUnknownLivenessUntilExit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			mu         sync.Mutex
			procEvents []api.BackgroundProcessEvent
			projEvents []api.ProjectBackgroundEvent
		)
		reg := NewRegistry(DefaultConfig(), Hooks{
			Publish: func(_ context.Context, _, _ string, ev api.BackgroundProcessEvent) {
				mu.Lock()
				procEvents = append(procEvents, ev)
				mu.Unlock()
			},
			PublishProject: func(_ context.Context, ev api.ProjectBackgroundEvent) {
				mu.Lock()
				projEvents = append(projEvents, ev)
				mu.Unlock()
			},
		})
		reg.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
		const (
			projectID = "proj-unconfirmed"
			sessionID = "sess-unconfirmed"
			handle    = "pty-unconfirmed"
		)
		pty := &unconfirmedStopPTY{release: make(chan struct{})}
		proc := &Process{
			Handle:              handle,
			ProjectID:           projectID,
			SessionID:           sessionID,
			RootSessionID:       sessionID,
			kind:                processKindPTY,
			mode:                JobModeBackground,
			running:             true,
			processRuntimeState: processRuntimeState{done: make(chan struct{})},
			processIOState: processIOState{
				buffer:        testBuffer(DefaultRingBufferBytes),
				pty:           pty,
				ptyOutputDone: make(chan struct{}),
				eventCtx:      t.Context(),
				screen:        newPTYScreen(80, 24),
			},
		}
		reg.jobs.mu.Lock()
		reg.jobs.sessions[sessionID] = map[string]*Process{handle: proc}
		_, _ = reg.jobs.indexProjectProcessLocked(proc)
		reg.jobs.mu.Unlock()
		go reg.Terminal.waitPTY(t.Context(), proc)
		var releaseOnce sync.Once
		release := func() {
			releaseOnce.Do(func() {
				close(pty.release)
				close(proc.ptyOutputDone)
			})
		}
		defer release()
		synctest.Wait()

		closed, err := reg.Terminal.ClosePTY(sessionID, handle)
		testutil.FailErr(t, "ClosePTY", err)
		if !closed.Running || closed.Liveness != api.JobLivenessUnknown || closed.ExitCode != nil {
			t.Fatalf("ClosePTY = %+v, want running=true liveness=unknown exit_code=nil", closed)
		}
		if !reg.HasPTYHandles(sessionID) {
			t.Fatal("handle removed after unconfirmed close, want retained until exit")
		}
		if err := reg.Terminal.WritePTY(sessionID, handle, []byte("x")); !errors.Is(err, ErrProcessNotRunning) {
			t.Fatalf("WritePTY after unconfirmed close = %v, want ErrProcessNotRunning", err)
		}
		readRes, err := reg.Terminal.ReadPTY(t.Context(), sessionID, handle, PTYReadOpts{})
		testutil.FailErr(t, "ReadPTY", err)
		if !readRes.Running || readRes.Liveness != api.JobLivenessUnknown {
			t.Fatalf("ReadPTY = %+v, want running=true liveness=unknown", readRes)
		}
		snapRes, err := reg.Terminal.SnapshotPTY(t.Context(), sessionID, handle, PTYReadOpts{})
		testutil.FailErr(t, "SnapshotPTY", err)
		if !snapRes.Running || snapRes.Liveness != api.JobLivenessUnknown {
			t.Fatalf("SnapshotPTY = %+v, want running=true liveness=unknown", snapRes)
		}
		stopRes, err := reg.Lifecycle.Stop(sessionID, handle, TerminationStoppedByAgent)
		testutil.FailErr(t, "Stop", err)
		if !stopRes.Running || stopRes.Liveness != api.JobLivenessUnknown {
			t.Fatalf("Stop = %+v, want running=true liveness=unknown", stopRes)
		}
		projStop, err := reg.Lifecycle.StopProjectProcess(projectID, handle, TerminationStoppedByUser)
		testutil.FailErr(t, "StopProjectProcess", err)
		if !projStop.Running || projStop.Liveness != api.JobLivenessUnknown {
			t.Fatalf("StopProjectProcess = %+v, want running=true liveness=unknown", projStop)
		}
		listed := reg.Output.List(t.Context(), sessionID)
		if len(listed) != 1 || !listed[0].Running || listed[0].Liveness != api.JobLivenessUnknown {
			t.Fatalf("List = %+v, want 1 running unknown process", listed)
		}
		outRes, err := reg.Output.ReadOutput(t.Context(), sessionID, handle)
		testutil.FailErr(t, "ReadOutput", err)
		if !outRes.Running || outRes.Liveness != api.JobLivenessUnknown {
			t.Fatalf("ReadOutput = %+v, want running=true liveness=unknown", outRes)
		}
		projRows, _ := reg.ListProjectBackground(t.Context(), projectID)
		if len(projRows) != 1 || !projRows[0].Running || projRows[0].Liveness != api.JobLivenessUnknown {
			t.Fatalf("ListProjectBackground = %+v, want 1 running unknown row", projRows)
		}
		mu.Lock()
		if len(procEvents) != 1 || procEvents[0].Stream != "status" || !procEvents[0].Running || procEvents[0].Liveness != api.JobLivenessUnknown {
			mu.Unlock()
			t.Fatalf("process events = %+v, want 1 status event with running=true liveness=unknown", procEvents)
		}
		if len(projEvents) != 1 || projEvents[0].Action != "liveness_changed" || !projEvents[0].Running || projEvents[0].Liveness != api.JobLivenessUnknown {
			mu.Unlock()
			t.Fatalf("project events = %+v, want 1 liveness_changed event with running=true liveness=unknown", projEvents)
		}
		mu.Unlock()

		// Once the leader actually exits, ordinary ended state applies.
		release()
		synctest.Wait()
		listed = reg.Output.List(t.Context(), sessionID)
		if len(listed) != 1 || listed[0].Running || listed[0].Liveness != "" || listed[0].ExitCode == nil {
			t.Fatalf("List after exit = %+v, want ended process with cleared liveness", listed)
		}
		mu.Lock()
		defer mu.Unlock()
		if len(procEvents) != 2 || procEvents[1].Stream != "exit" || procEvents[1].Running || procEvents[1].Liveness != "" {
			t.Fatalf("process events after exit = %+v, want exit event with running=false", procEvents)
		}
		if len(projEvents) != 2 || projEvents[1].Action != "ended" || projEvents[1].Running || projEvents[1].Liveness != "" {
			t.Fatalf("project events after exit = %+v, want ended event with running=false", projEvents)
		}
	})
}

func TestUnconfirmedPTYClosePreservesSettlementAcrossDelayedProjectHook(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var (
			mu          sync.Mutex
			procEvents  []api.BackgroundProcessEvent
			projEvents  []api.ProjectBackgroundEvent
			livenessHit = make(chan struct{})
			unblockProj = make(chan struct{})
			exitSent    = make(chan struct{})
		)
		reg := NewRegistry(DefaultConfig(), Hooks{
			Publish: func(_ context.Context, _, _ string, ev api.BackgroundProcessEvent) {
				mu.Lock()
				procEvents = append(procEvents, ev)
				mu.Unlock()
				if ev.Stream == "exit" {
					close(exitSent)
				}
			},
			PublishProject: func(_ context.Context, ev api.ProjectBackgroundEvent) {
				if ev.Action == "liveness_changed" {
					close(livenessHit)
					<-unblockProj
				}
				mu.Lock()
				projEvents = append(projEvents, ev)
				mu.Unlock()
			},
		})
		reg.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
		const (
			projectID = "proj-overlap"
			sessionID = "sess-overlap"
			handle    = "pty-overlap"
		)
		pty := &unconfirmedStopPTY{release: make(chan struct{})}
		proc := &Process{
			Handle:              handle,
			ProjectID:           projectID,
			SessionID:           sessionID,
			RootSessionID:       sessionID,
			kind:                processKindPTY,
			mode:                JobModeBackground,
			running:             true,
			processRuntimeState: processRuntimeState{done: make(chan struct{})},
			processIOState: processIOState{
				buffer:        testBuffer(DefaultRingBufferBytes),
				pty:           pty,
				ptyOutputDone: make(chan struct{}),
				eventCtx:      t.Context(),
				screen:        newPTYScreen(80, 24),
			},
		}
		reg.jobs.mu.Lock()
		reg.jobs.sessions[sessionID] = map[string]*Process{handle: proc}
		_, _ = reg.jobs.indexProjectProcessLocked(proc)
		reg.jobs.mu.Unlock()
		go reg.Terminal.waitPTY(t.Context(), proc)
		var releaseOnce sync.Once
		release := func() {
			releaseOnce.Do(func() {
				close(pty.release)
				close(proc.ptyOutputDone)
			})
		}
		defer release()

		closeDone := make(chan struct{})
		go func() {
			defer close(closeDone)
			_, _ = reg.Terminal.ClosePTY(sessionID, handle)
		}()
		<-livenessHit
		// Let waitPTY observe exit and publish "exit" while PublishProject is still delayed.
		release()
		<-exitSent
		close(unblockProj)
		<-closeDone
		synctest.Wait()

		mu.Lock()
		defer mu.Unlock()
		if len(procEvents) != 1 || procEvents[0].Stream != "exit" || procEvents[0].Running {
			t.Fatalf("process events = %+v, want only settled exit event (no stale status after exit)", procEvents)
		}
		if len(projEvents) != 2 || projEvents[0].Action != "ended" || projEvents[1].Action != "liveness_changed" || projEvents[0].Revision <= projEvents[1].Revision {
			t.Fatalf("project events = %+v, want ended with higher revision than delayed liveness_changed", projEvents)
		}
	})
}

type leftoverPTY struct{ exitedPTY }

func (leftoverPTY) Close() error { return exec.ErrStopIncomplete }

func TestPTYCloseReportsWhatTheStopLeftRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reg := NewRegistry(DefaultConfig(), Hooks{})
		reg.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
		proc := &Process{
			Handle: "pty-1", SessionID: "sess-leftover", RootSessionID: "sess-leftover",
			kind: processKindPTY, mode: JobModeBackground, running: true,
			processRuntimeState: processRuntimeState{done: make(chan struct{})},
			processIOState: processIOState{
				buffer: newRingBuffer(DefaultRingBufferBytes, &outputSequence{}, func() time.Duration { return 0 }), pty: leftoverPTY{},
				ptyOutputDone: make(chan struct{}), screen: newPTYScreen(80, 24),
			},
		}
		reg.jobs.sessions[proc.SessionID] = map[string]*Process{proc.Handle: proc}
		close(proc.ptyOutputDone)
		go reg.Terminal.waitPTY(t.Context(), proc)
		synctest.Wait()
		closed, err := reg.Terminal.ClosePTY(proc.SessionID, proc.Handle)
		testutil.FailErr(t, "close the terminal", err)
		if closed.Failure == nil || closed.Failure.Detail != exec.ErrStopIncomplete.Error() {
			t.Fatalf("close reported %+v, want what is left running", closed.Failure)
		}
	})
}

type capturePTY struct {
	exec.PTY
	wait chan struct{}
	stop sync.Once
}

func (p *capturePTY) Wait() error {
	<-p.wait
	return errors.New("terminal failed")
}

func (p *capturePTY) Close() error {
	p.stop.Do(func() { close(p.wait) })
	return nil
}

func TestSealedCaptureTimeoutDependsOnWhichEventWon(t *testing.T) {
	for _, timeout := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			reg := NewRegistry(DefaultConfig(), Hooks{})
			reg.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
			pty := &capturePTY{wait: make(chan struct{})}
			proc := &Process{
				Handle: "held", SessionID: "session", kind: processKindPTY, running: true, silent: true,
				processRuntimeState: processRuntimeState{done: make(chan struct{})},
				processIOState: processIOState{
					buffer: testBuffer(DefaultRingBufferBytes), pty: pty,
					ptyOutputDone: make(chan struct{}), screen: newPTYScreen(80, 24),
				},
			}
			reg.jobs.sessions[proc.SessionID] = map[string]*Process{proc.Handle: proc}
			if !timeout {
				testutil.FailErr(t, "exit before drain", pty.Close())
			}
			go reg.Terminal.waitPTY(t.Context(), proc)
			synctest.Wait()
			go func() {
				// Hold the final read across both the budget and the pre-stop screen.
				if timeout {
					time.Sleep(3 * DefaultPTYIdle)
				} else {
					time.Sleep(3 * time.Second)
					proc.screen.Write([]byte("final output\r\n"))
				}
				close(proc.ptyOutputDone)
			}()
			got, err := reg.Terminal.finishPTYCapture(t.Context(), proc.SessionID, proc.Handle, DefaultPTYIdle)
			testutil.FailErr(t, "finish capture", err)
			if got.TimedOut != timeout || got.ExitCode != -1 || !timeout && !strings.Contains(strings.Join(got.Screen.Lines, "\n"), "final output") {
				t.Fatalf("timeout=%t: %+v", timeout, got)
			}
		})
	}
}
