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
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/commandmode"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/policycode"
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

// A command reads fzf's own option grammar, and another fzf on PATH never
// answers for a form the command cannot run.
func TestToolhostFzfFormsNeverRunAnInstalledFzf(t *testing.T) {
	bin := t.TempDir()
	testutil.FailErr(t, "write installed fzf", os.WriteFile(filepath.Join(bin, "fzf"), []byte("#!/bin/sh\necho installed\n"), 0o700)) //nolint:gosec // The fixture must be executable.
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	env := newPipeSemanticsEnv(t)

	for _, tc := range []struct {
		name, program, stdout, refusal, word string
		status                               int
	}{
		{name: "query line", program: `printf 'alpha\nbeta\n' | fzf --print-query -f al`, stdout: "al\nalpha\n"},
		{name: "option with a value", program: `printf 'head\nalpha\n' | fzf --header-lines 1 -f a`, stdout: "alpha\n"},
		{name: "option before no match", program: `printf 'alpha\n' | fzf --cycle --filter=zzz`, status: 1},
		{name: "selection", program: `printf 'alpha\n' | fzf --select-1`, refusal: policycode.FzfTerminalRequired.String()},
		{name: "unknown option", program: `printf 'alpha\n' | fzf -f a --colour`, refusal: policycode.CommandOptionUnsupported.String(), word: "--colour"},
		{name: "option not carried out", program: `printf 'alpha\n' | fzf -f a --profile-cpu cpu.out`, refusal: policycode.CommandOptionUnsupported.String(), word: "--profile-cpu"},
		{name: "default not carried out", program: `printf 'alpha\n' | FZF_DEFAULT_OPTS='--bench 1s' fzf -f a`, refusal: policycode.CommandOptionUnsupported.String(), word: "--bench"},
		{name: "manual", program: `fzf --man`, refusal: policycode.CommandOptionUnsupported.String(), word: "--man"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := env.Call(t, t.Context(), tc.program)
			if tc.refusal == "" {
				testutil.FailErr(t, tc.program, err)
			}
			res := decodePipeOutcome(t, out)
			if tc.refusal != "" {
				if res.Refusal == nil || res.Refusal.Code != tc.refusal || !strings.Contains(out, tc.word) || res.Stdout != "" {
					t.Fatalf("%s = %s (%v), want refusal %s naming %q", tc.program, out, err, tc.refusal, tc.word)
				}
				return
			}
			if res.Refusal != nil || res.Status != tc.status || res.Stdout != tc.stdout {
				t.Fatalf("%s = %+v, want status %d and %q", tc.program, res, tc.status, tc.stdout)
			}
		})
	}
	for _, static := range []string{"--bash", "--zsh", "--fish", "--nushell"} {
		out, err := env.Call(t, t.Context(), "fzf "+static+" | wc -l")
		testutil.FailErr(t, "fzf "+static, err)
		if res := decodePipeOutcome(t, out); res.Refusal != nil || res.Status != 0 || strings.TrimSpace(res.Stdout) == "1" {
			t.Fatalf("fzf %s = %+v", static, res)
		}
	}
}

// The shell option names a program for bindings, previews and reloads, all of
// which need a screen; a command has none, so nothing starts.
func TestToolhostFzfShellOptionStartsNothingWithoutAScreen(t *testing.T) {
	env := newPipeSemanticsEnv(t)
	shell := filepath.Join(env.Dir, "shell.sh")
	testutil.FailErr(t, "write the shell", os.WriteFile(shell, []byte("#!/bin/sh\ntouch started\n"), 0o700)) //nolint:gosec // The fixture must be executable.
	for _, options := range []string{
		"", "--preview 'echo {}'", "--bind 'start:execute(echo)'", "--bind 'load:become(echo)'", "--select-1 --bind 'start:reload(echo)'",
	} {
		program := fmt.Sprintf("printf 'alpha\\n' | fzf --with-shell '%s -c' %s", shell, options)
		out, err := env.Call(t, t.Context(), program)
		res := decodePipeOutcome(t, out)
		if res.Refusal == nil || res.Refusal.Code != policycode.FzfTerminalRequired.String() || res.Stdout != "" {
			t.Fatalf("%s = %s (%v), want refusal %s", program, out, err, policycode.FzfTerminalRequired)
		}
	}
	if _, err := os.Stat(filepath.Join(env.Dir, "started")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the shell of --with-shell ran: %v", err)
	}
}

