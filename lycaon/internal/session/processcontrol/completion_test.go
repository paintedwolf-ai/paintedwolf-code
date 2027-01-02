package processcontrol

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/actionoutcome"
	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/processruns"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/enumvalues"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/api"
)

type completionFixture struct {
	captures []tools.SourceRunCapture
	wakes    []anchor.ID
	emitted  []anchor.ID
	waiting  bool
	// watched is a command the parked wait watches rather than names.
	watched string
}

func (*completionFixture) Get(context.Context, string) (*api.Session, error) {
	return &api.Session{ID: "session"}, nil
}
func (f *completionFixture) RecordSourceRunTerminal(_ context.Context, _ *api.Session, _, _ string, c tools.SourceRunCapture, _ time.Time) {
	f.captures = append(f.captures, c)
}
func (*completionFixture) AfterToolMessage(_ context.Context, _ *api.Session, _ string, _ map[string]any, out string, _ int, _ guidance.ToolResultFacts) string {
	return out + "\npolicy guidance"
}
func (f *completionFixture) Emit(_ context.Context, _ string, id anchor.ID, _ anchor.Envelope) {
	f.emitted = append(f.emitted, id)
}
func (*completionFixture) WaitReportPending(context.Context, string, string) {}
func (f *completionFixture) SessionSleepingOnRefusal(_, handle string) bool {
	return f.waiting && (handle == "handle" || handle == f.watched)
}
func (f *completionFixture) EndProcessWait(_ context.Context, _, handle string, _ anchor.Envelope) (bool, error) {
	if !f.waiting || handle != "handle" {
		return false, nil
	}
	f.wakes = append(f.wakes, anchor.ProcessFinished)
	return true, nil
}
func (f *completionFixture) NudgeProcessRefused(ctx context.Context, sessionID, handle string, _ anchor.Envelope) *actionoutcome.Ticket {
	if !f.SessionSleepingOnRefusal(sessionID, handle) {
		return nil
	}
	f.wakes = append(f.wakes, anchor.ProcessRefused)
	session := &actionoutcome.Session{Wakes: actionoutcome.NewHistory[actionoutcome.WakeRecord](1)}
	ticket := session.Receive(ctx, sessionID, 1, string(anchor.ProcessRefused))
	ticket.Record(api.WakeStateRoutedToWait, "", "", "lease")
	return ticket
}

func newCompletionFixtureService(t *testing.T, f *completionFixture) *Service {
	t.Helper()
	database := testdbfixture.Open(t, "process-completions.db")
	testdbseed.InsertSession(t, database, "session", testdbseed.DefaultProjectID)
	return New(database, f, f, f, f)
}

// startRun records the start of a command of the session and returns its attempt.
func startRun(t *testing.T, service *Service, handle string) int {
	t.Helper()
	run, err := service.Runs.Start(t.Context(), processruns.Start{
		Handle: handle, SessionID: "session", ProjectID: testdbseed.DefaultProjectID, Mode: "background", Backgrounded: true,
		Command: "make", StartedAt: time.Now(),
	})
	testutil.FailErr(t, "record the start of "+handle, err)
	return run.Attempt
}

func TestCommandSettlementRetainsReportAndWakesOnlySubscribedWait(t *testing.T) {
	f := &completionFixture{waiting: true}
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	service := newCompletionFixtureService(t, f)
	service.SetLoop(f, f)
	now := time.Now()
	service.HandleCommandCompletion(t.Context(), bgprocess.Completion{SessionID: "session", Handle: "handle", Attempt: startRun(t, service, "handle"), OriginTool: "verify", RunID: "run", ToolCallID: "call", ExitCode: 1, FinishedAt: now, Tail: "failed check",
		ProgramStop: bgprocess.ProgramStop{Code: "COMMAND_OPTION_UNSUPPORTED", Feedback: "refusal details"}})
	report, ok := service.Report("session", "handle")
	t.Logf("completion report for manual render inspection:\n%s", report)
	if !ok || !strings.Contains(report, "failed check") || !strings.Contains(report, "policy guidance") ||
		!strings.Contains(report, "program_stop_code=COMMAND_OPTION_UNSUPPORTED") {
		t.Fatalf("retained report=%q found=%v", report, ok)
	}
	if len(f.wakes) != 1 {
		t.Fatalf("wake=%v", f.wakes)
	}
	f.waiting = false
	service.HandleCommandCompletion(t.Context(), bgprocess.Completion{SessionID: "session", Handle: "another", OriginTool: "command", FinishedAt: now})
	if len(f.wakes) != 1 || len(f.emitted) != 0 {
		t.Fatalf("unsubscribed completion wake=%v emit=%v", f.wakes, f.emitted)
	}
	service.HandleCommandRefusal(t.Context(), bgprocess.RefusalNotice{SessionID: "session", Handle: "handle", OriginTool: "command"})
	if len(f.emitted) != 1 {
		t.Fatalf("unsubscribed refusal=%v", f.emitted)
	}
	f.waiting = true
	service.HandleCommandRefusal(t.Context(), bgprocess.RefusalNotice{SessionID: "session", Handle: "handle", OriginTool: "command"})
	if len(f.wakes) != 2 || f.wakes[1] != anchor.ProcessRefused {
		t.Fatalf("refusal wake=%v", f.wakes)
	}
	if _, found := service.Report("foreign", "handle"); found {
		t.Fatal("foreign session read completion report")
	}
}

