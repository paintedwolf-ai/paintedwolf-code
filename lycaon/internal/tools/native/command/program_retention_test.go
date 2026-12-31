package command

import (
	"context"
	"errors"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestProgramSessionDisposalDrainsAndRefusesRetainedAdmission(t *testing.T) {
	ctx := t.Context()
	registry := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	t.Cleanup(func() { _ = registry.Lifecycle.Close(context.Background()) })
	supervisor := &ProgramSupervisor{Background: registry}
	jobs := supervisor.Jobs("owned", "project")
	sibling := supervisor.Jobs("sibling", "project")
	admitted, err := jobs.BeginProgram(ctx, ProgramJobOrigin{Tool: "command", ToolCallID: "call", RootSessionID: jobs.SessionID})
	testutil.FailErr(t, "admit actual session owner", err)
	root := toolcontract.OperationInvocation{SessionID: "owned", Identity: toolcontract.ExecutionIdentity{ProgramID: "program", ExecutionID: "root"}}
	var retained context.Context
	var handle string
	_, err = supervisor.RunProgram(admitted, root, func(runCtx context.Context) (toolcontract.ProducerResult, error) {
		retained = runCtx
		var startErr error
		handle, startErr = startJob(runCtx, supervisor, root, func(jobCtx context.Context, _ string, _ commandprogram.Streams) (toolcontract.ProducerResult, error) {
			noteJobNative(jobCtx, []string{"controlled native fixture"})
			<-jobCtx.Done()
			return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted}, jobCtx.Err()
		})
		return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted}, startErr
	})
	testutil.FailErr(t, "register actual held job", err)
	handle, err = jobs.Resolve(handle)
	testutil.FailErr(t, "resolve held job public identity", err)
	// Opening another program retains a live job and its shell number.
	_, err = jobs.BeginProgram(ctx, ProgramJobOrigin{Tool: "command", ToolCallID: "call", RootSessionID: jobs.SessionID})
	testutil.FailErr(t, "prune prior program outcomes", err)
	if current, err := jobs.Resolve("%1"); err != nil || current != handle {
		t.Fatalf("active job lost on admission: %q, %v", current, err)
	}
	settled := make(chan bool, 1)
	supervisor.AfterJobs("program", func(stopped bool) { settled <- stopped })
	testutil.FailErr(t, "dispose actual job owner", supervisor.DisposeSession(ctx, "owned"))
	if !testutil.Receive(t, "stopped program settlement", settled) || registry.HasRunning("owned") {
		t.Fatal("disposal did not drain and settle the held job")
	}
	if _, err := startJob(retained, supervisor, root, func(context.Context, string, commandprogram.Streams) (toolcontract.ProducerResult, error) {
		t.Error("retained child reached its owner after disposal")
		return toolcontract.ProducerResult{}, nil
	}); !errors.Is(err, ErrProgramStopped) {
		t.Fatalf("late child admission = %v", err)
	}
	if _, err := jobs.BeginProgram(ctx, ProgramJobOrigin{Tool: "command", ToolCallID: "call", RootSessionID: jobs.SessionID}); !errors.Is(err, ErrProgramStopped) {
		t.Fatalf("retained session owner reopened: %v", err)
	}
	root.Identity.ProgramID = "late-program"
	if result, err := supervisor.RunProgram(admitted, root, func(context.Context) (toolcontract.ProducerResult, error) {
		t.Error("pre-disposal admission reopened after index removal")
		return toolcontract.ProducerResult{}, nil
	}); !errors.Is(err, ErrProgramStopped) || result.Terminal != toolcontract.ProducerInterrupted || result.Status != 130 || result.StopCode.IsZero() {
		t.Fatalf("stale admission token = %v, result=%+v", err, result)
	}
	if len(supervisor.sessions) != 1 || supervisor.sessions["sibling"] != sibling || len(supervisor.programs) != 0 {
		t.Fatal("disposal retained owned state or disturbed sibling state")
	}
	if _, err := sibling.BeginProgram(ctx, ProgramJobOrigin{Tool: "command", ToolCallID: "call", RootSessionID: sibling.SessionID}); err != nil {
		t.Fatalf("sibling admission was closed: %v", err)
	}
}

