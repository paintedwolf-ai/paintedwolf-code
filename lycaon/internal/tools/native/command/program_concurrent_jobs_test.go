package command

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/watchcommand"
	"github.com/lycaon/lycaon/internal/watch/queryengine"
)

func TestConcurrentProgramsKeepTheirOwnBareWaitJobs(t *testing.T) {
	registry := bgprocess.NewRegistry(bgprocess.Config{MaxBackground: 4}, bgprocess.Hooks{})
	t.Cleanup(func() { _ = registry.Lifecycle.Close(context.Background()) })
	supervisor := &ProgramSupervisor{Background: registry}
	jobs := supervisor.Jobs("session", "project")
	start := func(id string) (context.Context, string) {
		admitted, err := jobs.BeginProgram(t.Context(), ProgramJobOrigin{Tool: "command", ToolCallID: id, RootSessionID: "session"})
		testutil.FailErr(t, "begin overlapping program", err)
		root := toolcontract.OperationInvocation{SessionID: "session", Identity: toolcontract.ExecutionIdentity{ProgramID: id, ExecutionID: id}}
		var handle string
		_, err = supervisor.RunProgram(admitted, root, func(ctx context.Context) (toolcontract.ProducerResult, error) {
			var startErr error
			handle, startErr = startJob(ctx, supervisor, root, func(ctx context.Context, _ string, _ commandprogram.Streams) (toolcontract.ProducerResult, error) {
				noteJobNative(ctx, []string{"waiting"})
				<-ctx.Done()
				return toolcontract.ProducerResult{Status: 130}, ctx.Err()
			})
			return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted}, startErr
		})
		testutil.FailErr(t, "start overlapping job", err)
		supervisor.AfterJobs(id, func(bool) {})
		handle, err = jobs.Resolve(handle)
		testutil.FailErr(t, "resolve job", err)
		return admitted, handle
	}
	firstCtx, first := start("first")
	secondCtx, second := start("second")
	for _, check := range []struct {
		ctx    context.Context
		handle string
	}{{firstCtx, first}, {secondCtx, second}} {
		got := jobs.UnjoinedFromCall(check.ctx)
		if !slices.Equal(got, []string{check.handle}) {
			t.Fatalf("wait set %v, want only %s", got, check.handle)
		}
	}
	nextCtx, err := jobs.BeginProgram(t.Context(), ProgramJobOrigin{Tool: "command", ToolCallID: "inspect", RootSessionID: "session"})
	testutil.FailErr(t, "begin inspection program", err)
	got := jobs.UnjoinedFromCall(nextCtx)
	if len(got) != 0 {
		t.Errorf("bare wait reached earlier programs: %v", got)
	}
	listed, err := jobs.List(nextCtx)
	testutil.FailErr(t, "list session jobs", err)
	got = nil
	for _, job := range listed {
		got = append(got, job.Handle)
	}
	if !slices.Equal(got, []string{first, second}) {
		t.Fatalf("session jobs %v", got)
	}
}

// A wait for a job ends at the session's limit as every wait does, and leaves the
// job running.
func TestAWaitForAJobEndsAtTheSessionsLimit(t *testing.T) {
	registry := bgprocess.NewRegistry(bgprocess.Config{MaxBackground: 4}, bgprocess.Hooks{})
	t.Cleanup(func() { _ = registry.Lifecycle.Close(context.Background()) })
	supervisor := &ProgramSupervisor{Background: registry}
	jobs := supervisor.Jobs("session", "project")
	ctx, err := jobs.BeginProgram(t.Context(), ProgramJobOrigin{Tool: "command", ToolCallID: "call", RootSessionID: "session"})
	testutil.FailErr(t, "begin program", err)
	root := toolcontract.OperationInvocation{SessionID: "session", Identity: toolcontract.ExecutionIdentity{ProgramID: "call", ExecutionID: "call"}}
	ended := make(chan struct{})
	var handle string
	_, err = supervisor.RunProgram(ctx, root, func(ctx context.Context) (toolcontract.ProducerResult, error) {
		var startErr error
		handle, startErr = startJob(ctx, supervisor, root, func(ctx context.Context, _ string, _ commandprogram.Streams) (toolcontract.ProducerResult, error) {
			noteJobNative(ctx, []string{"waiting"})
			<-ctx.Done()
			close(ended)
			return toolcontract.ProducerResult{Status: 130}, ctx.Err()
		})
		return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted}, startErr
	})
	testutil.FailErr(t, "start job", err)
	limited := waitBuiltin(jobs, watchcommand.Builtins{}, func(context.Context) time.Duration { return time.Millisecond }, toolcontract.CommandSpecification{Name: "wait"})
	for _, words := range [][]string{{"wait", handle}, {"wait", "-n", handle}, {"wait"}} {
		var stderr bytes.Buffer
		result, err := limited.Invoke(ctx, commandprogram.OperationRequest{Argv: argvFields(words...)}, commandprogram.Streams{Error: &stderr})
		if err != nil || result.Status != 124 || stderr.Len() == 0 {
			t.Errorf("%v ends with %d, %v, %q", words, result.Status, err, stderr.String())
		}
	}
	for _, words := range [][]string{{"wait", "-f", handle}, {"wait", "-p", "done", handle}} {
		if result, err := limited.Invoke(ctx, commandprogram.OperationRequest{Argv: argvFields(words...)}, commandprogram.Streams{}); toolrejection.AsToolReject(err) == nil || result.Status != 2 {
			t.Errorf("%v ends with %d, %v", words, result.Status, err)
		}
	}
	select {
	case <-ended:
		t.Fatal("the job ended with the wait")
	default:
	}
}

