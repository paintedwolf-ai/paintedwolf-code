package command

import (
	"bytes"
	"context"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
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
		got, err := jobs.Unwaited(check.ctx)
		testutil.FailErr(t, "read own wait set", err)
		if !slices.Equal(got, []string{check.handle}) {
			t.Fatalf("wait set %v, want only %s", got, check.handle)
		}
	}
	nextCtx, err := jobs.BeginProgram(t.Context(), ProgramJobOrigin{Tool: "command", ToolCallID: "inspect", RootSessionID: "session"})
	testutil.FailErr(t, "begin inspection program", err)
	got, err := jobs.Unwaited(nextCtx)
	testutil.FailErr(t, "read session wait set", err)
	if !slices.Equal(got, []string{first, second}) {
		t.Fatalf("session wait set %v", got)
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
	limited := waitBuiltin(jobs, nil, sameAddress, func(context.Context) time.Duration { return time.Millisecond })
	for _, words := range [][]string{{"wait", handle}, {"wait", "-n", handle}, {"wait"}} {
		var stderr bytes.Buffer
		result, err := limited.Invoke(ctx, commandprogram.OperationRequest{Argv: argvFields(words...)}, commandprogram.Streams{Error: &stderr})
		if err != nil || result.Status != 124 || stderr.Len() == 0 {
			t.Errorf("%v ends with %d, %v, %q", words, result.Status, err, stderr.String())
		}
	}
	select {
	case <-ended:
		t.Fatal("the job ended with the wait")
	default:
	}
}
