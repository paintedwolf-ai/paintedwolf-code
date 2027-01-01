package command_test

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/agentpresence"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/commandprogram"
	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testsecret"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/exposure"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/native/command/programstages"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// effectStage is what the `head` stage does on its nth invocation.
type effectStage func(call int, tc tools.ToolContext) error

// effectFixture binds `head` to a stage that records effects on its own
// outputs, and collects the call's outputs.
func effectFixture(t *testing.T, stage effectStage) (*programtest.Fixture, *tools.ToolInvocationOut) {
	t.Helper()
	var calls atomic.Int32
	f := programtest.New(t, programtest.Options{Natives: func(string) map[string]command.NativeOperation {
		operation := firstLineOperation()
		prepare := operation.Prepare
		operation.Prepare = func(ctx context.Context, paths *projectpaths.ProgramPaths, dispatch commandprogram.Dispatch, request commandprogram.OperationRequest) (command.NativePrepared, error) {
			prepared, err := prepare(ctx, paths, dispatch, request)
			prepared.Invoke = func(_ context.Context, tc tools.ToolContext, _ commandprogram.Streams) (toolcontract.ProducerResult, error) {
				if err := stage(int(calls.Add(1)), tc); err != nil {
					return toolcontract.ProducerResult{Status: 1, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectNone}, err
				}
				return toolcontract.ProducerResult{Terminal: toolcontract.ProducerCompleted, Complete: true, PublicationEligible: true, EffectCertainty: toolcontract.EffectNone}, nil
			}
			return prepared, err
		}
		return map[string]command.NativeOperation{"head": operation}
	}})
	out := &tools.ToolInvocationOut{}
	f.Configure = func(tc *tools.ToolContext) { tc.Effects.Out = out }
	return f, out
}

func recordEdit(tc tools.ToolContext, path string) {
	tc.Effects.Out.RecordFileEdit(api.FileEditSnapshot{Path: path, After: "after"})
}

func recordEveryEffect(tc tools.ToolContext) {
	recordEdit(tc, "a.go")
	tc.Effects.Out.Listener = &api.LoopbackListenerFact{}
	tc.Effects.Out.SourceReads = append(tc.Effects.Out.SourceReads, agentpresence.Read{Target: agentpresence.Target{RootID: "root", Path: "a.go"}})
	tc.Effects.Out.SourceContext = &api.SourceContext{Locations: []api.NavigationTarget{
		{ProjectID: "project", RootID: "root", Path: "a.go", EntryKind: api.NavigationEntryKindFile},
	}}
}

// editedPath is the one file the call's outputs hold an edit for.
func editedPath(out *tools.ToolInvocationOut) string {
	if len(out.FileEdits) != 1 {
		return ""
	}
	return out.FileEdits[0].Path
}

func TestProgramCarriesStageEffectsToItsCall(t *testing.T) {
	f, out := effectFixture(t, func(_ int, tc tools.ToolContext) error {
		recordEveryEffect(tc)
		return nil
	})
	raw, err := f.Call(t, t.Context(), "head")
	testutil.FailErr(t, "run program", err)
	if outcome := decodeOutcome(t, raw); outcome.Status != 0 {
		t.Fatalf("outcome %+v", outcome)
	}
	if editedPath(out) != "a.go" || out.Listener == nil || len(out.SourceReads) != 1 ||
		out.SourceContext == nil || len(out.SourceContext.Locations) != 1 || out.CommandProgram == nil {
		t.Fatalf("call outputs lost a stage effect: edit=%q listener=%v reads=%d context=%+v receipt=%v",
			editedPath(out), out.Listener != nil, len(out.SourceReads), out.SourceContext, out.CommandProgram != nil)
	}
}

