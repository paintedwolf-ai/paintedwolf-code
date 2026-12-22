package toolhost

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/search"
	"github.com/lycaon/lycaon/internal/tools/native/textutil"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func TestToolhostFzfFilterAndRedirectedNoMatch(t *testing.T) {
	t.Setenv("PATH", "")
	env := newPipeSemanticsEnv(t)

	out, err := env.Call(t, t.Context(), `printf 'alpha\nbeta\ngamma\n' | fzf -f beta`)
	testutil.FailErr(t, "fzf filter pipeline", err)
	res := decodePipeOutcome(t, out)
	if res.Status != 0 || res.Stdout != "beta\n" {
		t.Fatalf("filter pipeline = (status=%d, stdout=%q, stderr=%q)", res.Status, res.Stdout, res.Stderr)
	}

	// Redirected no-match must settle with status 1 and publish the empty redirected output.
	out, err = env.Call(t, t.Context(), `printf 'alpha\nbeta\n' | fzf -f zzz > nomatch.txt`)
	testutil.FailErr(t, "fzf redirected no-match", err)
	res = decodePipeOutcome(t, out)
	if res.Status != 1 {
		t.Fatalf("redirected no-match status = %d, want 1 (stderr=%q)", res.Status, res.Stderr)
	}
	data, readErr := os.ReadFile(filepath.Join(env.Dir, "nomatch.txt"))
	testutil.FailErr(t, "read redirected no-match file", readErr)
	if len(data) != 0 {
		t.Fatalf("redirected no-match file = %q, want empty", string(data))
	}
}

func TestToolhostFzfPerInvocationDefaultsAndConcurrentIsolation(t *testing.T) {
	t.Setenv("PATH", "")
	env := newPipeSemanticsEnv(t)

	optA := filepath.Join(env.Dir, "opts-a.txt")
	optB := filepath.Join(env.Dir, "opts-b.txt")
	testutil.FailErr(t, "write opts-a", os.WriteFile(optA, []byte("--scheme=path\n"), 0o600))
	testutil.FailErr(t, "write opts-b", os.WriteFile(optB, []byte("--tac\n"), 0o600))

	// Missing FZF_DEFAULT_OPTS_FILE is refused through read authority.
	outMissing, err := env.Call(t, t.Context(), `FZF_DEFAULT_OPTS_FILE=does-not-exist.txt fzf -f alpha`)
	if err == nil {
		res := decodePipeOutcome(t, outMissing)
		if res.Status == 0 {
			t.Fatalf("missing FZF_DEFAULT_OPTS_FILE must not succeed: %+v", res)
		}
	}

	// Sequential check of opts-b.txt (--tac) through env's read authority.
	outBSeq, err := env.Call(t, t.Context(), `printf 'first\nsecond\nthird\n' | FZF_DEFAULT_OPTS_FILE=opts-b.txt fzf -f ''`)
	testutil.FailErr(t, "opts-b sequential", err)
	if res := decodePipeOutcome(t, outBSeq); res.Status != 0 || res.Stdout != "third\nsecond\nfirst\n" {
		t.Fatalf("opts-b sequential unexpected output: %+v", res)
	}

	// Run two concurrent toolhost invocations sharing the same composed owners
	// factory with different per-invocation option sources (FZF_DEFAULT_OPTS_FILE
	// vs FZF_DEFAULT_OPTS), proving zero shared mutable state in search/fzf
	// owners while keeping Fixture.calls race-free.
	envB := newPipeSemanticsEnv(t)
	envB.Runtime.Owners = env.Runtime.Owners

	const rounds = 10
	start := make(chan struct{})
	var wg sync.WaitGroup
	errCh := make(chan error, 2*rounds)

	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		for range rounds {
			out, err := env.Call(t, t.Context(), `printf 'main/dir/other.go\nsrc/pkg/main.go\n' | FZF_DEFAULT_OPTS_FILE=opts-a.txt fzf -f main`)
			if err != nil {
				errCh <- err
				return
			}
			res := decodePipeOutcome(t, out)
			if res.Status != 0 || res.Stdout != "src/pkg/main.go\nmain/dir/other.go\n" {
				errCh <- errors.New("opts-a unexpected output: " + res.Stdout)
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		<-start
		for range rounds {
			out, err := envB.Call(t, t.Context(), `printf 'first\nsecond\nthird\n' | FZF_DEFAULT_OPTS='--tac' fzf -f ''`)
			if err != nil {
				errCh <- err
				return
			}
			res := decodePipeOutcome(t, out)
			if res.Status != 0 || res.Stdout != "third\nsecond\nfirst\n" {
				errCh <- errors.New("opts-b unexpected output: " + res.Stdout)
				return
			}
		}
	}()

	close(start)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		testutil.FailErr(t, "concurrent fzf worker", err)
	}
}