// answeredPort answers each query when the test does.
type answeredPort struct {
	watchcommand.Port
	answers map[string]chan string
	waiting atomic.Int64
}

func (*answeredPort) HasRecordsDB(context.Context) bool { return true }

func (p *answeredPort) WaitQuery(ctx context.Context, parsed queryengine.ParsedBuiltin, _ *commandprogram.ExecutionWait, _ time.Duration, _ watchcommand.Unknown, _ func(context.Context) error) (watchcommand.WaitResult, *sqlshape.Refusal, error) {
	p.waiting.Add(1)
	defer p.waiting.Add(-1)
	select {
	case answer := <-p.answers[parsed.SQL]:
		return watchcommand.WaitResult{Output: answer}, nil, nil
	case <-ctx.Done():
		return watchcommand.WaitResult{}, nil, ctx.Err()
	}
}

func TestTheFirstOfTwoBackgroundWaitsEndsAWaitForEither(t *testing.T) {
	port := &answeredPort{answers: map[string]chan string{"SELECT 'open'": make(chan string, 1), "SELECT 'fixed'": make(chan string, 1)}}
	registry := bgprocess.NewRegistry(bgprocess.Config{MaxBackground: 4}, bgprocess.Hooks{})
	supervisor := &ProgramSupervisor{Background: registry}
	jobs := supervisor.Jobs("session", "project")
	ctx, err := jobs.BeginProgram(t.Context(), ProgramJobOrigin{Tool: "command", ToolCallID: "call", RootSessionID: "session"})
	testutil.FailErr(t, "begin program", err)
	root := toolcontract.OperationInvocation{SessionID: "session", Identity: toolcontract.ExecutionIdentity{ProgramID: "call", ExecutionID: "call"}}
	wait := waitBuiltin(jobs, watchcommand.Builtins{Port: port, Databases: func(operand string) (string, *toolrejection.ToolReject) { return operand, nil }}, nil, toolcontract.CommandSpecification{Name: "wait"})
	handles, outputs := map[string]string{}, map[string]*bytes.Buffer{}
	_, err = supervisor.RunProgram(ctx, root, func(ctx context.Context) (toolcontract.ProducerResult, error) {
		for _, state := range []string{"open", "fixed"} {
			output := &bytes.Buffer{}
			handle, err := startJob(ctx, supervisor, root, func(ctx context.Context, _ string, _ commandprogram.Streams) (toolcontract.ProducerResult, error) {
				noteJobNative(ctx, []string{"wait"})
				return wait.Invoke(ctx, commandprogram.OperationRequest{Argv: argvFields("wait", "$db/records.db", "SELECT '"+state+"'")}, commandprogram.Streams{Output: output})
			})
			if err != nil {
				return toolcontract.ProducerResult{}, err
			}
			handles[state], outputs[state] = handle, output
		}
		return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted}, nil
	})
	testutil.FailErr(t, "start both waits", err)
	testutil.WaitFor(t, "both queries are watched", func() bool { return port.waiting.Load() == 2 })

	ended := make(chan error, 1)
	var either toolcontract.ProducerResult
	go func() {
		var err error
		either, err = wait.Invoke(ctx, commandprogram.OperationRequest{Argv: argvFields("wait", "-n", handles["open"], handles["fixed"])}, commandprogram.Streams{})
		ended <- err
	}()
	port.answers["SELECT 'fixed'"] <- "answered"
	testutil.FailErr(t, "wait for either", <-ended)
	if either.Status != 0 {
		t.Fatalf("a wait for either ends with %d", either.Status)
	}
	first, err := wait.Invoke(ctx, commandprogram.OperationRequest{Argv: argvFields("wait", handles["fixed"])}, commandprogram.Streams{})
	testutil.FailErr(t, "collect the first", err)
	if first.Status != 0 || outputs["fixed"].String() != "answered" {
		t.Fatalf("the first wait ends with %d and prints %q", first.Status, outputs["fixed"])
	}

	testutil.FailErr(t, "end the other wait", registry.Lifecycle.Close(context.Background()))
	testutil.WaitFor(t, "the other wait ends with its job", func() bool { return port.waiting.Load() == 0 })
	if outputs["open"].Len() != 0 {
		t.Fatalf("the other wait prints %s", outputs["open"])
	}
}

func argvFields(words ...string) commandprogram.Fields {
	out := make(commandprogram.Fields, len(words))
	for i, w := range words {
		out[i] = commandprogram.Field{Value: w}
	}
	return out
}

// A sleep ends at the session's limit as a wait does.
func TestSleepOperationRespectsMaxSleepCap(t *testing.T) {
	spec := toolcontract.CommandSpecification{Name: "sleep"}
	op := sleepOperation(spec, func(context.Context) time.Duration { return 10 * time.Millisecond })
	prepared, err := op.Prepare(context.Background(), nil, nil, commandprogram.OperationRequest{
		Argv: argvFields("sleep", "600"),
	})
	if err != nil {
		t.Fatalf("sleep Prepare failed: %v", err)
	}
	var errOut bytes.Buffer
	res, err := prepared.Invoke(context.Background(), tools.ToolContext{}, commandprogram.Streams{Error: &errOut})
	if err != nil || res.Status != 124 {
		t.Fatalf("expected sleep capped at 124, got status=%d err=%v", res.Status, err)
	}
	if !strings.Contains(errOut.String(), `"limit":"10ms"`) {
		t.Fatalf("expected stderr to name the limit, got %q", errOut.String())
	}
}