func TestBackgroundPreviewPreservesUTF8AndMostRecentOutput(t *testing.T) {
	output := &api.BackgroundProcessOutput{Chunks: []api.BackgroundProcessChunk{{Text: "old"}, {Text: "aéz"}}}
	capBackgroundOutput(output, 3)
	if !output.Truncated || len(output.Chunks) != 1 || output.Chunks[0].Text != "éz" {
		t.Fatalf("bounded screened output=%+v", output)
	}
}

func TestSilentRunningProcessSerializesEmptyChunksAcrossEndpoints(t *testing.T) {
	bg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	svc := &Service{Background: bg}
	handle, err := bg.StartPipeline(t.Context(), bgprocess.PipelineSpec{
		SessionID: "s", ProjectID: "p", Mode: bgprocess.JobModeBackground, Runner: hostcmd.NewRunner(),
		Request: hostcmd.Request{
			Launch: exec.HostLaunch("silent process test"), ProjectDir: t.TempDir(),
			Stages: []exec.Stage{{Name: "sh", Args: []string{"-c", "sleep 30"}}},
		},
	})
	if err != nil {
		t.Fatalf("start silent process: %v", err)
	}
	t.Cleanup(func() { stopAndWait(t, bg, handle, bgprocess.TerminationStoppedByUser) })

	directOut, err := svc.GetBackgroundProcessOutput(t.Context(), "s", handle)
	if err != nil {
		t.Fatalf("get output: %v", err)
	}
	if directOut.Chunks == nil || len(directOut.Chunks) != 0 {
		t.Fatalf("direct output chunks = %#v", directOut.Chunks)
	}
	directJSON, err := json.Marshal(directOut)
	if err != nil || !strings.Contains(string(directJSON), `"chunks":[]`) {
		t.Fatalf("direct output json = %s (err=%v)", directJSON, err)
	}

	listed := svc.ListBackgroundProcesses(t.Context(), "s")
	if len(listed) != 1 || listed[0].Output == nil || listed[0].Output.Chunks == nil {
		t.Fatalf("listed processes = %+v", listed)
	}
	listJSON, err := json.Marshal(api.BackgroundProcessListResponse{Processes: listed})
	if err != nil || !strings.Contains(string(listJSON), `"chunks":[]`) {
		t.Fatalf("list json = %s (err=%v)", listJSON, err)
	}
	bootstrapJSON, err := json.Marshal([]api.BackgroundProcessOutput{*listed[0].Output})
	if err != nil || !strings.Contains(string(bootstrapJSON), `"chunks":[]`) {
		t.Fatalf("bootstrap background_outputs json = %s (err=%v)", bootstrapJSON, err)
	}
}