func TestToolhostFzfOptionFileRevisionMismatchRefuses(t *testing.T) {
	t.Setenv("PATH", "")
	env := newPipeSemanticsEnv(t)

	optFile := filepath.Join(env.Dir, "mutable.opts")
	testutil.FailErr(t, "write mutable.opts", os.WriteFile(optFile, []byte("--scheme=default\n"), 0o600))

	var mutated atomic.Bool
	var innerMu sync.Mutex
	var innerInvokeErr error
	// Wrap fzf's Prepare so the option file is modified on disk between Prepare
	// and Invoke, proving VerifyOptionFileRevision catches the drift.
	baseOwners := env.Runtime.Owners
	env.Runtime.Owners = func(tc tools.ToolContext, paths *projectpaths.ProgramPaths, memory *toolcontract.ProgramMemory, admission tooloutput.SpillAdmission) (command.ProgramOwners, error) {
		owners, err := baseOwners(tc, paths, memory, admission)
		if err != nil {
			return owners, err
		}
		orig := owners.Natives["fzf"]
		origPrepare := orig.Prepare
		orig.Prepare = func(ctx context.Context, frame *projectpaths.ProgramPaths, dispatch commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
			prepared, err := origPrepare(ctx, frame, dispatch, request)
			if err != nil {
				return prepared, err
			}
			origInvoke := prepared.Invoke
			prepared.Invoke = func(ctx context.Context, admitted tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
				if writeErr := os.WriteFile(optFile, []byte("--history=evil.hist\n"), 0o600); writeErr != nil {
					return toolcontract.ProducerResult{}, writeErr
				}
				mutated.Store(true)
				res, invokeErr := origInvoke(ctx, admitted, streams)
				innerMu.Lock()
				innerInvokeErr = invokeErr
				innerMu.Unlock()
				return res, invokeErr
			}
			return prepared, nil
		}
		owners.Natives["fzf"] = orig
		return owners, nil
	}

	out, err := env.Call(t, t.Context(), `printf 'alpha\nbeta\n' | FZF_DEFAULT_OPTS_FILE=mutable.opts fzf -f alpha`)
	if !mutated.Load() {
		t.Fatal("expected option-file mutation hook to run between Prepare and Invoke")
	}
	innerMu.Lock()
	gotInnerErr := innerInvokeErr
	innerMu.Unlock()
	if !errors.Is(gotInnerErr, search.ErrFzfOptionFileChanged) {
		t.Fatalf("inner owner error = %v, want %v", gotInnerErr, search.ErrFzfOptionFileChanged)
	}
	var innerRej *toolrejection.ToolReject
	if !errors.As(gotInnerErr, &innerRej) || innerRej.Code != "COMMAND_OPTION_FILE_CHANGED" {
		t.Fatalf("inner owner rejection = %v, want COMMAND_OPTION_FILE_CHANGED", gotInnerErr)
	}
	if !isOptionFileChangedRefusal(out, err) {
		t.Fatalf("expected structured COMMAND_OPTION_FILE_CHANGED refusal with empty stdout, got out=%q err=%v", out, err)
	}
	if _, statErr := os.Stat(filepath.Join(env.Dir, "evil.hist")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("option-file drift must not produce history effect: stat err=%v", statErr)
	}

	// Negative controls: a different cause carrying similar option-file prose must not satisfy the refusal check.
	if isOptionFileChangedRefusal("", errors.New("option file changed")) {
		t.Fatal("untyped error containing option-file prose must not pass COMMAND_OPTION_FILE_CHANGED check")
	}
	similarProse, marshalErr := json.Marshal(command.ProgramOutcome{
		Status:   2,
		StopCode: "COMMAND_OPTION_UNSUPPORTED",
		Refusal:  &command.ProgramRefusal{Code: "COMMAND_OPTION_UNSUPPORTED"},
		Stderr:   "option file changed between prepare and invoke",
	})
	testutil.FailErr(t, "marshal negative control outcome", marshalErr)
	if isOptionFileChangedRefusal(string(similarProse), nil) {
		t.Fatal("different refusal code containing option-file prose must not pass COMMAND_OPTION_FILE_CHANGED check")
	}
}