func TestProgramRetainsFinishedRawHandleUntilRegistryEviction(t *testing.T) {
	ctx := t.Context()
	registry := bgprocess.NewRegistry(bgprocess.Config{MaxBackground: 1, MaxRecent: 1}, bgprocess.Hooks{})
	t.Cleanup(func() { _ = registry.Lifecycle.Close(context.Background()) })
	supervisor := &ProgramSupervisor{Background: registry}
	jobs := supervisor.Jobs("session", "project")
	start := func(id string, status int) string {
		t.Helper()
		admitted, err := jobs.BeginProgram(ctx, ProgramJobOrigin{Tool: "command", ToolCallID: "call", RootSessionID: jobs.SessionID})
		testutil.FailErr(t, "begin next program", err)
		root := toolcontract.OperationInvocation{SessionID: "session", Identity: toolcontract.ExecutionIdentity{ProgramID: id, ExecutionID: id}}
		var handle string
		_, err = supervisor.RunProgram(admitted, root, func(runCtx context.Context) (toolcontract.ProducerResult, error) {
			var startErr error
			handle, startErr = startJob(runCtx, supervisor, root, func(context.Context, string, commandprogram.Streams) (toolcontract.ProducerResult, error) {
				return toolcontract.ProducerResult{Status: status, Terminal: toolcontract.ProducerCompleted}, nil
			})
			return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted}, startErr
		})
		testutil.FailErr(t, "start real completed job", err)
		handle, err = jobs.Resolve(handle)
		testutil.FailErr(t, "resolve completed job public identity", err)
		supervisor.AfterJobs(id, func(bool) {})
		if _, _, err := registry.Lifecycle.Wait(ctx, "session", handle); err != nil {
			t.Fatalf("await real job: %v", err)
		}
		return handle
	}
	first := start("first", 23)
	_, err := jobs.BeginProgram(ctx, ProgramJobOrigin{Tool: "command", ToolCallID: "call", RootSessionID: jobs.SessionID})
	testutil.FailErr(t, "begin foreground after job exit", err)
	result, err := jobs.Wait(ctx, first, nil, "wait")
	testutil.FailErr(t, "wait completed raw handle across programs", err)
	if _, err := jobs.Resolve("%1"); result.Status != 23 || err == nil {
		t.Fatalf("raw-handle result=%+v number lookup=%v", result, err)
	}
	second := start("second", 42)
	_, err = jobs.BeginProgram(ctx, ProgramJobOrigin{Tool: "command", ToolCallID: "call", RootSessionID: jobs.SessionID})
	testutil.FailErr(t, "prune actual evicted history", err)
	if _, err := jobs.Resolve(first); err == nil {
		t.Fatal("evicted registry handle retained outcome authority")
	}
	result, err = jobs.Wait(ctx, second, nil, "wait")
	testutil.FailErr(t, "wait newest retained raw handle", err)
	if result.Status != 42 || len(jobs.started) != 1 {
		t.Fatalf("bounded retained results=%v latest=%+v", jobs.started, result)
	}
}

func awaitProgramDrainSignal(t *testing.T, step string, signal <-chan struct{}) {
	t.Helper()
	testutil.AwaitClosed(t, step, signal)
}

func TestProgramSessionDisposalRetryWaitsForHeldJob(t *testing.T) {
	registry := bgprocess.NewRegistry(bgprocess.Config{MaxBackground: 1}, bgprocess.Hooks{})
	t.Cleanup(func() { _ = registry.Lifecycle.Close(context.Background()) })
	supervisor := &ProgramSupervisor{Background: registry}
	jobs := supervisor.Jobs("owned", "project")
	sibling := supervisor.Jobs("sibling", "project")
	admitted, err := jobs.BeginProgram(t.Context(), ProgramJobOrigin{Tool: "command", ToolCallID: "call", RootSessionID: jobs.SessionID})
	testutil.FailErr(t, "admit original session owner", err)
	started, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once sync.Once
	finish := func() { once.Do(func() { close(release) }) }
	t.Cleanup(finish)
	root := toolcontract.OperationInvocation{SessionID: "owned", Identity: toolcontract.ExecutionIdentity{ProgramID: "retry-program", ExecutionID: "root"}}
	_, err = supervisor.RunProgram(admitted, root, func(runCtx context.Context) (toolcontract.ProducerResult, error) {
		_, startErr := startJob(runCtx, supervisor, root, func(jobCtx context.Context, _ string, _ commandprogram.Streams) (toolcontract.ProducerResult, error) {
			noteJobNative(jobCtx, []string{"controlled native fixture"})
			close(started)
			<-jobCtx.Done()
			close(canceled)
			<-release
			return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted}, jobCtx.Err()
		})
		return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted}, startErr
	})
	testutil.FailErr(t, "start actual held program job", err)
	awaitProgramDrainSignal(t, "actual job running", started)
	settled := make(chan bool, 1)
	supervisor.AfterJobs(root.Identity.ProgramID, func(stopped bool) { settled <- stopped })
	short, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := supervisor.DisposeSession(short, "owned"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("initial program disposal = %v", err)
	}
	awaitProgramDrainSignal(t, "held job cancellation", canceled)
	if _, err := jobs.BeginProgram(t.Context(), ProgramJobOrigin{Tool: "command", ToolCallID: "call", RootSessionID: jobs.SessionID}); !errors.Is(err, ErrProgramStopped) {
		t.Fatalf("timed-out disposal reopened retained owner: %v", err)
	}
	if _, err := sibling.BeginProgram(t.Context(), ProgramJobOrigin{Tool: "command", ToolCallID: "call", RootSessionID: sibling.SessionID}); err != nil {
		t.Fatalf("owned disposal closed sibling admission: %v", err)
	}
	long := t.Context()
	retry := make(chan error, 1)
	go func() { retry <- supervisor.DisposeSession(long, "owned") }()
	select {
	case err := <-retry:
		t.Fatalf("program disposal retry ignored its live held job: %v", err)
	case <-time.After(25 * time.Millisecond):
	}
	select {
	case <-settled:
		t.Fatal("program settled before its held job exited")
	default:
	}
	finish()
	testutil.FailErr(t, "retry retained owner disposal", testutil.Receive(t, "actual retry completion", retry))
	if !testutil.Receive(t, "stopped program settlement", settled) || registry.HasRunning("owned") {
		t.Fatal("retry did not join and settle the actual stopped job")
	}
	if supervisor.sessions["owned"] != nil || supervisor.sessions["sibling"] != sibling {
		t.Fatal("retry retained the disposed owner or disturbed sibling state")
	}
}