func TestHandleSubjectAnswersOnlyForItsSession(t *testing.T) {
	var nilSvc *Service
	if got := nilSvc.HandleSubject("s", "h"); got != "" {
		t.Fatalf("nil service = %q", got)
	}
	bg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	svc := &Service{Background: bg}
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("executable: %v", err)
	}
	bgHandle, err := bg.StartPipeline(t.Context(), bgprocess.PipelineSpec{
		SessionID: "s", ProjectID: "p", Mode: bgprocess.JobModeBackground, Runner: hostcmd.NewRunner(),
		Request: hostcmd.Request{Launch: exec.HostLaunch("processcontrol test"), ProjectDir: t.TempDir(), Stages: []exec.Stage{{Name: exe, Args: []string{"-test.list=^$"}}}},
	})
	if err != nil {
		t.Fatalf("start bg process: %v", err)
	}
	t.Cleanup(func() { stopAndWait(t, bg, bgHandle, bgprocess.TerminationStoppedByAgent) })
	if got := svc.HandleSubject("s", bgHandle); !strings.Contains(got, "-test.list=^$") {
		t.Fatalf("bg subject = %q", got)
	}
	if got := svc.HandleSubject("other", bgHandle); got != "" {
		t.Fatalf("foreign session subject = %q", got)
	}
}

func TestWatchedProcessRefusalWakesTheWaitButItsExitDoesNot(t *testing.T) {
	f := &completionFixture{waiting: true, watched: "watched"}
	service := newCompletionFixtureService(t, f)
	service.SetLoop(f, f)
	now := time.Now()
	service.HandleCommandRefusal(t.Context(), bgprocess.RefusalNotice{SessionID: "session", Handle: "watched", OriginTool: "command"})
	if len(f.wakes) != 1 || f.wakes[0] != anchor.ProcessRefused || len(f.emitted) != 0 {
		t.Fatalf("watched refusal wakes=%v emitted=%v, want one refusal wake", f.wakes, f.emitted)
	}
	service.HandleCommandCompletion(t.Context(), bgprocess.Completion{SessionID: "session", Handle: "watched", OriginTool: "command", FinishedAt: now})
	for _, wake := range f.wakes[1:] {
		if wake == anchor.ProcessFinished {
			t.Fatalf("watched exit woke the wait directly: %v", f.wakes)
		}
	}
}

// Only an end that its session outlives is reported, and it wakes nobody who does not wait.
func TestACompletionIsReportedToASessionThatOutlivesIt(t *testing.T) {
	for reason, outlived := range map[bgprocess.TerminationReason]bool{
		bgprocess.TerminationChatDeleted:     false,
		bgprocess.TerminationProjectDeleted:  false,
		bgprocess.TerminationAppQuit:         false,
		bgprocess.TerminationWorkerCompleted: false,
		bgprocess.TerminationWorkerCancelled: false,
		bgprocess.TerminationStoppedByAgent:  true,
		bgprocess.TerminationExited:          true,
		bgprocess.TerminationTimedOut:        true,
		bgprocess.TerminationStoppedByUser:   true,
		bgprocess.TerminationRootDetached:    true,
	} {
		t.Run(string(reason), func(t *testing.T) {
			f := &completionFixture{}
			service := newCompletionFixtureService(t, f)
			service.SetLoop(f, f)
			ended := 0
			service.SetCommandEnded(func(context.Context, string) { ended++ })
			service.HandleCommandCompletion(t.Context(), bgprocess.Completion{
				SessionID: "session", ProjectID: "project", Handle: "handle", Attempt: startRun(t, service, "handle"), OriginTool: "command", TerminationReason: reason, FinishedAt: time.Now(),
			})
			_, reported := service.Report("session", "handle")
			if reported != outlived || len(f.emitted)+len(f.wakes) != 0 {
				t.Fatalf("reported=%t emitted=%v wakes=%v", reported, f.emitted, f.wakes)
			}
			if ended != 1 {
				t.Fatalf("the end was passed on %d times, want once so queued chats can start", ended)
			}
		})
	}
}

func TestReportShowsTheStopThenTheRefusalThenTheRemedy(t *testing.T) {
	service := newCompletionFixtureService(t, &completionFixture{})
	service.HandleCommandCompletion(t.Context(), bgprocess.Completion{
		SessionID: "session", Handle: "h-refused", Attempt: startRun(t, service, "h-refused"), OriginTool: "command", ExitCode: 130,
		TerminationReason: bgprocess.TerminationStoppedByAgent, FinishedAt: time.Now(),
		ProgramStop: bgprocess.ProgramStop{Code: "TOOL_OWNER_INTERRUPTED"},
		Observation: confine.Observation{Refusals: confine.SandboxRefusals{Witness: confine.WitnessKernel, Refusals: []confine.SandboxRefusal{
			{Operation: "network-bind", Target: "/Users/person/.lima/colima/ha.sock", Count: 1, Recovery: confine.RecoverHostExecution},
		}}},
	})
	report, _ := service.Report("session", "h-refused")
	stop, refusal, remedy := strings.Index(report, "termination=stopped_by_agent"), strings.Index(report, "sandbox_refusals:"), strings.Index(report, "policy guidance")
	if stop < 0 || refusal < stop || remedy < refusal {
		t.Fatalf("report does not show the stop, then the refusal, then the remedy:\n%s", report)
	}
}

