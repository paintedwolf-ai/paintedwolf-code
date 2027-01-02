package bgprocess

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/indexwatch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

type controlledDrainJob struct {
	handle   string
	canceled chan struct{}
	release  func()
}

func awaitDrainSignal(t *testing.T, step string, signal <-chan struct{}) {
	t.Helper()
	testutil.AwaitClosed(t, step, signal)
}

func startControlledDrainJob(t *testing.T, registry *Registry, session, project string) controlledDrainJob {
	t.Helper()
	started, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once sync.Once
	finish := func() { once.Do(func() { close(release) }) }
	t.Cleanup(finish)
	handle, err := registry.StartProgram(t.Context(), ProgramJobSpec{
		SessionID: session, ProjectID: project, CommandLine: "owned controlled job",
		Run: func(ctx context.Context, _, _ io.Writer) (ProgramJobResult, error) {
			close(started)
			<-ctx.Done()
			close(canceled)
			<-release
			return ProgramJobResult{ExitCode: 130}, ctx.Err()
		},
	})
	testutil.FailErr(t, "start actual controlled program job", err)
	awaitDrainSignal(t, "actual job start", started)
	return controlledDrainJob{handle: handle, canceled: canceled, release: finish}
}

func assertDrainPending(t *testing.T, result <-chan error) {
	t.Helper()
	select {
	case err := <-result:
		t.Fatalf("disposal returned before physical job exit: %v", err)
	case <-time.After(25 * time.Millisecond):
	}
}

func assertDrainAdmissionSealed(t *testing.T, registry *Registry, session string) {
	t.Helper()
	binary, err := os.Executable()
	testutil.FailErr(t, "locate admission fixture binary", err)
	request := hostcmd.Request{Launch: lycexec.HostLaunch("drain admission fixture"), ProjectDir: t.TempDir(),
		Stages: []lycexec.Stage{{Name: binary, Args: []string{"-test.run=^$"}}}}
	checks := map[string]func() error{
		"program": func() error {
			_, err := registry.StartProgram(t.Context(), ProgramJobSpec{SessionID: session,
				Run: func(context.Context, io.Writer, io.Writer) (ProgramJobResult, error) {
					t.Error("closed program admission executed a body")
					return ProgramJobResult{}, nil
				}})
			return err
		},
		"pipeline": func() error {
			_, err := registry.StartPipeline(t.Context(), PipelineSpec{SessionID: session, Request: request,
				Runner: hostcmd.NewRunner(), Mode: JobModeBackground})
			return err
		},
		"PTY": func() error {
			_, err := registry.Terminal.StartPTY(t.Context(), session, session, "project", request,
				hostcmd.NewRunner(), lycexec.WinSize{}, confine.SpawnFacts{})
			return err
		},
	}
	for name, start := range checks {
		if err := start(); !errors.Is(err, ErrRegistryClosed) {
			t.Fatalf("%s admission while drain pending = %v", name, err)
		}
	}
}