// An effect that already happened is recorded whether its stage, or a later
// statement, fails.
func TestProgramCarriesEffectsOfFailedWork(t *testing.T) {
	for name, tc := range map[string]struct {
		source string
		fail   bool
	}{
		"stage fails after writing": {source: "head", fail: true},
		"later statement fails":     {source: "head; exit 3"},
	} {
		t.Run(name, func(t *testing.T) {
			f, out := effectFixture(t, func(_ int, stage tools.ToolContext) error {
				recordEveryEffect(stage)
				if tc.fail {
					return errors.New("stage failed after writing")
				}
				return nil
			})
			raw, err := f.Call(t, t.Context(), tc.source)
			if tc.fail {
				if err == nil {
					outcome := decodeOutcome(t, raw)
					if outcome.State == api.CommandProgramStateCompleted && outcome.Status == 0 {
						t.Fatalf("stage failure reported clean success: %+v", outcome)
					}
				}
			} else {
				testutil.FailErr(t, "run failing statement program", err)
				outcome := decodeOutcome(t, raw)
				if outcome.Status != 3 {
					t.Fatalf("later statement exit status = %d, want 3 (outcome=%+v)", outcome.Status, outcome)
				}
			}
			if editedPath(out) != "a.go" || out.Listener == nil || len(out.SourceReads) != 1 || out.SourceContext == nil {
				t.Fatalf("failed work dropped a recorded effect: edit=%q listener=%v reads=%d context=%+v",
					editedPath(out), out.Listener != nil, len(out.SourceReads), out.SourceContext)
			}
		})
	}
}

// A call that returns while its program runs carries what the program did so
// far; later effects stay off that call's outputs.
func TestBackgroundedProgramCarriesEffectsRecordedBeforeItsCallReturned(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	f, out := effectFixture(t, func(call int, tc tools.ToolContext) error {
		if call == 1 {
			recordEveryEffect(tc)
			return nil
		}
		close(entered)
		<-release
		recordEdit(tc, "late.go")
		return nil
	})
	clock := programtest.NewManualClock()
	f.Runtime.Clock = clock
	done := make(chan callResult, 1)
	go func() {
		s, e := f.Call(t, t.Context(), "head; head")
		done <- callResult{s, e}
	}()
	<-entered
	clock.Advance(toolcontract.ProgramInlineWait)
	got := <-done
	testutil.FailErr(t, "return running program", got.err)
	var running command.RunningProgramResult
	testutil.FailErr(t, "decode running program", json.Unmarshal([]byte(got.content), &running))
	if running.State != "running" || editedPath(out) != "a.go" || out.Listener == nil || len(out.SourceReads) != 1 || out.SourceContext == nil {
		t.Fatalf("running result %+v lost an earlier effect: edit=%q listener=%v reads=%d context=%+v",
			running, editedPath(out), out.Listener != nil, len(out.SourceReads), out.SourceContext)
	}
	close(release)
	_, _, err := f.Background.Lifecycle.Wait(t.Context(), f.Session, running.Handle)
	testutil.FailErr(t, "join program", err)
	if editedPath(out) != "a.go" || len(out.SourceReads) != 1 {
		t.Fatalf("an effect recorded after the call returned reached its outputs: edit=%q reads=%d", editedPath(out), len(out.SourceReads))
	}
}

func TestParkedProgramCarriesEffectsRecordedBeforeItParked(t *testing.T) {
	waiting := programtest.NewWaitingProgram(programtest.NewManualClock(), programtest.SleepState(120*time.Second))
	f, out := effectFixture(t, func(_ int, tc tools.ToolContext) error {
		recordEveryEffect(tc)
		return nil
	})
	parking := newRecordingParking()
	f.Runtime.Clock, f.Runtime.Parking = waiting.Clock, parking
	// The program runs its statements, then waits as `sleep` would.
	f.Runtime.Evaluate = func(ctx context.Context, snapshot commandsurface.ProgramSnapshot, ports commandprogram.EvaluationPorts) (commandprogram.ProgramOutcome, error) {
		if outcome, err := commandprogram.Evaluate(ctx, snapshot, ports); err != nil {
			return outcome, err
		}
		return waiting.Evaluate(ctx, snapshot, ports)
	}
	raw, err := f.Call(t, t.Context(), "head")
	testutil.FailErr(t, "park program", err)
	var parked command.ParkedProgramResult
	testutil.FailErr(t, "decode parked program", json.Unmarshal([]byte(raw), &parked))
	recorded := <-parking.parked
	if parked.State != "parked" || editedPath(out) != "a.go" || out.Listener == nil || len(out.SourceReads) != 1 || out.SourceContext == nil {
		t.Fatalf("parked result %+v lost an earlier effect: edit=%q listener=%v reads=%d context=%+v",
			parked, editedPath(out), out.Listener != nil, len(out.SourceReads), out.SourceContext)
	}
	waiting.EndWait()
	settled := <-recorded.settled
	testutil.FailErr(t, "settle parked program", settled.err)
}

