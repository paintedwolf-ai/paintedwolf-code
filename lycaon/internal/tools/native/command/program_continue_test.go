package command_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/coordinator/loopwake"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/session/processcontrol"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/command/programstages"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

func TestProgramContinuationPreservesSequenceAndOutput(t *testing.T) {
	for _, stop := range []bool{false, true} {
		t.Run(fmt.Sprint("stop=", stop), func(t *testing.T) {
			completed := make(chan bgprocess.Completion, 1)
			registry := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{
				Complete: func(_ context.Context, completion bgprocess.Completion) { completed <- completion },
			})
			registry.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))
			t.Cleanup(func() { _ = registry.Lifecycle.Close(context.Background()) })
			f := programtest.New(t, programtest.Options{Background: registry})
			clock := programtest.NewManualClock()
			startedAt := clock.Now()
			approval := &programApprovalPoller{entered: make(chan context.Context, 1), answer: make(chan struct{})}
			f.Runtime.Clock = clock
			out := &tools.ToolInvocationOut{}
			f.Configure = func(tc *tools.ToolContext) { tc.Effects.Out = out }
			runs := &recordedRuns{}
			f.Runtime.SourceRuns = runs
			entered, release, later := make(chan struct{}), make(chan struct{}), make(chan struct{})
			f.Runtime.Evaluate = func(ctx context.Context, _ commandsurface.ProgramSnapshot, ports commandprogram.EvaluationPorts) (commandprogram.ProgramOutcome, error) {
				if _, err := hitl.WaitForCheckpoint(ctx, approval, "approval"); err != nil {
					return commandprogram.ProgramOutcome{Status: 130}, err
				}
				fmt.Fprint(ports.Streams.Output, "listening\n")
				close(entered)
				select {
				case <-release:
				case <-ctx.Done():
					return commandprogram.ProgramOutcome{Status: 130}, ctx.Err()
				}
				close(later)
				fmt.Fprint(ports.Streams.Output, "later statement\n")
				fmt.Fprint(ports.Streams.Error, "statement error\n")
				return commandprogram.ProgramOutcome{Status: 7}, nil
			}
			caller, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan callResult, 1)
			go func() {
				defer close(done)
				s, e := f.CallArgs(t, caller, map[string]any{"command": "server; later"})
				done <- callResult{s, e}
			}()
			awaitProgramSignal(t, "approval checkpoint", approval.entered, done)
			const approvalWait = 50 * time.Second
			clock.Advance(approvalWait)
			close(approval.answer)
			awaitProgramSignal(t, "evaluator entry", entered, done)
			clock.Advance(toolcontract.ProgramInlineWait - time.Second)
			select {
			case got, ok := <-done:
				if !ok {
					t.Fatal("returned early without result")
				}
				t.Fatalf("returned early: %+v", got)
			default:
			}
			clock.Advance(time.Second)
			got := awaitProgramResult(t, done)
			testutil.FailErr(t, "continue program", got.err)
			var running command.RunningProgramResult
			testutil.FailErr(t, "decode handle", json.Unmarshal([]byte(got.content), &running))
			if running.State != "running" || running.Handle == "" {
				t.Fatalf("result %+v", running)
			}
			if out.SourceRun != nil || len(runs.recorded()) != 0 || out.CommandProgram == nil || out.CommandProgram.State != "running" {
				t.Fatalf("running program claimed completion: %+v", out)
			}
			if _, err := f.Background.Snapshot(t.Context(), "another-session", running.Handle, 4096); err == nil {
				t.Fatal("another session inspected the handle")
			}
			cancel()
			select {
			case <-later:
				t.Fatal("continuation ran the later statement early")
			default:
			}
			snap, err := f.Background.Snapshot(t.Context(), f.Session, running.Handle, 4096)
			testutil.FailErr(t, "inspect live output", err)
			if snap.HasExit || snap.Output != "stdout: listening\n" {
				t.Fatalf("live snapshot %+v", snap)
			}
			const backgroundTime = 5 * time.Second
			clock.Advance(backgroundTime)
			if stop {
				_, err = f.Background.Lifecycle.Stop(f.Session, running.Handle, bgprocess.TerminationStoppedByAgent)
				testutil.FailErr(t, "stop original program", err)
			} else {
				close(release)
			}
			status, _, err := f.Background.Lifecycle.Wait(t.Context(), f.Session, running.Handle)
			testutil.FailErr(t, "join continuation", err)
			if !stop && status != 7 {
				t.Fatalf("status %d", status)
			}
			snap, err = f.Background.Snapshot(t.Context(), f.Session, running.Handle, 4096)
			testutil.FailErr(t, "inspect completed output", err)
			stdout, stderr := continuationStreams(t, f, running.Handle)
			if !snap.OutputScreened || (!stop && stdout != "listening\nlater statement\n") {
				t.Fatalf("screened=%t stdout=%q", snap.OutputScreened, stdout)
			}
			wantStderr := ""
			if !stop {
				wantStderr = "statement error\n"
			}
			if stderr != wantStderr {
				t.Fatalf("stderr = %q, want %q", stderr, wantStderr)
			}
			completion := testutil.Receive(t, "job completion", completed)
			if !completion.StartedAt.Equal(startedAt) || completion.PersonWait != approvalWait || completion.RunTime() != toolcontract.ProgramInlineWait+backgroundTime {
				t.Fatalf("job timing start=%v waited=%v run=%v", completion.StartedAt, completion.PersonWait, completion.RunTime())
			}
			if completion.ExitCode != status || completion.Tail != snap.Output {
				t.Fatalf("job completion exit=%d tail=%q, snapshot exit=%d output=%q", completion.ExitCode, completion.Tail, status, snap.Output)
			}
			report := processcontrol.CommandCompletionDigest(completion)
			wait := loopwake.WaitEndedText(awaitstore.Condition{Kind: "process_done", Outcome: "satisfied", Report: report})
			tail := strings.TrimSpace(snap.Output)
			if !strings.HasSuffix(report, "\ntail:\n"+tail) || !strings.HasSuffix(wait, "\n\n"+report) {
				t.Fatalf("completion tail=%q report=%q wait=%q", tail, report, wait)
			}
			if out.SourceRun != nil || out.CommandProgram.State != "running" {
				t.Fatal("completion changed returned call effects")
			}
			if len(runs.recorded()) != 1 {
				t.Fatalf("completion recorded %d runs", len(runs.recorded()))
			}
			if stop {
				select {
				case <-later:
					t.Fatal("stop ran later statement")
				default:
				}
			}
			if clock.Pending() != 0 {
				t.Fatalf("retained %d timers", clock.Pending())
			}
		})
	}
}