func TestProgramJobsKeepOriginAcrossLaterAdmission(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	completed := make(chan bgprocess.Completion, 1)
	registry := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{Complete: func(_ context.Context, result bgprocess.Completion) { completed <- result }})
	t.Cleanup(func() { _ = registry.Lifecycle.Close(context.Background()) })
	supervisor := &ProgramSupervisor{Background: registry}
	jobs := supervisor.Jobs("child", "project")
	first, err := jobs.BeginProgram(ctx, ProgramJobOrigin{Tool: "verify", ToolCallID: "first-call", RootSessionID: "root"})
	testutil.FailErr(t, "bind first program", err)
	_, err = jobs.BeginProgram(ctx, ProgramJobOrigin{Tool: "command", ToolCallID: "second-call", RootSessionID: "other-root"})
	testutil.FailErr(t, "bind later program", err)
	root := toolcontract.OperationInvocation{SessionID: "child", Identity: toolcontract.ExecutionIdentity{ProgramID: "first-program", ExecutionID: "root"}}
	_, err = supervisor.RunProgram(first, root, func(runCtx context.Context) (toolcontract.ProducerResult, error) {
		_, startErr := startJob(runCtx, supervisor, root, func(context.Context, string, commandprogram.Streams) (toolcontract.ProducerResult, error) {
			return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted}, nil
		})
		return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted}, startErr
	})
	testutil.FailErr(t, "start first program job", err)
	select {
	case result := <-completed:
		if result.OriginTool != "verify" || result.ToolCallID != "first-call" {
			t.Fatalf("origin replaced by later admission: %+v", result)
		}
	case <-ctx.Done():
		t.Fatal("job did not complete")
	}
}

// startJob starts a supervised job and returns the ID $! would name.
func startJob(ctx context.Context, s *ProgramSupervisor, root toolcontract.OperationInvocation, run func(context.Context, string, commandprogram.Streams) (toolcontract.ProducerResult, error)) (string, error) {
	started, err := s.StartJob(ctx, root, "background job", nil, run)
	return started.ID, err
}

type joinRegistrar struct {
	DerivedWatchRegistrar
	err error
}

func (r *joinRegistrar) ReconcileShellJoin(context.Context, tools.ToolContext, string) error {
	return r.err
}