type recordedEffects struct {
	mu    sync.Mutex
	calls []string
}

func (r *recordedEffects) AppendProgramEffects(_ context.Context, sessionID, toolCallID string, effects tools.ProgramEffects) {
	r.mu.Lock()
	defer r.mu.Unlock()
	paths := make([]string, 0, len(effects.FileEdits))
	for _, edit := range effects.FileEdits {
		paths = append(paths, edit.Path)
	}
	if effects.SourceContext != nil {
		for _, target := range effects.SourceContext.Locations {
			paths = append(paths, target.Path)
		}
	}
	r.calls = append(r.calls, sessionID+"/"+toolCallID+":"+strings.Join(paths, ","))
}

func (r *recordedEffects) recorded() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.calls...)
}

// Late edits and their source locations reach the originating call once.
func TestBackgroundedProgramHandsItsLaterEditsToTheCallsStoredResult(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	f, out := effectFixture(t, func(call int, tc tools.ToolContext) error {
		if call == 1 {
			recordEdit(tc, "a.go")
			return nil
		}
		close(entered)
		<-release
		recordEveryEffect(tc)
		recordEdit(tc, "late.go")
		return nil
	})
	effects := &recordedEffects{}
	clock := programtest.NewManualClock()
	f.Runtime.Clock, f.Runtime.Effects = clock, effects
	done := make(chan callResult, 1)
	go func() {
		s, e := f.Call(t, t.Context(), "head; head")
		done <- callResult{s, e}
	}()
	<-entered
	clock.Advance(toolcontract.ProgramInlineWait)
	got := <-done
	testutil.FailErr(t, "return running program", got.err)
	var running command.RunningProgramResult
	testutil.FailErr(t, "decode running program", json.Unmarshal([]byte(got.content), &running))
	close(release)
	_, _, err := f.Background.Lifecycle.Wait(t.Context(), f.Session, running.Handle)
	testutil.FailErr(t, "join program", err)
	// The second stage rewrote a.go and wrote late.go after the call returned.
	if want := []string{f.Session + "/model-call-1:a.go,late.go,a.go"}; !slices.Equal(effects.recorded(), want) {
		t.Fatalf("stored result received %v, want %v", effects.recorded(), want)
	}
	if editedPath(out) != "a.go" || out.Listener != nil || len(out.SourceReads) != 0 {
		t.Fatalf("later effects reached the returned call: edit=%q listener=%v reads=%d", editedPath(out), out.Listener != nil, len(out.SourceReads))
	}
}

func TestParkedProgramHandsItsLaterEditsToTheCallsStoredResult(t *testing.T) {
	waiting := programtest.NewWaitingProgram(programtest.NewManualClock(), programtest.SleepState(120*time.Second))
	f, out := effectFixture(t, func(_ int, tc tools.ToolContext) error {
		recordEdit(tc, "late.go")
		return nil
	})
	parking, effects := newRecordingParking(), &recordedEffects{}
	f.Runtime.Clock, f.Runtime.Parking, f.Runtime.Effects = waiting.Clock, parking, effects
	// The program waits as `sleep` would, then runs its statements.
	f.Runtime.Evaluate = func(ctx context.Context, snapshot commandsurface.ProgramSnapshot, ports commandprogram.EvaluationPorts) (commandprogram.ProgramOutcome, error) {
		if outcome, err := waiting.Evaluate(ctx, snapshot, ports); err != nil {
			return outcome, err
		}
		return commandprogram.Evaluate(ctx, snapshot, ports)
	}
	_, err := f.Call(t, t.Context(), "head")
	testutil.FailErr(t, "park program", err)
	recorded := <-parking.parked
	if len(out.FileEdits) != 0 {
		t.Fatalf("the parked result holds %+v before the program wrote", out.FileEdits)
	}
	waiting.EndWait()
	settled := <-recorded.settled
	testutil.FailErr(t, "settle parked program", settled.err)
	if want := []string{f.Session + "/model-call-1:late.go"}; !slices.Equal(effects.recorded(), want) {
		t.Fatalf("stored result received %v, want %v", effects.recorded(), want)
	}
}