func TestProgramContinuationRegistrationFailureInterruptsOriginal(t *testing.T) {
	f := programtest.New(t, programtest.Options{})
	clock := programtest.NewManualClock()
	f.Runtime.Clock = clock
	entered, interrupted := make(chan struct{}), make(chan struct{})
	f.Runtime.Evaluate = func(ctx context.Context, _ commandsurface.ProgramSnapshot, _ commandprogram.EvaluationPorts) (commandprogram.ProgramOutcome, error) {
		close(entered)
		<-ctx.Done()
		close(interrupted)
		return commandprogram.ProgramOutcome{Status: 130}, ctx.Err()
	}
	testutil.FailErr(t, "close continuation registry", f.Background.Lifecycle.Close(t.Context()))
	done := make(chan callResult, 1)
	go func() {
		defer close(done)
		s, e := f.CallArgs(t, t.Context(), map[string]any{"command": "server"})
		done <- callResult{s, e}
	}()
	awaitProgramSignal(t, "evaluator entry", entered, done)
	clock.Advance(toolcontract.ProgramInlineWait)
	got := awaitProgramResult(t, done)
	if got.err == nil {
		t.Fatal("closed registry returned a running handle")
	}
	<-interrupted
	if clock.Pending() != 0 {
		t.Fatalf("retained %d timers", clock.Pending())
	}
}

func TestProgramContinuationCallerCancellationStaysInline(t *testing.T) {
	f := programtest.New(t, programtest.Options{})
	clock := programtest.NewManualClock()
	f.Runtime.Clock = clock
	entered := make(chan struct{})
	f.Runtime.Evaluate = func(ctx context.Context, _ commandsurface.ProgramSnapshot, _ commandprogram.EvaluationPorts) (commandprogram.ProgramOutcome, error) {
		close(entered)
		<-ctx.Done()
		return commandprogram.ProgramOutcome{Status: 130}, ctx.Err()
	}
	caller, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan callResult, 1)
	go func() {
		defer close(done)
		s, e := f.CallArgs(t, caller, map[string]any{"command": "server"})
		done <- callResult{s, e}
	}()
	awaitProgramSignal(t, "evaluator entry", entered, done)
	cancel()
	clock.Advance(toolcontract.ProgramInlineWait)
	got := awaitProgramResult(t, done)
	if strings.Contains(got.content, `"handle"`) {
		t.Fatalf("canceled call promoted: %s", got.content)
	}
	if len(f.Background.ActiveJobs(f.Session)) != 0 {
		t.Fatal("canceled call left a background job")
	}
	if clock.Pending() != 0 {
		t.Fatalf("retained %d timers", clock.Pending())
	}
}