func TestDisposeSessionRetryWaitsForPhysicalJobs(t *testing.T) {
	registry := NewRegistry(Config{MaxBackground: 1}, Hooks{})
	t.Cleanup(func() { _ = registry.Lifecycle.Close(context.Background()) })
	owned := startControlledDrainJob(t, registry, "owned", "project")
	sibling := startControlledDrainJob(t, registry, "sibling", "project")
	dir := t.TempDir()
	gittest.Init(t, dir)
	testutil.FailErr(t, "write indexed fixture", os.WriteFile(filepath.Join(dir, "file"), []byte("retained"), 0600))
	gittest.CommitAll(t, dir, "Capture fixture")
	capture := indexwatch.Take(dir)
	t.Cleanup(capture.Release)
	if !capture.Active() {
		t.Fatal("actual index capture was not created")
	}
	registry.Lifecycle.WatchIndex("owned", owned.handle, capture)
	proc, err := registry.jobs.lookup("owned", owned.handle)
	testutil.FailErr(t, "resolve original physical job", err)
	registry.jobs.mu.Lock()
	proc.boundary.HostExecution = true
	registry.jobs.mu.Unlock()
	short, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := registry.Lifecycle.DisposeSession(short, "owned", TerminationChatDeleted); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("initial disposal = %v", err)
	}
	awaitDrainSignal(t, "owned cancellation acknowledged", owned.canceled)
	if _, err := registry.CommandLine("owned", owned.handle); !errors.Is(err, ErrProcessNotFound) || len(registry.Output.List(t.Context(), "owned")) != 0 {
		t.Fatal("disposing handles remained publicly addressable")
	}
	if !registry.HasRunningHandles("owned", []string{owned.handle}) || !capture.Active() {
		t.Fatal("timeout released physical job or index custody")
	}
	registry.jobs.mu.Lock()
	count := registry.jobs.countRunningBackgroundLocked("owned")
	capacity := registry.jobs.backgroundCapacityErrorLocked("owned")
	registry.jobs.mu.Unlock()
	if count != 1 || len(capacity.CommandHandles) != 1 || capacity.CommandHandles[0] != owned.handle {
		t.Fatal("hidden live job stopped counting against capacity")
	}
	if protection := registry.ActiveExecutionJobs("owned"); len(protection) != 1 || protection[0].Handle != owned.handle {
		t.Fatal("timeout released exceptional execution protection")
	}
	assertDrainAdmissionSealed(t, registry, "owned")
	select {
	case <-sibling.canceled:
		t.Fatal("session disposal canceled its sibling")
	default:
	}
	if !registry.HasRunning("sibling") {
		t.Fatal("sibling physical ownership disappeared")
	}
	onExit := make(chan struct{})
	registry.Lifecycle.OnExit("owned", owned.handle, func() { close(onExit) })
	long := t.Context()
	retry := make(chan error, 1)
	go func() { retry <- registry.Lifecycle.DisposeSession(long, "owned", TerminationChatDeleted) }()
	assertDrainPending(t, retry)
	select {
	case <-onExit:
		t.Fatal("hidden live job ran its exit callback early")
	default:
	}
	owned.release()
	testutil.FailErr(t, "retry actual physical drain", testutil.Receive(t, "retry completion", retry))
	awaitDrainSignal(t, "actual job exit callback", onExit)
	if capture.Active() || registry.HasRunning("owned") {
		t.Fatal("completed disposal retained physical resources")
	}
	registry.jobs.mu.Lock()
	retained := registry.jobs.drains["owned"]
	registry.jobs.mu.Unlock()
	if retained != nil {
		t.Fatal("completed drain retained a session tombstone")
	}
	_, err = registry.StartProgram(t.Context(), ProgramJobSpec{SessionID: "owned", Run: func(context.Context, io.Writer, io.Writer) (ProgramJobResult, error) { return ProgramJobResult{}, nil }})
	testutil.FailErr(t, "new admission after completed physical disposal", err)
}

// A disposed chat, project or registry sends no more notices about dropped jobs.
func TestDisposalJoinsDroppedJobNotices(t *testing.T) {
	disposals := map[string]func(context.Context, *Registry) error{
		"registry": func(ctx context.Context, registry *Registry) error { return registry.Lifecycle.Close(ctx) },
		"chat": func(ctx context.Context, registry *Registry) error {
			return registry.Lifecycle.DisposeSession(ctx, "owned", TerminationChatDeleted)
		},
		"project": func(ctx context.Context, registry *Registry) error {
			return registry.Lifecycle.DisposeProject(ctx, "project", TerminationProjectDeleted)
		},
	}
	for name, dispose := range disposals {
		for _, dropped := range []string{"before disposal", "by disposal"} {
			t.Run(name+" "+dropped, func(t *testing.T) {
				registry := NewRegistry(Config{}, Hooks{})
				t.Cleanup(func() { _ = registry.Lifecycle.Close(context.Background()) })
				deliver := make(chan struct{})
				release := sync.OnceFunc(func() { close(deliver) })
				t.Cleanup(release)
				var delivered atomic.Int64
				registry.jobs.onHandleEvicted = func(string, string) {
					<-deliver
					delivered.Add(1)
				}
				job := startControlledDrainJob(t, registry, "owned", "project")
				proc, err := registry.jobs.lookup("owned", job.handle)
				testutil.FailErr(t, "resolve job", err)
				job.release()
				registry.Lifecycle.killProcess(proc, TerminationStoppedByUser)
				awaitDrainSignal(t, "job exit", proc.done)
				if dropped == "before disposal" {
					registry.jobs.mu.Lock()
					registry.jobs.maxRecent = 0
					registry.jobs.pruneCompletedLocked("owned")
					registry.jobs.mu.Unlock()
				}

				left, leave := context.WithCancel(t.Context())
				leave()
				if err := dispose(left, registry); !errors.Is(err, context.Canceled) {
					t.Errorf("disposal during the notice = %v, want it to wait until its caller leaves", err)
				}
				release()
				testutil.FailErr(t, "dispose", dispose(t.Context(), registry))
				if delivered.Load() != 1 {
					t.Fatalf("%d notices had ended when disposal did, want 1", delivered.Load())
				}
			})
		}
	}
}