func TestShellJoinPreservesDeliveryUntilWaitAndWatchSucceed(t *testing.T) {
	publishing, release := make(chan struct{}), make(chan struct{})
	registry := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{
		Complete: func(context.Context, bgprocess.Completion) {
			close(publishing)
			<-release
		},
	})
	t.Cleanup(func() { _ = registry.Lifecycle.Close(context.Background()) })
	resume := sync.OnceFunc(func() { close(release) })
	defer resume()
	registrar := &joinRegistrar{err: errors.New("watch transaction rolled back")}
	supervisor := &ProgramSupervisor{Background: registry, DerivedWatches: registrar}
	jobs := supervisor.Jobs("session", "project")
	origin := ProgramJobOrigin{Tool: "command", ToolCallID: "call", RootSessionID: jobs.SessionID}
	out := &tools.ToolInvocationOut{}
	origin.ToolContext.Effects.Out = out
	ctx, err := jobs.BeginProgram(t.Context(), origin)
	testutil.FailErr(t, "begin program", err)
	root := toolcontract.OperationInvocation{SessionID: jobs.SessionID, Identity: toolcontract.ExecutionIdentity{ProgramID: "program", ExecutionID: "root"}}
	var handle string
	_, err = supervisor.RunProgram(ctx, root, func(runCtx context.Context) (toolcontract.ProducerResult, error) {
		job, startErr := supervisor.StartJob(runCtx, root, "job", nil, func(context.Context, string, commandprogram.Streams) (toolcontract.ProducerResult, error) {
			return toolcontract.ProducerResult{Status: 23, Terminal: toolcontract.ProducerCompleted}, nil
		})
		handle = job.Handle
		return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted}, startErr
	})
	testutil.FailErr(t, "start job", err)
	supervisor.AfterJobs("program", func(bool) {})
	testutil.AwaitClosed(t, "result stored before registry settlement", publishing)
	numbered := func() bool {
		got, err := jobs.Resolve("%1")
		return err == nil && got == handle
	}
	checkPending := func() {
		t.Helper()
		pending := jobs.UnjoinedFromCall(ctx)
		if len(pending) != 1 || pending[0] != handle || !numbered() || len(out.RecordDeliveries.Ends) != 0 {
			t.Fatalf("premature join: pending=%v numbered=%t shown=%v", pending, numbered(), out.RecordDeliveries.Ends)
		}
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := jobs.Wait(cancelled, handle, nil, "wait"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled wait: %v", err)
	}
	checkPending()
	resume()
	if _, err := jobs.Wait(ctx, "%1", nil, "wait"); !errors.Is(err, registrar.err) {
		t.Fatalf("watch settlement: %v", err)
	}
	checkPending()
	registrar.err = nil
	for _, ref := range []string{"%1", handle} {
		result, err := jobs.Wait(ctx, ref, nil, "wait")
		testutil.FailErr(t, "join retained job", err)
		shown := out.RecordDeliveries.Ends
		if result.Status != 23 || numbered() || len(jobs.UnjoinedFromCall(ctx)) != 0 ||
			len(shown) != 1 || shown[0] != owedresults.KindProcess.End(handle) {
			t.Fatalf("join %s: status=%d numbered=%t pending=%v shown=%v", ref, result.Status, numbered(), jobs.UnjoinedFromCall(ctx), shown)
		}
	}
}

func TestContinuedJobJoinsOnlyAfterReconciliationAndKeepsItsStatus(t *testing.T) {
	registry := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	t.Cleanup(func() { _ = registry.Lifecycle.Close(context.Background()) })
	registrar := &joinRegistrar{err: errors.New("failed to commit")}
	supervisor := &ProgramSupervisor{Background: registry, DerivedWatches: registrar}
	jobs := supervisor.Jobs("session", "project")
	handle, err := registry.StartProgram(t.Context(), bgprocess.ProgramJobSpec{
		SessionID: jobs.SessionID, ProjectID: jobs.ProjectID, CommandLine: "work", Continued: true,
		Run: func(context.Context, io.Writer, io.Writer) (bgprocess.ProgramJobResult, error) {
			return bgprocess.ProgramJobResult{ExitCode: 23}, nil
		},
	})
	testutil.FailErr(t, "continue program", err)
	for _, call := range []string{"rollback", "join", "repeat"} {
		out := &tools.ToolInvocationOut{}
		origin := ProgramJobOrigin{Tool: "command", ToolCallID: call, RootSessionID: jobs.SessionID}
		origin.ToolContext.Effects.Out = out
		ctx, err := jobs.BeginProgram(t.Context(), origin)
		testutil.FailErr(t, "begin wait", err)
		result, err := jobs.Wait(ctx, handle, nil, "wait")
		shown := out.RecordDeliveries.Ends
		if registrar.err != nil {
			if !errors.Is(err, registrar.err) || len(shown) != 0 {
				t.Fatalf("rolled-back join: err=%v shown=%v", err, shown)
			}
			registrar.err = nil
			continue
		}
		testutil.FailErr(t, call, err)
		if result.Status != 23 || len(shown) != 1 || shown[0] != owedresults.KindProcess.End(handle) {
			t.Fatalf("%s: result=%+v shown=%v", call, result, shown)
		}
	}
}