func TestProgramContinuationRunsRemainingStatementsOnce(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	calls := 0
	f := programtest.New(t, programtest.Options{Natives: func(string) map[string]command.NativeOperation {
		operation := firstLineOperation()
		prepare := operation.Prepare
		operation.Prepare = func(ctx context.Context, paths *projectpaths.ProgramPaths, dispatch commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
			prepared, err := prepare(ctx, paths, dispatch, request)
			if err != nil {
				return command.NativePrepared{}, err
			}
			prepared.Invoke = func(ctx context.Context, _ tools.ToolContext, _ commandprogram.Streams) (toolcontract.ProducerResult, error) {
				calls++
				close(entered)
				select {
				case <-release:
				case <-ctx.Done():
					return toolcontract.ProducerResult{Status: 130}, ctx.Err()
				}
				return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectNone}, nil
			}
			return prepared, nil
		}
		return map[string]command.NativeOperation{
			"echo": echoLineOperation(),
			"head": operation,
		}
	}})
	clock := programtest.NewManualClock()
	f.Runtime.Clock = clock
	done := make(chan callResult, 1)
	go func() {
		defer close(done)
		s, e := f.Call(t, t.Context(), "echo listening; head; echo later; exit 7")
		done <- callResult{s, e}
	}()
	awaitProgramSignal(t, "head invocation", entered, done)
	clock.Advance(toolcontract.ProgramInlineWait)
	got := awaitProgramResult(t, done)
	testutil.FailErr(t, "return continued evaluator", got.err)
	var running command.RunningProgramResult
	testutil.FailErr(t, "decode continued evaluator", json.Unmarshal([]byte(got.content), &running))
	probe, err := f.Call(t, t.Context(), "echo probe")
	testutil.FailErr(t, "inspect while original runs", err)
	if result := decodeOutcome(t, probe); result.Stdout != "probe\n" || result.Status != 0 {
		t.Fatalf("probe %+v", result)
	}
	snap, err := f.Background.Snapshot(t.Context(), f.Session, running.Handle, 4096)
	testutil.FailErr(t, "inspect held statement", err)
	if snap.Output != "stdout: listening\n" || snap.HasExit {
		t.Fatalf("early output %+v", snap)
	}
	close(release)
	status, _, err := f.Background.Lifecycle.Wait(t.Context(), f.Session, running.Handle)
	testutil.FailErr(t, "join original evaluator", err)
	snap, err = f.Background.Snapshot(t.Context(), f.Session, running.Handle, 4096)
	testutil.FailErr(t, "inspect final output", err)
	stdout, _ := continuationStreams(t, f, running.Handle)
	if status != 7 || calls != 1 || !snap.OutputScreened || stdout != "listening\nlater\n" {
		t.Fatalf("status=%d calls=%d output=%s", status, calls, snap.Output)
	}
}

func continuationStreams(t *testing.T, f *programtest.Fixture, handle string) (string, string) {
	t.Helper()
	snapshot, err := f.Background.Output.ReadCommandOutput(t.Context(), f.Session, handle, 0)
	testutil.FailErr(t, "read screened continuation streams", err)
	if snapshot.Output.Truncated {
		t.Fatal("continuation capture lost output")
	}
	var stdout, stderr strings.Builder
	for _, chunk := range snapshot.Output.Chunks {
		switch chunk.Stream {
		case "stdout":
			stdout.WriteString(chunk.Text)
		case "stderr":
			stderr.WriteString(chunk.Text)
		default:
			t.Fatalf("unexpected continuation output stream %q", chunk.Stream)
		}
	}
	return stdout.String(), stderr.String()
}

func echoLineOperation() command.NativeOperation {
	return command.NativeOperation{
		Tool: "read",
		Prepare: func(_ context.Context, _ *projectpaths.ProgramPaths, _ commandprogram.Dispatch, req commandprogram.OperationRequest) (command.NativePrepared, error) {
			bound, err := commandprogram.CatalogBinder{}.Bind(catalogSpec("echo"), req.Argv)
			if err != nil {
				return command.NativePrepared{}, err
			}
			line := strings.Join(req.Argv.Values()[1:], " ") + "\n"
			return command.NativePrepared{
				Review: bound.Review("read"),
				Invoke: func(_ context.Context, _ tools.ToolContext, streams commandprogram.Streams) (toolcontract.ProducerResult, error) {
					if _, err := io.WriteString(streams.Output, line); err != nil {
						return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectNone}, err
					}
					return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectNone}, nil
				},
			}, nil
		},
	}
}