func TestBackgroundedProgramCarriesKnownFeedbackBeforeItsCallReturned(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	f, out := effectFixture(t, func(call int, tc tools.ToolContext) error {
		if call == 1 {
			tc.Effects.DatabaseLimits.Add(3, false)
			tc.Effects.GitNoRepository.Store(true)
			return nil
		}
		close(entered)
		<-release
		tc.Effects.DatabaseLimits.Add(4, true)
		return nil
	})
	clock := programtest.NewManualClock()
	f.Runtime.Clock = clock
	done := make(chan callResult, 1)
	go func() {
		s, e := f.Call(t, t.Context(), "head; head")
		done <- callResult{s, e}
	}()
	<-entered
	clock.Advance(toolcontract.ProgramInlineWait)
	got := <-done
	testutil.FailErr(t, "return running program", got.err)
	var running command.RunningProgramResult
	testutil.FailErr(t, "decode running program", json.Unmarshal([]byte(got.content), &running))
	if running.State != "running" {
		t.Fatalf("running result = %+v", running)
	}
	if !out.Facts.HasCode(policycode.CommandDatabaseLimitedFiles) {
		t.Fatalf("backgrounded program omitted database-limit feedback: %+v", out.Facts)
	}
	details := out.Facts.FeedbackFor(policycode.CommandDatabaseLimitedFiles).Details
	if details["database_limited_files"] != int64(3) || details["database_limited_prefix"] != true {
		t.Fatalf("database-limit details = %+v, want files=3 prefix=true", details)
	}
	if !out.Facts.HasCode(policycode.GitNoRepositoryOnWriteLeg) {
		t.Fatalf("backgrounded program omitted git-no-repo feedback: %+v", out.Facts)
	}
	countFeedback := func(code policycode.Code) int {
		n := 0
		for _, item := range out.Facts.Feedback {
			if item.Code == code.String() {
				n++
			}
		}
		return n
	}
	if countFeedback(policycode.CommandDatabaseLimitedFiles) != 1 || countFeedback(policycode.GitNoRepositoryOnWriteLeg) != 1 {
		t.Fatalf("expected each feedback once, got %+v", out.Facts.Feedback)
	}
	close(release)
	_, _, err := f.Background.Lifecycle.Wait(t.Context(), f.Session, running.Handle)
	testutil.FailErr(t, "join program", err)
	if countFeedback(policycode.CommandDatabaseLimitedFiles) != 1 || countFeedback(policycode.GitNoRepositoryOnWriteLeg) != 1 {
		t.Fatalf("feedback duplicated after background job settled: %+v", out.Facts.Feedback)
	}
}

// writeBroken is a write with a fault and an edit that found no match.
func writeBroken(ctx context.Context, tc tools.ToolContext, path string) {
	recordEdit(tc, path)
	tc.LandedText(ctx, path, syntaxhealth.Before{}, "package p\nfunc (")
	tc.Effects.Out.WithLock(func(out *tools.ToolInvocationOut) {
		out.Facts = out.Facts.WithFeedback(policycode.EditDidNotMatch, map[string]any{"searched_all": []string{path}}, nil)
	})
}

// raisedFiles are the files that each of the two findings names.
func raisedFiles(feedback []api.ToolFeedback) map[string][]string {
	files := map[string][]string{}
	for _, item := range feedback {
		for _, list := range []string{"searched_all", "syntax_found"} {
			names, _ := item.Details[list].([]string)
			files[item.Code] = append(files[item.Code], names...)
		}
	}
	return files
}