func TestCloseRetryJoinsPendingSessionDrains(t *testing.T) {
	registry := NewRegistry(Config{}, Hooks{})
	t.Cleanup(func() { _ = registry.Lifecycle.Close(context.Background()) })
	first := startControlledDrainJob(t, registry, "first", "project")
	second := startControlledDrainJob(t, registry, "second", "project")
	short, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := registry.Lifecycle.DisposeSession(short, "first", TerminationChatDeleted); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("first session disposal = %v", err)
	}
	shortClose, stopClose := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer stopClose()
	if err := registry.Lifecycle.Close(shortClose); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("initial global close = %v", err)
	}
	awaitDrainSignal(t, "first cancellation", first.canceled)
	awaitDrainSignal(t, "second cancellation", second.canceled)
	assertDrainAdmissionSealed(t, registry, "third")
	long := t.Context()
	retry := make(chan error, 1)
	go func() { retry <- registry.Lifecycle.Close(long) }()
	assertDrainPending(t, retry)
	first.release()
	assertDrainPending(t, retry)
	if !registry.HasRunning("second") {
		t.Fatal("global retry discarded the remaining physical job")
	}
	second.release()
	testutil.FailErr(t, "global close retry", testutil.Receive(t, "global drain completion", retry))
	if registry.HasRunning("first") || registry.HasRunning("second") {
		t.Fatal("global close returned before physical completion")
	}
	assertDrainAdmissionSealed(t, registry, "third")
	registry.jobs.mu.Lock()
	pending := len(registry.jobs.drains)
	registry.jobs.mu.Unlock()
	if pending != 0 {
		t.Fatal("finished global close retained drain records")
	}
}

func TestDisposeProjectCanceledWaitRetainsPhysicalDrain(t *testing.T) {
	registry := NewRegistry(Config{}, Hooks{})
	t.Cleanup(func() { _ = registry.Lifecycle.Close(context.Background()) })
	owned := startControlledDrainJob(t, registry, "owned", "target")
	sibling := startControlledDrainJob(t, registry, "sibling", "other")
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	err := registry.Lifecycle.DisposeProject(canceled, "target", TerminationProjectDeleted)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled project wait = %v", err)
	}
	awaitDrainSignal(t, "project cancellation", owned.canceled)
	if !registry.HasRunningHandles("owned", []string{owned.handle}) {
		t.Fatal("canceled wait lost physical job custody")
	}
	binary, err := os.Executable()
	testutil.FailErr(t, "locate launch fixture", err)
	request := hostcmd.Request{Launch: lycexec.HostLaunch("project admission invariant"), ProjectDir: t.TempDir(),
		Stages: []lycexec.Stage{{Name: binary, Args: []string{"-test.run=^$"}}}}
	starts := map[string]func() error{
		"program": func() error {
			_, err := registry.StartProgram(t.Context(), ProgramJobSpec{SessionID: "new", ProjectID: "target", Run: func(context.Context, io.Writer, io.Writer) (ProgramJobResult, error) {
				t.Error("project admitted a job during its physical drain")
				return ProgramJobResult{}, nil
			}})
			return err
		},
		"pipeline": func() error {
			_, err := registry.StartPipeline(t.Context(), PipelineSpec{SessionID: "new", ProjectID: "target", Request: request, Runner: hostcmd.NewRunner(), Mode: JobModeBackground})
			return err
		},
		"awaited pipeline": func() error {
			_, err := registry.StartPipeline(t.Context(), PipelineSpec{SessionID: "new", ProjectID: "target", Request: request, Runner: hostcmd.NewRunner(), Mode: JobModeAwaited})
			return err
		},
		"PTY": func() error {
			_, err := registry.Terminal.StartPTY(t.Context(), "new", "new", "target", request, hostcmd.NewRunner(), lycexec.WinSize{}, confine.SpawnFacts{})
			return err
		},
	}
	for name, start := range starts {
		if err := start(); !errors.Is(err, ErrTeardownInProgress) {
			t.Fatalf("%s admission during physical project drain = %v", name, err)
		}
	}
	select {
	case <-sibling.canceled:
		t.Fatal("project disposal canceled another project")
	default:
	}
	owned.release()
	testutil.FailErr(t, "retry project physical drain", registry.Lifecycle.DisposeProject(t.Context(), "target", TerminationProjectDeleted))
	if registry.HasRunning("owned") || !registry.HasRunning("sibling") {
		t.Fatal("project drain settled the wrong job set")
	}
}