func awaitProgramSignal[T any](t *testing.T, label string, signal <-chan T, done <-chan callResult) T {
	t.Helper()
	select {
	case v := <-signal:
		return v
	case got, ok := <-done:
		if !ok {
			t.Fatalf("command call exited before %s without returning a result", label)
		}
		t.Fatalf("command call exited before %s: err=%v content=%q", label, got.err, got.content)
		var zero T
		return zero
	case <-t.Context().Done():
		t.Fatalf("timed out waiting for %s: %v", label, t.Context().Err())
		var zero T
		return zero
	}
}

func awaitProgramResult(t *testing.T, done <-chan callResult) callResult {
	t.Helper()
	select {
	case got, ok := <-done:
		if !ok {
			t.Fatal("command call exited without returning a result")
		}
		return got
	case <-t.Context().Done():
		t.Fatalf("timed out waiting for command call: %v", t.Context().Err())
		return callResult{}
	}
}

// listenerLease is the sandbox of a program whose listeners the test sets.
type listenerLease struct {
	refusedLease
	// complete says that every listener is reported.
	complete bool
	changed  func()
	open     atomic.Pointer[[]uint16]
}

func (l *listenerLease) OnListening(changed func()) bool {
	l.changed = changed
	return l.complete
}

func (l *listenerLease) Listening(context.Context) ([]uint16, error) {
	if open := l.open.Load(); open != nil {
		return *open, nil
	}
	return nil, nil
}

// A program that listens on every port approved for it is handed over at once.
// Until then the inline wait holds it, and a call that asked for the end gets the end.
func TestAProgramIsHandedOverOnceItListensOnEveryApprovedPort(t *testing.T) {
	for _, tc := range []struct {
		name    string
		listens []uint16
		// closes are the ports it listened on and closed again.
		closes []uint16
		// anyPort is a grant that names no port.
		anyPort       bool
		limit         bool
		untilComplete bool
		lost          bool
	}{
		{name: "every port", listens: []uint16{9000, 8000}},
		{name: "one of two at the limit", listens: []uint16{9000}, limit: true},
		{name: "none at the limit", limit: true},
		{name: "every port and no report", listens: []uint16{8000, 9000}, lost: true},
		{name: "one of them closed again", listens: []uint16{9000}, closes: []uint16{8000}, limit: true},
		{name: "a free port of a grant for any", listens: []uint16{9000}, anyPort: true, limit: true},
		{name: "every port of a call that waits for the end", listens: []uint16{8000, 9000}, untilComplete: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newProgramFixture(t)
			clock := programtest.NewManualClock()
			f.Runtime.Clock = clock
			reported, release := make(chan struct{}), make(chan struct{})
			f.Runtime.Evaluate = func(ctx context.Context, _ commandsurface.ProgramSnapshot, ports commandprogram.EvaluationPorts) (commandprogram.ProgramOutcome, error) {
				if !tc.lost {
					fmt.Fprint(ports.Streams.Output, "serving\n")
				}
				lease := &listenerLease{complete: !tc.lost}
				report := confine.Report{ListenGranted: true, ListenPorts: []uint16{8000, 9000}}
				if tc.anyPort {
					report.ListenPorts = nil
				}
				settle := programstages.Attach(ctx, bgprocess.ProgramStage{
					Boundary: confine.Boundary{Applied: true}, Lease: lease,
					Report: report,
				})
				for _, port := range tc.closes {
					lease.open.Store(&[]uint16{port})
					lease.changed()
				}
				lease.open.Store(&tc.listens)
				switch {
				case tc.lost:
					fmt.Fprint(ports.Streams.Output, "serving\n")
				case lease.changed != nil:
					lease.changed()
				}
				close(reported)
				select {
				case <-release:
				case <-ctx.Done():
				}
				settle(bgprocess.StageEnd{})
				fmt.Fprint(ports.Streams.Output, "stopped\n")
				return commandprogram.ProgramOutcome{}, nil
			}
			done := make(chan callResult, 1)
			go func() {
				defer close(done)
				content, err := f.CallArgs(t, t.Context(), map[string]any{"command": "server", "until_complete": tc.untilComplete})
				done <- callResult{content, err}
			}()
			awaitProgramSignal(t, "listener reports", reported, done)
			if tc.limit {
				clock.Advance(toolcontract.ProgramInlineWait)
			}
			if tc.untilComplete {
				close(release)
			}
			got := awaitProgramResult(t, done)
			testutil.FailErr(t, "return from the server", got.err)
			if tc.untilComplete {
				if outcome := decodeOutcome(t, got.content); outcome.State != "completed" || outcome.Stdout != "serving\nstopped\n" {
					t.Fatalf("result = %s, want the program's end", got.content)
				}
				return
			}
			var running command.RunningProgramResult
			testutil.FailErr(t, "decode running server", json.Unmarshal([]byte(got.content), &running))
			want := slices.Sorted(slices.Values(tc.listens))
			if tc.anyPort {
				want = nil
			}
			if running.State != "running" || !slices.Equal(running.ListeningPorts, want) {
				t.Fatalf("result = %s, want a running program on ports %v", got.content, want)
			}
			if len(running.Chunks) != 1 || running.Chunks[0].Text != "serving\n" || running.UnreadBytes != 0 {
				t.Fatalf("output so far = %+v", running)
			}
			close(release)
			_, _, err := f.Background.Lifecycle.Wait(t.Context(), f.Session, running.Handle)
			testutil.FailErr(t, "join the server", err)
			rest, err := f.Background.Output.ReadCommandOutput(t.Context(), f.Session, running.Handle, running.OutputCursor)
			testutil.FailErr(t, "read on from the cursor", err)
			if len(rest.Output.Chunks) != 1 || rest.Output.Chunks[0].Text != "stopped\n" {
				t.Fatalf("output after the cursor = %+v", rest.Output.Chunks)
			}
		})
	}
}