// What a write raises after its call has returned is told once, at the end of
// the work that wrote, whichever way the work outlives the call.
func TestLateWritesAreToldAtTheEndOfTheirCommand(t *testing.T) {
	want := map[string][]string{
		policycode.EditDidNotMatch.String():     {"late.go"},
		policycode.SyntaxCheckFindings.String(): {"late.go"},
	}
	for _, way := range []string{"continued program", "parked program", "job of an ended program"} {
		t.Run(way, func(t *testing.T) {
			entered, release, wrote, finish := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
			f, out := effectFixture(t, func(call int, tc tools.ToolContext) error {
				if call == 1 {
					close(entered)
					<-release
					writeBroken(t.Context(), tc, "late.go")
					return nil
				}
				close(wrote)
				<-finish
				return nil
			})
			clock, parking, effects := programtest.NewManualClock(), newRecordingParking(), &recordedEffects{}
			f.Runtime.Clock, f.Runtime.Parking, f.Runtime.Effects = clock, parking, effects
			var parkedFacts guidance.ToolResultFacts
			f.Runtime.PostTool = func(_ context.Context, _ *api.Session, _ string, _ map[string]any, output string, _ int, raised guidance.ToolResultFacts) string {
				parkedFacts = raised
				return output
			}
			args := map[string]any{"command": "head; head"}
			switch way {
			case "parked program":
				args["until_complete"] = true
			case "job of an ended program":
				args["command"] = "{ head; head; } &"
			}
			done := make(chan callResult, 1)
			go func() {
				s, e := f.CallArgs(t, t.Context(), args)
				done <- callResult{s, e}
			}()
			<-entered
			if way != "job of an ended program" {
				clock.Advance(toolcontract.ProgramInlineWait)
			}
			got := <-done
			testutil.FailErr(t, "return before the write", got.err)
			close(release)
			// The edit is stored while the work goes on, so a stop cannot lose it.
			<-wrote
			stored := []string{f.Session + "/model-call-1:late.go"}
			if got := effects.recorded(); !slices.Equal(got, stored) {
				t.Errorf("stored result received %v before the end, want %v", got, stored)
			}
			jobs := f.Background.ActiveJobs(f.Session)
			close(finish)

			var told []api.ToolFeedback
			if way == "parked program" {
				settled := <-(<-parking.parked).settled
				testutil.FailErr(t, "settle the parked program", settled.err)
				told = parkedFacts.Feedback
			} else {
				var running command.RunningProgramResult
				testutil.FailErr(t, "decode the result", json.Unmarshal([]byte(got.content), &running))
				if way == "job of an ended program" {
					if len(jobs) != 1 {
						t.Fatalf("%d jobs run, want 1: %s", len(jobs), got.content)
					}
					running.Handle = jobs[0].Handle
				}
				_, _, err := f.Background.Lifecycle.Wait(t.Context(), f.Session, running.Handle)
				testutil.FailErr(t, "join the work", err)
				completion, ok := f.Completion(running.Handle)
				if !ok {
					t.Fatal("the work's end was not reported")
				}
				told = completion.Feedback
			}
			if got := raisedFiles(told); !reflect.DeepEqual(got, want) {
				t.Errorf("the end tells %v, want %v", got, want)
			}
			if early := raisedFiles(out.Facts.Feedback); len(early) != 0 {
				t.Errorf("the call that had returned tells %v", early)
			}
			if got := effects.recorded(); !slices.Equal(got, stored) {
				t.Errorf("stored result received %v, want the late edit once", got)
			}
		})
	}
}

// A job that ends before its program leaves its findings to the program's result.
func TestAJoinedJobsWritesAreToldByTheProgram(t *testing.T) {
	f, out := effectFixture(t, func(_ int, tc tools.ToolContext) error {
		writeBroken(t.Context(), tc, "a.go")
		return nil
	})
	var call tools.ToolContext
	f.Configure = func(tc *tools.ToolContext) {
		tc.Effects.Out = out
		call = *tc
	}
	raw, err := f.Call(t, t.Context(), "head & wait")
	testutil.FailErr(t, "run program", err)
	call.StateSyntaxFindings(t.Context())
	want := map[string][]string{policycode.EditDidNotMatch.String(): {"a.go"}, policycode.SyntaxCheckFindings.String(): {"a.go"}}
	if got := raisedFiles(out.Facts.Feedback); !reflect.DeepEqual(got, want) {
		t.Errorf("the result tells %v, want %v: %s", got, want, raw)
	}
}

// storedRow stores late effects in the chat that holds the call's result.
type storedRow struct {
	*transcript.Service
	sessionID string
}

func (r storedRow) AppendProgramEffects(ctx context.Context, _, toolCallID string, effects tools.ProgramEffects) {
	r.Service.AppendProgramEffects(ctx, r.sessionID, toolCallID, effects)
}