// A stop that somebody asked for is no failure and no refusal, and its report
// says who asked.
func TestAStoppedCommandReportsWhoStoppedItAndNoFailure(t *testing.T) {
	reasons, err := enumvalues.Of[bgprocess.TerminationReason]()
	testutil.FailErr(t, "list the reasons a command ends", err)
	service := newCompletionFixtureService(t, &completionFixture{})
	stops := 0
	for _, reason := range reasons {
		if !reason.DeliversToSession() {
			continue
		}
		handle := "ended-" + string(reason)
		service.HandleCommandCompletion(t.Context(), bgprocess.Completion{
			SessionID: "session", Handle: handle, Attempt: startRun(t, service, handle), OriginTool: "command", ExitCode: 130,
			TerminationReason: reason, FinishedAt: time.Now(),
			ProgramStop: bgprocess.ProgramStop{Code: "TOOL_OWNER_INTERRUPTED", Feedback: "refusal details", ChangesSaved: 2, JobsStopped: 3},
		})
		fact, found, err := service.ProcessCompletion(t.Context(), "session", handle)
		testutil.FailErr(t, "read the stored end", err)
		if !found || !strings.Contains(fact.Report, "termination="+string(reason)+" ") {
			t.Fatalf("%s: report %q", reason, fact.Report)
		}
		refused := fact.Code != "" || strings.Contains(fact.Report, "refusal details")
		if !reason.IsStopped() {
			if fact.Outcome != awaitstore.OutcomeFailed || !refused {
				t.Errorf("%s: outcome %q, code %q, report %q", reason, fact.Outcome, fact.Code, fact.Report)
			}
			continue
		}
		stops++
		if fact.Outcome != awaitstore.OutcomeStopped || refused ||
			!strings.Contains(fact.Report, "changes_saved=2") || !strings.Contains(fact.Report, "jobs_stopped=3") {
			t.Errorf("%s: outcome %q, code %q, report %q", reason, fact.Outcome, fact.Code, fact.Report)
		}
	}
	if stops < 3 {
		t.Fatalf("%d kinds of stop are reported, want at least the agent's, the person's and the host's", stops)
	}
}

// The digest's elapsed is run time; time awaiting approval is reported apart.
func TestCommandCompletionDigestSeparatesApprovalWaitFromRunTime(t *testing.T) {
	started := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	completion := bgprocess.Completion{Handle: "bg-1", OriginTool: "command", StartedAt: started, FinishedAt: started.Add(21750 * time.Millisecond), PersonWait: 13290 * time.Millisecond}
	digest := CommandCompletionDigest(completion)
	if !strings.Contains(digest, " elapsed=8.46s ") || !strings.Contains(digest, " awaited_approval=13.29s") {
		t.Fatalf("digest = %q", digest)
	}
	completion.PersonWait = 0
	if digest := CommandCompletionDigest(completion); !strings.Contains(digest, " elapsed=21.75s ") || strings.Contains(digest, "awaited_approval") {
		t.Fatalf("digest without a wait = %q", digest)
	}
}