// A history kept in the null device keeps nothing, as a redirect to it writes
// nothing: a read-only call may use both.
func TestToolhostFzfNullHistoryIsNoWrite(t *testing.T) {
	env := newPipeSemanticsEnv(t)
	env.Configure = func(tc *tools.ToolContext) { tc.Source.AskMode, tc.Source.ReadOnly = true, true }
	for _, program := range []string{
		`printf 'alpha\nbeta\n' | fzf -f al 2>/dev/null`,
		`printf 'alpha\nbeta\n' | fzf --history /dev/null -f al`,
	} {
		out, err := env.Call(t, t.Context(), program)
		testutil.FailErr(t, program, err)
		if res := decodePipeOutcome(t, out); res.Refusal != nil || res.Status != 0 || res.Stdout != "alpha\n" || res.CompletedEffects != 0 {
			t.Fatalf("%s = %+v", program, res)
		}
	}
	program := `printf 'alpha\n' | fzf --history kept.txt -f al`
	out, err := env.Call(t, t.Context(), program)
	if res := decodePipeOutcome(t, out); res.Refusal == nil {
		t.Fatalf("%s = %s (%v), want a refused write", program, out, err)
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
	if !errors.As(gotInnerErr, &innerRej) || innerRej.Code != policycode.CommandOptionFileChanged {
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
		return errors.As(err, &rej) && rej.Code == policycode.CommandOptionFileChanged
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

func TestToolhostFzfOptionFileMissingUnreadableEmptyAndAuthorityRefusal(t *testing.T) {
	t.Setenv("PATH", "")
	env := newPipeSemanticsEnv(t)

	// 1. Empty option file (0 bytes) is valid and distinct from missing/unreadable.
	emptyOpts := filepath.Join(env.Dir, "empty.opts")
	testutil.FailErr(t, "write empty.opts", os.WriteFile(emptyOpts, nil, 0o600))
	outEmpty, err := env.Call(t, t.Context(), `printf 'first\nsecond\n' | FZF_DEFAULT_OPTS_FILE=empty.opts fzf -f ''`)
	testutil.FailErr(t, "empty option file", err)
	if res := decodePipeOutcome(t, outEmpty); res.Refusal != nil || res.Status != 0 || res.Stdout != "first\nsecond\n" {
		t.Fatalf("empty option file = %+v, want status=0 stdout=first\\nsecond\\n", res)
	}

	// 2. Authorized non-empty option file takes effect on filter output.
	tacOpts := filepath.Join(env.Dir, "tac.opts")
	testutil.FailErr(t, "write tac.opts", os.WriteFile(tacOpts, []byte("--tac\n"), 0o600))
	outTac, err := env.Call(t, t.Context(), `printf 'first\nsecond\n' | FZF_DEFAULT_OPTS_FILE=tac.opts fzf -f ''`)
	testutil.FailErr(t, "non-empty option file", err)
	if res := decodePipeOutcome(t, outTac); res.Refusal != nil || res.Status != 0 || res.Stdout != "second\nfirst\n" {
		t.Fatalf("authorized non-empty option file = %+v, want status=0 stdout=second\\nfirst\\n", res)
	}

	// Structured refusal helper: requires exact refusal code and (when wantPath != "")
	// exact path operand, rejecting unrelated codes and ordinary no-match status 1
	// without matching prose.
	checkStructuredPathRefusal := func(out string, callErr error, wantCode, wantPath string) error {
		if callErr != nil {
			var rej *toolrejection.ToolReject
			if !errors.As(callErr, &rej) {
				return fmt.Errorf("error %T (%w) is not a structured ToolReject", callErr, callErr)
			}
			if out != "" {
				return fmt.Errorf("expected empty output on ToolReject, got %q", out)
			}
			if rej.Code.String() != wantCode {
				return fmt.Errorf("ToolReject code = %q, want %q", rej.Code.String(), wantCode)
			}
			if wantPath != "" {
				if gotPath, _ := rej.Data["path"].(string); gotPath != wantPath {
					return fmt.Errorf("ToolReject path = %q, want %q (data=%v)", gotPath, wantPath, rej.Data)
				}
			}
			return nil
		}
		var res command.ProgramOutcome
		if err := json.Unmarshal([]byte(out), &res); err != nil {
			return fmt.Errorf("decode outcome: %w", err)
		}
		if res.Status == 0 || res.Stdout != "" || res.Refusal == nil {
			return fmt.Errorf("expected structured refusal with non-zero status and empty stdout, got %+v", res)
		}
		if res.Refusal.Code != wantCode {
			return fmt.Errorf("refusal code = %q, want %q", res.Refusal.Code, wantCode)
		}
		if wantPath != "" {
			if gotPath, _ := res.Refusal.Details["path"].(string); gotPath != wantPath {
				return fmt.Errorf("refusal path = %q, want %q (details=%v)", gotPath, wantPath, res.Refusal.Details)
			}
		}
		return nil
	}

	// Negative controls: ordinary no-match (status 1) and unrelated refusal code must NOT pass.
	noMatchJSON, err := json.Marshal(command.ProgramOutcome{Status: 1, State: "completed"})
	testutil.FailErr(t, "marshal no-match control", err)
	if checkStructuredPathRefusal(string(noMatchJSON), nil, "READ_PATH_NOT_FOUND", "missing.opts") == nil {
		t.Fatal("ordinary no-match status 1 must not pass structured path refusal check")
	}
	unrelatedRefusalJSON, err := json.Marshal(command.ProgramOutcome{
		Status:  2,
		Refusal: &command.ProgramRefusal{Code: "COMMAND_OPTION_UNSUPPORTED", Details: map[string]any{"path": "missing.opts"}},
	})
	testutil.FailErr(t, "marshal unrelated refusal control", err)
	if checkStructuredPathRefusal(string(unrelatedRefusalJSON), nil, "READ_PATH_NOT_FOUND", "missing.opts") == nil {
		t.Fatal("unrelated refusal code must not pass structured path refusal check")
	}

	// 3. Missing option file refuses with exact READ_PATH_NOT_FOUND and path operand.
	outMissing, errMissing := env.Call(t, t.Context(), `printf 'alpha\nbeta\n' | FZF_DEFAULT_OPTS_FILE=missing.opts fzf -f alpha`)
	if err := checkStructuredPathRefusal(outMissing, errMissing, "READ_PATH_NOT_FOUND", "missing.opts"); err != nil {
		t.Fatalf("missing option file: %v", err)
	}

	// 4. Directory option file refuses with exact READ_IS_DIRECTORY and path operand;
	// chmod 000 option file refuses with exact COMMAND_OPERAND_INVALID (not no-match status 1).
	unreadableDir := filepath.Join(env.Dir, "unreadable-dir.opts")
	testutil.FailErr(t, "mkdir unreadable-dir.opts", os.Mkdir(unreadableDir, 0o700))
	outDir, errDir := env.Call(t, t.Context(), `printf 'alpha\nbeta\n' | FZF_DEFAULT_OPTS_FILE=unreadable-dir.opts fzf -f alpha`)
	if err := checkStructuredPathRefusal(outDir, errDir, "READ_IS_DIRECTORY", "unreadable-dir.opts"); err != nil {
		t.Fatalf("directory option file: %v", err)
	}

	if os.Geteuid() != 0 {
		noRead := filepath.Join(env.Dir, "noread.opts")
		testutil.FailErr(t, "write noread.opts", os.WriteFile(noRead, []byte("--tac\n"), 0o600))
		testutil.FailErr(t, "chmod 000 noread.opts", os.Chmod(noRead, 0o000))
		t.Cleanup(func() { _ = os.Chmod(noRead, 0o600) })
		outNoRead, errNoRead := env.Call(t, t.Context(), `printf 'alpha\nbeta\n' | FZF_DEFAULT_OPTS_FILE=noread.opts fzf -f alpha`)
		if err := checkStructuredPathRefusal(outNoRead, errNoRead, "COMMAND_OPERAND_INVALID", ""); err != nil {
			t.Fatalf("chmod 000 option file: %v", err)
		}
		testutil.FailErr(t, "restore noread.opts", os.Chmod(noRead, 0o600))
	}

	// 5. Option file outside the authorized project root is refused with exact path authority code and operand.
	outsideDir := t.TempDir()
	outsideOpts := filepath.Join(outsideDir, "outside.opts")
	testutil.FailErr(t, "write outside.opts", os.WriteFile(outsideOpts, []byte("--tac\n"), 0o600))
	outOutside, outsideErr := env.Call(t, t.Context(), fmt.Sprintf(`printf 'alpha\nbeta\n' | FZF_DEFAULT_OPTS_FILE=%q fzf -f alpha`, outsideOpts))
	if err := checkStructuredPathRefusal(outOutside, outsideErr, "SURVEY_PATH_ESCAPE", outsideOpts); err != nil {
		t.Fatalf("outside option file: %v", err)
	}
}

func TestToolhostFzfFilterModeCatalogFlags(t *testing.T) {
	t.Setenv("PATH", "")
	env := newPipeSemanticsEnv(t)

	cases := []struct {
		name       string
		cmd        string
		wantStatus int
		wantStdout string
	}{
		{
			name:       "extended_matches_caret_anchor",
			cmd:        `printf 'foo_bar\nbar_foo\n' | fzf --extended -f '^foo'`,
			wantStatus: 0,
			wantStdout: "foo_bar\n",
		},
		{
			name:       "no_extended_treats_caret_literally",
			cmd:        `printf 'foo_bar\n^foo\n' | fzf --no-extended -f '^foo'`,
			wantStatus: 0,
			wantStdout: "^foo\n",
		},
		{
			name:       "smart_case_overrides_ignore_case",
			cmd:        `printf 'alpha\nAlpha\n' | fzf -i --smart-case -f Alpha`,
			wantStatus: 0,
			wantStdout: "Alpha\n",
		},
		{
			name:       "sort_bare_overrides_no_sort",
			cmd:        `printf 'a_long_candidate\na\n' | fzf --no-sort --sort -f a`,
			wantStatus: 0,
			wantStdout: "a\na_long_candidate\n",
		},
		{
			name:       "short_s_bare_overrides_no_sort",
			cmd:        `printf 'a_long_candidate\na\n' | fzf --no-sort -s -f a`,
			wantStatus: 0,
			wantStdout: "a\na_long_candidate\n",
		},
		{
			name:       "sort_attached_zero_disables_sorting",
			cmd:        `printf 'a_long_candidate\na\n' | fzf --sort=0 -f a`,
			wantStatus: 0,
			wantStdout: "a_long_candidate\na\n",
		},
		{
			name:       "sort_separate_zero_disables_sorting",
			cmd:        `printf 'a_long_candidate\na\n' | fzf --sort 0 -f a`,
			wantStatus: 0,
			wantStdout: "a_long_candidate\na\n",
		},
		{
			name:       "short_s_separate_zero_disables_sorting",
			cmd:        `printf 'a_long_candidate\na\n' | fzf -s 0 -f a`,
			wantStatus: 0,
			wantStdout: "a_long_candidate\na\n",
		},
		{
			name:       "no_tac_overrides_tac",
			cmd:        `printf 'first\nsecond\n' | fzf --tac --no-tac -f ''`,
			wantStatus: 0,
			wantStdout: "first\nsecond\n",
		},
		{
			name:       "no_ansi_overrides_ansi",
			cmd:        `printf '\033[31mred\033[0m\n' | fzf --ansi --no-ansi -f '31m'`,
			wantStatus: 0,
			wantStdout: "\x1b[31mred\x1b[0m\n",
		},
		{
			name:       "phony_and_disabled_admitted_in_filter_mode",
			cmd:        `printf 'crossbar.ts\nother.ts\n' | fzf --phony --disabled -f crsbr`,
			wantStatus: 0,
			wantStdout: "crossbar.ts\n",
		},
		{
			name:       "keep_right_and_no_keep_right_admitted",
			cmd:        `printf 'crossbar.ts\nother.ts\n' | fzf --keep-right --no-keep-right -f crsbr`,
			wantStatus: 0,
			wantStdout: "crossbar.ts\n",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, err := env.Call(t, t.Context(), tc.cmd)
			testutil.FailErr(t, tc.name, err)
			res := decodePipeOutcome(t, out)
			if res.Refusal != nil || res.Status != tc.wantStatus || res.Stdout != tc.wantStdout {
				t.Fatalf("%s: got refusal=%v status=%d stdout=%q stderr=%q, want status=%d stdout=%q",
					tc.name, res.Refusal, res.Status, res.Stdout, res.Stderr, tc.wantStatus, tc.wantStdout)
			}
		})
	}

	// A filter starts no program, so the shell it would use is only read.
	out, err := env.Call(t, t.Context(), `printf 'crossbar.ts\n' | fzf --with-shell 'sh -c' -f crsbr`)
	testutil.FailErr(t, "filter with a shell option", err)
	if res := decodePipeOutcome(t, out); res.Refusal != nil || res.Status != 0 || res.Stdout != "crossbar.ts\n" {
		t.Fatalf("filter with a shell option = %+v", res)
	}
}

func TestToolhostFzfSortOptionalNumericBindingAndClassification(t *testing.T) {
	catalog, err := toolcontract.LanguageV1()
	testutil.FailErr(t, "load language catalog", err)
	var fzfSpec toolcontract.CommandSpecification
	for _, cmd := range catalog.Commands {
		if cmd.Name == "fzf" {
			fzfSpec = cmd
			break
		}
	}
	if fzfSpec.Name != "fzf" {
		t.Fatal("catalog has no fzf command")
	}
	cases := []struct {
		name       string
		argv       []string
		wantValues []string
		wantFilter string
		wantNoSort bool
	}{
		{"long_attached", []string{"fzf", "--sort=0", "-f", "a"}, []string{"0"}, "a", true},
		{"long_separate", []string{"fzf", "--sort", "0", "-f", "a"}, []string{"0"}, "a", true},
		{"short_separate", []string{"fzf", "-s", "0", "-f", "a"}, []string{"0"}, "a", true},
		{"long_bare_before_flag", []string{"fzf", "--sort", "-f", "a"}, nil, "a", false},
		{"short_bare_before_flag", []string{"fzf", "-s", "-f", "a"}, nil, "a", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fields := make(commandprogram.Fields, len(tc.argv))
			for i, w := range tc.argv {
				fields[i] = commandprogram.Field{Value: w}
			}
			bound, bindErr := (commandprogram.CatalogBinder{}).Bind(fzfSpec, fields)
			testutil.FailErr(t, "Bind "+tc.name, bindErr)
			var gotSort []string
			var gotFilter string
			for _, item := range bound.Items {
				if item.Option == nil {
					continue
				}
				switch item.Option.Key {
				case "-s", "--sort":
					for _, v := range item.Option.Values {
						gotSort = append(gotSort, v.Value)
					}
				case "-f", "--filter":
					if len(item.Option.Values) == 1 {
						gotFilter = item.Option.Values[0].Value
					}
				}
			}
			if !slices.Equal(gotSort, tc.wantValues) || gotFilter != tc.wantFilter {
				t.Fatalf("Bind(%v): sort=%v filter=%q, want sort=%v filter=%q",
					tc.argv, gotSort, gotFilter, tc.wantValues, tc.wantFilter)
			}
			classified, clsErr := commandmode.ClassifyFzfInvocation(tc.argv, map[string]string{}, nil, true)
			testutil.FailErr(t, "ClassifyFzfInvocation "+tc.name, clsErr)
			if !classified.Known || classified.Mode != commandmode.FzfModeReadOnly {
				t.Fatalf("ClassifyFzfInvocation(%v) = (known=%v, mode=%q), want (true, read-only)",
					tc.argv, classified.Known, classified.Mode)
			}
			if classified.Options.NoSort != tc.wantNoSort {
				t.Fatalf("ClassifyFzfInvocation(%v) Options.NoSort=%v, want %v",
					tc.argv, classified.Options.NoSort, tc.wantNoSort)
			}
		})
	}
}

func TestToolhostFzfPipelineRefusalPreservedAcrossStageOrderings(t *testing.T) {
	t.Setenv("PATH", "")

	cases := []struct {
		name               string
		stage1             string
		wantCode           string
		wantPath           string
		wantZeroFzfPrepare bool
	}{
		{
			name:               "option_not_carried_out",
			stage1:             "fzf --bench 1s -f crsbr",
			wantCode:           "COMMAND_OPTION_UNSUPPORTED",
			wantZeroFzfPrepare: true,
		},
		{
			name:     "missing_option_file_not_found",
			stage1:   "FZF_DEFAULT_OPTS_FILE=missing.opts fzf -f alpha",
			wantCode: "READ_PATH_NOT_FOUND",
			wantPath: "missing.opts",
		},
	}

	for _, tc := range cases {
		for _, stage1First := range []bool{false, true} {
			orderName := "stage0_first"
			if stage1First {
				orderName = "stage1_refuses_first"
			}
			t.Run(tc.name+"/"+orderName, func(t *testing.T) {
				env := newPipeSemanticsEnv(t)
				for _, name := range []string{"in.txt", "stage0_done.txt", "stage0_second.txt", "stage1_gate.txt"} {
					// Keep stage files empty so stage0_first completes without blocking on
					// the unbuffered rendezvous pipe while stage1_gate waits for stage0_done.
					testutil.FailErr(t, "write "+name, os.WriteFile(filepath.Join(env.Dir, name), nil, 0o600))
				}
				obs := installFzfPipelineOrderingObserver(env, stage1First)
				cmd := "{ cat in.txt; cat stage0_done.txt; } | { cat stage1_gate.txt; " + tc.stage1 + "; }"
				if stage1First {
					cmd = "{ cat in.txt; cat stage0_second.txt; } | " + tc.stage1
				}
				out, err := env.Call(t, t.Context(), cmd)

				obs.assertOrderingAndBoundary(t, stage1First, tc.wantZeroFzfPrepare)
				assertExactPipelineRefusalAndNoEffect(t, tc.name+"/"+orderName, out, err, tc.wantCode, tc.wantPath)
			})
		}
	}
}

type fzfPipelineOrderingObserver struct {
	mu               sync.Mutex
	events           []string
	peerClosed       bool
	barrierErr       error
	stage0Done       chan struct{}
	stage0DoneOnce   sync.Once
	externalLaunches atomic.Int32
	fzfPrepares      atomic.Int32
}

func (o *fzfPipelineOrderingObserver) record(ev string) {
	o.mu.Lock()
	o.events = append(o.events, ev)
	o.mu.Unlock()
}

func (o *fzfPipelineOrderingObserver) assertOrderingAndBoundary(t *testing.T, stage1First, wantZeroFzfPrepare bool) {
	t.Helper()
	o.mu.Lock()
	gotEvents := slices.Clone(o.events)
	peerClosed := o.peerClosed
	barrierErr := o.barrierErr
	o.mu.Unlock()

	if barrierErr != nil {
		t.Fatalf("synchronization barrier failed: %v", barrierErr)
	}
	if stage1First {
		if !peerClosed {
			t.Fatal("expected actual commandprogram.ErrConsumerClosed peer closure before stage 0 second command")
		}
		want := []string{"peer_closed", "stage0_second_after_close"}
		if !slices.Equal(gotEvents, want) {
			t.Fatalf("stage1_refuses_first events = %v, want %v", gotEvents, want)
		}
	} else {
		want := []string{"stage0_done", "stage1_enter"}
		if !slices.Equal(gotEvents, want) {
			t.Fatalf("stage0_first events = %v, want %v", gotEvents, want)
		}
	}
	if launches := o.externalLaunches.Load(); launches != 0 {
		t.Fatalf("expected 0 external launches at execution boundary, got %d", launches)
	}
	if wantZeroFzfPrepare && o.fzfPrepares.Load() != 0 {
		t.Fatalf("expected 0 fzf Prepare calls for catalog-rejected option, got %d", o.fzfPrepares.Load())
	}
}

func assertExactPipelineRefusalAndNoEffect(t *testing.T, label, out string, err error, wantCode, wantPath string) {
	t.Helper()
	if err != nil {
		var rej *toolrejection.ToolReject
		if !errors.As(err, &rej) || rej.Code.String() != wantCode {
			t.Fatalf("%s: err = %v, want structured %s", label, err, wantCode)
		}
		if out != "" {
			t.Fatalf("%s: expected empty output on ToolReject, got %q", label, out)
		}
		if wantPath != "" {
			if gotPath, _ := rej.Data["path"].(string); gotPath != wantPath {
				t.Fatalf("%s: path = %q, want %q", label, gotPath, wantPath)
			}
		}
		if completed, ok := rej.Data["program_completed_effects"].(int); ok && completed != 0 {
			t.Fatalf("%s: program_completed_effects = %d, want 0", label, completed)
		}
		return
	}
	res := decodePipeOutcome(t, out)
	if res.Status == 0 || res.Stdout != "" || res.Refusal == nil || res.Refusal.Code != wantCode {
		t.Fatalf("%s: outcome = %+v, want refusal %s with empty stdout", label, res, wantCode)
	}
	if res.CompletedEffects != 0 || res.UncertainEffects != 0 {
		t.Fatalf("%s: expected zero effects, got completed=%d uncertain=%d",
			label, res.CompletedEffects, res.UncertainEffects)
	}
	if wantPath != "" {
		if gotPath, _ := res.Refusal.Details["path"].(string); gotPath != wantPath {
			t.Fatalf("%s: refusal path = %q, want %q", label, gotPath, wantPath)
		}
	}
}

func installFzfPipelineOrderingObserver(env *pipeSemanticsEnv, stage1First bool) *fzfPipelineOrderingObserver {
	obs := &fzfPipelineOrderingObserver{stage0Done: make(chan struct{})}
	baseOwners := env.Runtime.Owners
	env.Runtime.Owners = func(tc tools.ToolContext, paths *projectpaths.ProgramPaths, memory *toolcontract.ProgramMemory, admission tooloutput.SpillAdmission) (command.ProgramOwners, error) {
		owners, err := baseOwners(tc, paths, memory, admission)
		if err != nil {
			return owners, err
		}
		origLaunch := owners.DeclareLaunch
		owners.DeclareLaunch = func(ctx context.Context, tc tools.ToolContext, executionID, cwd string, argv []string) error {
			obs.externalLaunches.Add(1)
			if origLaunch != nil {
				return origLaunch(ctx, tc, executionID, cwd, argv)
			}
			return nil
		}
		origFzf := owners.Natives["fzf"]
		origFzfPrepare := origFzf.Prepare
		origFzf.Prepare = func(ctx context.Context, frame *projectpaths.ProgramPaths, dispatch commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
			obs.fzfPrepares.Add(1)
			return origFzfPrepare(ctx, frame, dispatch, request)
		}
		owners.Natives["fzf"] = origFzf

		origCat := owners.Natives["cat"]
		origCatPrepare := origCat.Prepare
		origCat.Prepare = func(ctx context.Context, frame *projectpaths.ProgramPaths, dispatch commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
			prepared, err := origCatPrepare(ctx, frame, dispatch, request)
			if err != nil {
				return prepared, err
			}
			var target string
			if len(request.Argv) > 1 {
				target = request.Argv[1].Value
			}
			origInvoke := prepared.Invoke
			prepared.Invoke = func(ctx context.Context, admitted tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
				switch {
				case stage1First && target == "in.txt":
					chunk := make([]byte, 4096)
					for {
						if _, werr := streams.Output.Write(chunk); werr != nil {
							obs.mu.Lock()
							if errors.Is(werr, commandprogram.ErrConsumerClosed) {
								obs.peerClosed = true
								obs.events = append(obs.events, "peer_closed")
							} else {
								obs.barrierErr = fmt.Errorf("expected commandprogram.ErrConsumerClosed on peer closure, got %w", werr)
							}
							obs.mu.Unlock()
							if !errors.Is(werr, commandprogram.ErrConsumerClosed) {
								return toolcontract.ProducerResult{Status: 2, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectNone}, werr
							}
							return toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.EffectNone}, nil
						}
						if ctxErr := ctx.Err(); ctxErr != nil {
							obs.mu.Lock()
							obs.barrierErr = fmt.Errorf("context canceled before peer pipe closure: %w", ctxErr)
							obs.mu.Unlock()
							return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, ctxErr
						}
					}
				case stage1First && target == "stage0_second.txt":
					obs.record("stage0_second_after_close")
					return toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.EffectNone}, nil
				case !stage1First && target == "stage0_done.txt":
					res, invokeErr := origInvoke(ctx, admitted, streams)
					if invokeErr != nil || res.Status != 0 || res.Terminal != toolcontract.ProducerCompleted || !res.Complete {
						obs.mu.Lock()
						obs.barrierErr = fmt.Errorf("stage0_done did not complete cleanly: status=%d terminal=%q complete=%v err=%w", res.Status, res.Terminal, res.Complete, invokeErr)
						obs.mu.Unlock()
					} else {
						obs.record("stage0_done")
					}
					obs.stage0DoneOnce.Do(func() { close(obs.stage0Done) })
					return res, invokeErr
				case !stage1First && target == "stage1_gate.txt":
					select {
					case <-obs.stage0Done:
						obs.record("stage1_enter")
						return toolcontract.ProducerResult{Status: 0, Terminal: toolcontract.ProducerCompleted, Complete: true, EffectCertainty: toolcontract.EffectNone}, nil
					case <-ctx.Done():
						obs.mu.Lock()
						obs.barrierErr = fmt.Errorf("stage1 gate canceled before stage0 finished: %w", ctx.Err())
						obs.mu.Unlock()
						return toolcontract.ProducerResult{Status: 130, Terminal: toolcontract.ProducerInterrupted, EffectCertainty: toolcontract.EffectNone}, ctx.Err()
					}
				default:
					return origInvoke(ctx, admitted, streams)
				}
			}
			return prepared, nil
		}
		owners.Natives["cat"] = origCat
		return owners, nil
	}
	return obs
}