func isOptionFileChangedRefusal(out string, err error) bool {
	if err != nil {
		var rej *toolrejection.ToolReject
		return errors.As(err, &rej) && rej.Code == "COMMAND_OPTION_FILE_CHANGED"
	}
	var res command.ProgramOutcome
	if json.Unmarshal([]byte(out), &res) != nil {
		return false
	}
	return res.Status != 0 &&
		res.Stdout == "" &&
		res.StopCode == "COMMAND_OPTION_FILE_CHANGED" &&
		res.Refusal != nil &&
		res.Refusal.Code == "COMMAND_OPTION_FILE_CHANGED"
}

func TestToolhostFzfCancellationAndSpillFailure(t *testing.T) {
	t.Setenv("PATH", "")

	// 1. Cancel a running invocation from inside fzf's stdin Read after real work
	// has begun (never before origInvoke starts), and ensure the cancel goroutine
	// cannot leak if preparation fails.
	envCancel := newPipeSemanticsEnv(t)
	started := make(chan struct{})
	done := make(chan struct{})
	var startOnce sync.Once
	baseCancelOwners := envCancel.Runtime.Owners
	envCancel.Runtime.Owners = func(tc tools.ToolContext, paths *projectpaths.ProgramPaths, memory *toolcontract.ProgramMemory, admission tooloutput.SpillAdmission) (command.ProgramOwners, error) {
		owners, err := baseCancelOwners(tc, paths, memory, admission)
		if err != nil {
			return owners, err
		}
		orig := owners.Natives["fzf"]
		origPrepare := orig.Prepare
		orig.Prepare = func(ctx context.Context, frame *projectpaths.ProgramPaths, dispatch commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
			prepared, err := origPrepare(ctx, frame, dispatch, request)
			if err != nil {
				return prepared, err
			}
			origInvoke := prepared.Invoke
			prepared.Invoke = func(ctx context.Context, admitted tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
				streams.Input = &fzfCancelOnSecondReadReader{
					ctx:       ctx,
					inner:     streams.Input,
					onStarted: func() { startOnce.Do(func() { close(started) }) },
				}
				return origInvoke(ctx, admitted, streams)
			}
			return prepared, nil
		}
		owners.Natives["fzf"] = orig
		return owners, nil
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		select {
		case <-started:
			cancel()
		case <-done:
		}
	}()
	out, err := envCancel.Call(t, ctx, `printf 'alpha\nbeta\n' | fzf -f alpha`)
	close(done)
	select {
	case <-started:
	default:
		t.Fatal("expected fzf Invoke stdin Read to start before cancellation")
	}
	if err == nil {
		res := decodePipeOutcome(t, out)
		if res.Status != 130 && res.State != "interrupted" {
			t.Fatalf("canceled running fzf = (status=%d, state=%q), want 130/interrupted", res.Status, res.State)
		}
	} else if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled running fzf err = %v, want context.Canceled", err)
	}

	// 2. Force spill at toolhost entry with tight ProgramMemory (384 KiB working:
	// admits the ~208 KiB fzf slab + 64 KiB reader buffer plus initial scored
	// records, then overflows inside fzfSorter.add to trigger SpillStorage.Create),
	// assert Create is reached, injected failure surfaces, and reserved memory is
	// released cleanly.
	envSpill := newPipeSemanticsEnv(t)
	var bigBuf bytes.Buffer
	for i := range 3500 {
		fmt.Fprintf(&bigBuf, "alpha_item_%04d_padding_for_spill_threshold_verification\n", i)
	}
	testutil.FailErr(t, "write big.txt", os.WriteFile(filepath.Join(envSpill.Dir, "big.txt"), bigBuf.Bytes(), 0o600))

	errInjectedSpill := errors.New("injected spill failure")
	failingSpills := &fzfFailingSpills{err: errInjectedSpill}
	ownerTools := pipeSemanticsOwnerTools(envSpill.Fixture)
	ownerTools.spills = func(textutil.SpillStorage) textutil.SpillStorage {
		return failingSpills
	}
	composed, err := ownerTools.compose(envSpill.Recorder)
	testutil.FailErr(t, "compose failing spills", err)

	tightMem, memErr := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 384 * 1024, State: 384 * 1024})
	testutil.FailErr(t, "create tight program memory", memErr)

	var innerMu sync.Mutex
	var innerInvokeErr error
	envSpill.Runtime.Owners = func(tc tools.ToolContext, paths *projectpaths.ProgramPaths, _ *toolcontract.ProgramMemory, admission tooloutput.SpillAdmission) (command.ProgramOwners, error) {
		owners, err := composed(tc, paths, tightMem, admission)
		if err != nil {
			return owners, err
		}
		orig := owners.Natives["fzf"]
		origPrepare := orig.Prepare
		orig.Prepare = func(ctx context.Context, frame *projectpaths.ProgramPaths, dispatch commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
			prepared, err := origPrepare(ctx, frame, dispatch, request)
			if err != nil {
				return prepared, err
			}
			origInvoke := prepared.Invoke
			prepared.Invoke = func(ctx context.Context, admitted tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
				res, invokeErr := origInvoke(ctx, admitted, streams)
				innerMu.Lock()
				innerInvokeErr = invokeErr
				innerMu.Unlock()
				return res, invokeErr
			}
			return prepared, nil
		}
		owners.Natives["fzf"] = orig
		return owners, nil
	}

	out, err = envSpill.Call(t, t.Context(), `fzf -f alpha < big.txt`)
	if failingSpills.createCalls.Load() == 0 {
		t.Fatal("expected forced spill at toolhost entry to invoke SpillStorage.Create")
	}
	innerMu.Lock()
	gotInnerErr := innerInvokeErr
	innerMu.Unlock()
	if !errors.Is(gotInnerErr, errInjectedSpill) {
		t.Fatalf("expected inner owner Invoke to return injected spill sentinel, got %v", gotInnerErr)
	}
	if err == nil {
		res := decodePipeOutcome(t, out)
		if res.Status != 2 {
			t.Fatalf("expected structured public failure (status=2), got status=%d state=%q stop=%q stderr=%q",
				res.Status, res.State, res.StopCode, res.Stderr)
		}
	} else if !errors.Is(err, errInjectedSpill) {
		t.Fatalf("expected injected spill sentinel error, got %v", err)
	}
	if inUse := tightMem.InUse(); inUse.Working != 0 || inUse.State != 0 {
		t.Fatalf("expected ProgramMemory released after spill failure, got inUse=%+v", inUse)
	}
}

type fzfCancelOnSecondReadReader struct {
	ctx       context.Context
	inner     io.ReadCloser
	onStarted func()
	reads     int
}

func (r *fzfCancelOnSecondReadReader) Read(p []byte) (int, error) {
	r.reads++
	if r.reads == 1 {
		n := copy(p, "alpha\n")
		return n, nil
	}
	r.onStarted()
	<-r.ctx.Done()
	return 0, r.ctx.Err()
}

func (r *fzfCancelOnSecondReadReader) Close() error {
	if r.inner != nil {
		return r.inner.Close()
	}
	return nil
}

type fzfFailingSpills struct {
	err         error
	createCalls atomic.Int32
}

func (f *fzfFailingSpills) Create(context.Context) (textutil.SpillRun, error) {
	f.createCalls.Add(1)
	return nil, f.err
}