func TestBeginSessionDeletionSeesAdmittedCommandBeforeProjectIndex(t *testing.T) {
	reg := NewRegistry(Config{}, Hooks{})
	t.Cleanup(func() { _ = reg.Lifecycle.Close(context.Background()) })

	proc := &Process{
		Handle:              "admitted-unindexed",
		SessionID:           "chat-admit",
		RootSessionID:       "chat-admit",
		ProjectID:           "proj-admit",
		running:             true,
		mode:                JobModeBackground,
		kind:                processKindProgram,
		processRuntimeState: processRuntimeState{done: make(chan struct{})},
		processIOState:      processIOState{buffer: reg.Output.newBuffer("chat-admit")},
	}
	t.Cleanup(func() {
		reg.jobs.mu.Lock()
		proc.running = false
		close(proc.done)
		reg.jobs.mu.Unlock()
	})
	testutil.FailErr(t, "place admitted process", reg.jobs.place(proc, "", func() error { return nil }))

	release, err := reg.BeginSessionDeletion([]string{"chat-admit"}, true, nil)
	if !errors.Is(err, ErrSessionBackgroundChanged) {
		if release != nil {
			release()
		}
		t.Fatalf("BeginSessionDeletion before project index error = %v, want ErrSessionBackgroundChanged", err)
	}
}

func TestWithDefaultCloseTimeoutBoundsOnlyUnboundedContexts(t *testing.T) {
	t.Run("no_deadline_bounded", func(t *testing.T) {
		before := time.Now()
		ctx, cancel := withDefaultCloseTimeout(context.Background())
		defer cancel()
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Fatal("unbounded context was not given a default close deadline")
		}
		remaining := time.Until(deadline)
		if remaining <= 0 || deadline.After(before.Add(processCloseTimeout+time.Second)) {
			t.Fatalf("default close deadline = %v (remaining %v), want within %v", deadline, remaining, processCloseTimeout)
		}
	})

	t.Run("longer_caller_deadline_preserved", func(t *testing.T) {
		want := time.Now().Add(processCloseTimeout + time.Minute)
		parent, parentCancel := context.WithDeadline(context.Background(), want)
		defer parentCancel()
		ctx, cancel := withDefaultCloseTimeout(parent)
		defer cancel()
		got, ok := ctx.Deadline()
		if !ok || !got.Equal(want) {
			t.Fatalf("caller deadline = %v (ok=%v), want preserved %v", got, ok, want)
		}
	})
}

// A silent job goes once it has settled, also when its caller stopped waiting at
// that moment. One that still runs stays for the next caller.
func TestASettledSilentJobGoesWhateverItsCallerDoes(t *testing.T) {
	for _, settled := range []bool{true, false} {
		registry := NewRegistry(DefaultConfig(), Hooks{})
		proc := &Process{Handle: "job", SessionID: "chat", silent: true, mode: JobModeAwaited, buffer: registry.Output.newBuffer("chat")}
		proc.done = make(chan struct{})
		if settled {
			close(proc.done)
		}
		registry.jobs.sessions["chat"] = map[string]*Process{"job": proc}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := registry.Lifecycle.DisposeAwaitedSession(ctx, "chat", TerminationStoppedByUser)
		if kept := len(registry.jobs.sessions["chat"]) > 0; kept == settled || (err == nil) != settled {
			t.Errorf("settled %t: the call returned %v and kept the job: %t", settled, err, kept)
		}
	}
}

// A stopped host cannot answer the watch query that a dropped job asks for.
func TestDroppedJobsReachOutputWatchesOnlyWhileTheHostRuns(t *testing.T) {
	for name, want := range map[string]int64{"running": 1, "stopped": 0} {
		t.Run(name, func(t *testing.T) {
			registry := NewRegistry(Config{}, Hooks{})
			t.Cleanup(func() { _ = registry.Lifecycle.Close(context.Background()) })
			host, stop := context.WithCancel(t.Context())
			defer stop()
			var dropped atomic.Int64
			registry.Output.SetWatchOutputHook(host, func(ctx context.Context, _, _ string) {
				if ctx == host {
					dropped.Add(1)
				}
			})
			job := startControlledDrainJob(t, registry, "owned", "project")
			proc, err := registry.jobs.lookup("owned", job.handle)
			testutil.FailErr(t, "resolve job", err)
			job.release()
			registry.Lifecycle.killProcess(proc, TerminationStoppedByUser)
			awaitDrainSignal(t, "job exit", proc.done)
			if name == "stopped" {
				stop()
			}
			testutil.FailErr(t, "close jobs", registry.Lifecycle.Close(t.Context()))
			if got := dropped.Load(); got != want {
				t.Fatalf("dropped jobs reported = %d, want %d", got, want)
			}
		})
	}
}