// However much a program printed, the shown output and a read from its cursor
// give every byte once.
func TestHandedOverOutputContinuesAtItsCursor(t *testing.T) {
	for _, tc := range []struct{ name, output string }{
		{"none", ""},
		{"lines past the window", strings.Repeat("a line of start-up output\n", 8000)},
		{"one line past the window", strings.Repeat("\u00e9", 100_000)},
		{"bytes that are no text past the window", strings.Repeat("\u00e9\x80\xff", 30_000)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newProgramFixture(t)
			clock := programtest.NewManualClock()
			f.Runtime.Clock = clock
			printed, release := make(chan struct{}), make(chan struct{})
			f.Runtime.Evaluate = func(ctx context.Context, _ commandsurface.ProgramSnapshot, ports commandprogram.EvaluationPorts) (commandprogram.ProgramOutcome, error) {
				_, err := io.WriteString(ports.Streams.Output, tc.output)
				close(printed)
				select {
				case <-release:
				case <-ctx.Done():
				}
				return commandprogram.ProgramOutcome{}, err
			}
			done := make(chan callResult, 1)
			go func() {
				defer close(done)
				content, err := f.call(t, t.Context(), "server")
				done <- callResult{content, err}
			}()
			awaitProgramSignal(t, "start-up output", printed, done)
			clock.Advance(toolcontract.ProgramInlineWait)
			got := awaitProgramResult(t, done)
			testutil.FailErr(t, "hand over the program", got.err)
			var running command.RunningProgramResult
			testutil.FailErr(t, "decode running program", json.Unmarshal([]byte(got.content), &running))
			close(release)
			rest, err := f.Background.Output.ReadCommandOutput(t.Context(), f.Session, running.Handle, running.OutputCursor)
			testutil.FailErr(t, "read on from the cursor", err)
			var shown, later strings.Builder
			for _, chunk := range running.Chunks {
				shown.WriteString(chunk.Text)
			}
			for _, chunk := range rest.Output.Chunks {
				later.WriteString(chunk.Text)
			}
			// JSON carries a byte that is no text as the replacement character.
			carried := func(text string) string { return string([]rune(text)) }
			before, after := tc.output[:running.OutputCursor], tc.output[running.OutputCursor:]
			if len(before) > command.CommandOutputBudget(0) || carried(shown.String()) != carried(before) || carried(later.String()) != carried(after) || running.UnreadBytes != int64(len(after)) {
				t.Fatalf("shown %d bytes, %d after the cursor, %d said to be unread, of %d cut at %d", shown.Len(), later.Len(), running.UnreadBytes, len(tc.output), running.OutputCursor)
			}
			_, _, err = f.Background.Lifecycle.Wait(t.Context(), f.Session, running.Handle)
			testutil.FailErr(t, "join the program", err)
		})
	}
}