func TestCommandCompletionDigestIncludesGitTransportAndEffectCertainty(t *testing.T) {
	started := time.Date(2026, 2, 1, 0, 0, 0, 0, time.UTC)
	released := false
	f := &completionFixture{}
	bg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	service := newCompletionFixtureService(t, f)
	service.Background = bg
	bg.Output.SetCaptureProjector(captureprojection.New(&secretmatch.Matcher{}, nil))

	completion := bgprocess.Completion{
		SessionID:         "session",
		Handle:            "bg-git",
		Attempt:           startRun(t, service, "bg-git"),
		OriginTool:        "command",
		RunID:             "run-git",
		TerminationReason: bgprocess.TerminationExited,
		ExitCode:          128,
		StartedAt:         started,
		FinishedAt:        started.Add(2 * time.Second),
		Stages:            []hostcmd.StageResult{{Command: "git push origin main"}},
		ReleaseNotices:    func() { released = true },
		ProgramReceipt: &bgprocess.ProgramReceipt{
			ProgramID:       "prog-1",
			StdoutRef:       "out-1",
			StderrRef:       "err-1",
			EffectCertainty: "none",
		},
		Observation: confine.Observation{
			GitTransports: []confine.GitTransportObservation{
				{Cause: ""},
				{
					Cause:        "endpoint_denied",
					Stage:        "policy",
					Destination:  "git@github.com:org/repo.git",
					PolicyReason: "egress_rule_deny",
					ErrorClass:   "connection_refused",
				},
			},
		},
	}
	service.HandleCommandCompletion(t.Context(), completion)
	if !released {
		t.Fatal("HandleCommandCompletion did not invoke ReleaseNotices")
	}
	if len(f.captures) != 0 {
		t.Fatalf("a program's completion recorded its run again: %+v", f.captures)
	}
	report, ok := service.Report("session", "bg-git")
	if !ok {
		t.Fatal("expected completion report for bg-git")
	}
	for _, want := range []string{
		"program_id=prog-1",
		"effect_certainty=none",
		"git_transport=endpoint_denied stage=policy destination=git@github.com:org/repo.git policy_reason=egress_rule_deny error_class=connection_refused",
	} {
		if !strings.Contains(report, want) {
			t.Fatalf("report missing %q:\n%s", want, report)
		}
	}
}

// stopAndWait stops a test's background command and waits until it and its
// supervisor have exited, so no process outlives the test that started it.
func stopAndWait(t *testing.T, bg *bgprocess.Registry, handle string, reason bgprocess.TerminationReason) {
	t.Helper()
	_, _ = bg.Lifecycle.Stop("s", handle, reason)
	if _, _, err := bg.Lifecycle.Wait(context.Background(), "s", handle); err != nil {
		t.Errorf("wait for background command %s: %v", handle, err)
	}
}

func TestCommandCompletionReachesItsWatch(t *testing.T) {
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertSession(t, database, "session", testdbseed.DefaultProjectID)
	now := time.Date(2026, 11, 23, 12, 0, 0, 0, time.UTC)
	clock := testutil.NewFakeClock(now)
	watches := watch.NewStore(database, clock, watch.ProjectRootAuthority(database))
	owner := watch.Owner{Kind: watch.OwnerSession, ProjectID: testdbseed.DefaultProjectID, SessionID: "session"}

	f := &completionFixture{}
	service := New(database, f, f, f, f)
	service.SetLoop(f, f)
	service.SetWatches(watches)

	rec1, err := watches.Register(t.Context(), watch.RegisterRequest{
		Owner:      owner,
		Conditions: []awaitstore.Condition{{Kind: watch.ConditionProcessDone, Handles: []string{"cmd-watched"}}},
	})
	testutil.FailErr(t, "register watch", err)

	service.HandleCommandCompletion(t.Context(), bgprocess.Completion{
		SessionID:  "session",
		Handle:     "cmd-watched",
		Attempt:    startRun(t, service, "cmd-watched"),
		OriginTool: "verify",
		RunID:      "occ-watched",
		ToolCallID: "call-1",
		Stages:     []hostcmd.StageResult{{Command: "go test ./..."}},
		FinishedAt: now,
	})
	if len(f.captures) != 1 {
		t.Fatalf("verification captures = %d, want 1", len(f.captures))
	}
	if _, ok := service.Report("session", "cmd-watched"); !ok {
		t.Fatal("expected completion report published before presentation routing")
	}
	if len(f.emitted) != 0 || len(f.wakes) != 0 {
		t.Fatalf("explicit watch completion leaked guidance=%v wake=%v", f.emitted, f.wakes)
	}
	view1, err := watches.Inspect(t.Context(), owner, rec1.Handle)
	testutil.FailErr(t, "inspect watched completion", err)
	if view1.PendingMatches != 1 {
		t.Fatalf("pending watch matches = %d, want 1", view1.PendingMatches)
	}
}