// The result of a finished command holds each edit once, and what its job does later joins it there.
func TestAFinishedCommandsEditsAreStoredOnce(t *testing.T) {
	original, big := "0", strings.Repeat("b", api.MaxFileEditBytes+1)
	release := make(chan struct{})
	f, out := effectFixture(t, func(call int, tc tools.ToolContext) error {
		if call == 1 {
			recordEdit(tc, "a.go")
			tc.Effects.Out.RecordFileEdit(api.FileEditSnapshot{Path: "big.go", Before: &original, After: big})
			return nil
		}
		<-release
		recordEdit(tc, "late.go")
		tc.Effects.Out.RecordFileEdit(api.FileEditSnapshot{Path: "big.go", Before: &big, After: original})
		return nil
	})
	chats := storetest.New(t, testdbseed.DefaultProjectID)
	chat, err := chats.Sessions.Create(t.Context(), api.CreateSessionRequest{ProviderID: "fixture", Model: "large"}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create chat", err)
	row := storedRow{transcript.New(chats.Sessions, chats.Transcript, chats.Turns, chats.People, nil), chat.ID}
	f.Runtime.Effects = row
	_, err = f.Call(t, t.Context(), "head; head &")
	testutil.FailErr(t, "run program", err)
	jobs := f.Background.ActiveJobs(f.Session)
	if len(jobs) != 1 {
		t.Fatalf("%d jobs run, want 1", len(jobs))
	}
	testutil.FailErr(t, "store result", row.Append(t.Context(), chat.ID, api.Message{ID: "row", Role: api.MessageRoleTool, Content: "{}", ToolResult: &api.ToolResult{
		Tool: "command", ToolCallID: "model-call-1", FileEdits: out.FileEdits, FileEditsOmitted: out.OmittedEdits.Count,
	}}))
	assertRow := func(when string, paths []string, omitted int) {
		t.Helper()
		stored, err := chats.Transcript.GetMessage(t.Context(), chat.ID, "row")
		testutil.FailErr(t, "read result", err)
		var got []string
		for _, edit := range stored.ToolResult.FileEdits {
			got = append(got, edit.Path)
		}
		if !slices.Equal(got, paths) || stored.ToolResult.FileEditsOmitted != omitted {
			t.Fatalf("%s the result holds %v with %d omitted, want %v with %d", when, got, stored.ToolResult.FileEditsOmitted, paths, omitted)
		}
	}
	assertRow("when the command has finished", []string{"a.go"}, 1)
	close(release)
	_, _, err = f.Background.Lifecycle.Wait(t.Context(), f.Session, jobs[0].Handle)
	testutil.FailErr(t, "join the job", err)
	assertRow("when its job has ended", []string{"a.go", "late.go"}, 0)
}

// A job that outlives its call still hides a secret that the command wrote before.
func TestAJobsSyntaxFeedbackHidesASecretItsCommandWrote(t *testing.T) {
	secret := "qv7" + strings.Repeat("Hk2mZ9xT4pL8wR3n", 2) + "B6yC1dF5gJ0sV7uK" + strings.Repeat("aE9iO4tXq8Wz5Nc3", 3)
	secrets := testsecret.New(t, "proj-1", "root-1", "sess-1")
	reference := secrets.Put(t, "service key", secret, secretcap.ScopeChat, secretcap.OriginGenerated).Reference
	resolved, err := secrets.Service.Resolve(t.Context(), map[string]any{"text": reference}, secretcap.ResolveContext{ProjectID: "proj-1", ChatSessionID: "root-1", SessionID: "sess-1"})
	testutil.FailErr(t, "resolve the secret", err)
	sound, release := `{"key":"`+secret+"\"}\n", make(chan struct{})
	f, out := effectFixture(t, func(call int, tc tools.ToolContext) error {
		if call == 1 {
			tc.Effects.Secrets = resolved
			tc.LandedText(t.Context(), "a.json", syntaxhealth.Before{}, sound)
			return nil
		}
		<-release
		tc.LandedText(t.Context(), "a.json", syntaxhealth.BeforeText(&sound), strings.Replace(sound, "}", "}}", 1))
		return nil
	})
	_, err = f.Call(t, t.Context(), "head; head &")
	testutil.FailErr(t, "run program", err)
	jobs := f.Background.ActiveJobs(f.Session)
	if len(jobs) != 1 {
		t.Fatalf("%d jobs run, want 1", len(jobs))
	}
	close(release)
	_, _, err = f.Background.Lifecycle.Wait(t.Context(), f.Session, jobs[0].Handle)
	testutil.FailErr(t, "join the job", err)
	completion, ok := f.Completion(jobs[0].Handle)
	if !ok {
		t.Fatal("the job's end was not reported")
	}
	told, err := json.Marshal(completion.Feedback)
	testutil.FailErr(t, "encode the feedback", err)
	exposure.Absent(t, string(told), secret[:12], secret[35:51], secret[55:67])
	if !strings.Contains(string(told), reference) {
		t.Fatalf("the job's end does not quote the faulty line: %s", told)
	}
	if early := raisedFiles(out.Facts.Feedback); len(early) != 0 {
		t.Errorf("the call that had returned tells %v", early)
	}
}

type sessionRead struct {
	command.SessionOwners
	before func()
}

func (s sessionRead) Get(ctx context.Context, id string) (*api.Session, error) {
	s.before()
	return s.SessionOwners.Get(ctx, id)
}

// What a program raises while its wait ends is told once, by the wait's result or by the job's end.
func TestAProgramTellsOnceWhatItRaisesWhileItsWaitEnds(t *testing.T) {
	refused := refusedLease{confine.SandboxRefusals{Witness: confine.WitnessKernel, Refusals: []confine.SandboxRefusal{
		{Operation: "mach-register", Target: "com.example.viewer", Process: "viewer", Count: 1, Recovery: confine.RecoverHostExecution},
	}}}
	var evaluation atomic.Value
	entered, goOn, reading, stored, finish := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	f, _ := effectFixture(t, func(call int, tc tools.ToolContext) error {
		if call > 1 {
			close(stored)
			<-finish
			return nil
		}
		close(entered)
		<-goOn
		ctx, _ := evaluation.Load().(context.Context)
		stage := bgprocess.ProgramStage{Boundary: confine.Boundary{Applied: true}, Lease: refused}
		programstages.Attach(ctx, stage)(refused.end(true))
		programstages.Attach(ctx, stage)(refused.end(false))
		<-reading
		writeBroken(t.Context(), tc, "late.go")
		return nil
	})
	clock, parking := programtest.NewManualClock(), newRecordingParking()
	f.Runtime.Clock, f.Runtime.Parking = clock, parking
	evaluate := f.Runtime.Evaluate
	f.Runtime.Evaluate = func(ctx context.Context, plan commandsurface.ProgramSnapshot, ports commandprogram.EvaluationPorts) (commandprogram.ProgramOutcome, error) {
		evaluation.Store(ctx)
		return evaluate(ctx, plan, ports)
	}
	var ending atomic.Bool
	f.Runtime.Sessions = sessionRead{f.Runtime.Sessions, func() {
		if ending.CompareAndSwap(true, false) {
			close(reading)
			<-stored
		}
	}}
	// The results that are rendered, with what each tells; only the one that ends the wait is shown.
	var rendered sync.Map
	f.Runtime.PostTool = func(_ context.Context, _ *api.Session, _ string, _ map[string]any, output string, _ int, raised guidance.ToolResultFacts) string {
		rendered.Store(output, raised.Feedback)
		return output
	}
	done := make(chan callResult, 1)
	go func() {
		s, e := f.CallArgs(t, t.Context(), map[string]any{"command": "head; head", "until_complete": true})
		done <- callResult{s, e}
	}()
	<-entered
	clock.Advance(toolcontract.ProgramInlineWait)
	testutil.FailErr(t, "park the command", (<-done).err)
	recorded := <-parking.parked
	ending.Store(true)
	close(goOn)
	settled := <-recorded.settled
	testutil.FailErr(t, "end the wait", settled.err)
	var running command.RunningProgramResult
	testutil.FailErr(t, "decode the running command", json.Unmarshal([]byte(settled.result), &running))
	shown, ok := rendered.Load(settled.result)
	if !ok {
		t.Fatal("the result that ended the wait was not rendered")
	}
	told, _ := shown.([]api.ToolFeedback)
	close(finish)
	_, _, err := f.Background.Lifecycle.Wait(t.Context(), f.Session, running.Handle)
	testutil.FailErr(t, "the command finishes", err)
	completion, ok := f.Completion(running.Handle)
	if !ok {
		t.Fatal("the command's end was not reported")
	}
	if got := raisedFiles(slices.Concat(told, completion.Feedback))[policycode.EditDidNotMatch.String()]; !slices.Equal(got, []string{"late.go"}) {
		t.Fatalf("told %v, want late.go once", got)
	}
}
