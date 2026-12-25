package processcontrol

import (
	"context"
	"encoding/json"
	"errors"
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
	"github.com/lycaon/lycaon/internal/heldcall"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/watch"
	"github.com/lycaon/lycaon/pkg/api"
)

type completionFixture struct {
	captures  []tools.SourceRunCapture
	wakes     []anchor.ID
	emitted   []anchor.ID
	envelopes []anchor.Envelope
	dropped   []string
	waiting   bool
	// watched is a command the parked wait watches rather than names.
	watched string
}

func (*completionFixture) Get(context.Context, string) (*api.Session, error) {
	return &api.Session{ID: "session"}, nil
}
func (f *completionFixture) RecordSourceRunTerminal(_ context.Context, _ *api.Session, _, _ string, c tools.SourceRunCapture, _ time.Time) {
	f.captures = append(f.captures, c)
}
func (*completionFixture) AfterTool(_ context.Context, _ *api.Session, _ string, _ map[string]any, out string, _ int, f guidance.ToolResultFacts) (string, guidance.ToolResultFacts) {
	return out + "\npolicy guidance", f
}
func (f *completionFixture) Emit(_ context.Context, _ string, id anchor.ID, env anchor.Envelope) {
	f.emitted = append(f.emitted, id)
	f.envelopes = append(f.envelopes, env)
}
func (f *completionFixture) EmitQueued(ctx context.Context, sessionID string, id anchor.ID, env anchor.Envelope) bool {
	f.Emit(ctx, sessionID, id, env)
	return true
}
func (f *completionFixture) DropSubject(_ string, _ anchor.ID, subject string) bool {
	kept := f.envelopes[:0]
	keptIDs := f.emitted[:0]
	dropped := false
	for i, env := range f.envelopes {
		if env.Subject == subject && f.emitted[i] == anchor.ProcessFinished {
			dropped = true
			continue
		}
		kept = append(kept, env)
		keptIDs = append(keptIDs, f.emitted[i])
	}
	f.envelopes = kept
	f.emitted = keptIDs
	if dropped {
		f.dropped = append(f.dropped, subject)
	}
	return dropped
}
func (f *completionFixture) SessionSleepingOnProcess(_, handle string) bool {
	return f.waiting && handle == "handle"
}
func (f *completionFixture) SessionSleepingOnRefusal(sessionID, handle string) bool {
	return f.SessionSleepingOnProcess(sessionID, handle) || (f.waiting && handle == f.watched)
}
func (f *completionFixture) NudgeProcessFinished(context.Context, string, string, anchor.Envelope) {
	f.wakes = append(f.wakes, anchor.ProcessFinished)
}
func (f *completionFixture) NudgeProcessRefused(ctx context.Context, sessionID, handle string, _ anchor.Envelope) *actionoutcome.Ticket {
	if !f.SessionSleepingOnRefusal(sessionID, handle) {
		return nil
	}
	f.wakes = append(f.wakes, anchor.ProcessRefused)
	s := &actionoutcome.Session{Wakes: actionoutcome.NewHistory[actionoutcome.WakeRecord](1)}
	ticket := s.Receive(ctx, sessionID, 1, string(anchor.ProcessRefused))
	ticket.Record(api.WakeStateRoutedToWait, "", "", "lease-1")
	return ticket
}

func newCompletionFixtureService(t *testing.T, f *completionFixture) *Service {
	t.Helper()
	database := testdbfixture.Open(t, "process-completions.db")
	testdbseed.InsertSession(t, database, "session", testdbseed.DefaultProjectID)
	return New(database, f, f, f, f)
}

func TestCommandSettlementRetainsReportAndWakesOnlySubscribedWait(t *testing.T) {
	f := &completionFixture{waiting: true}
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	service := newCompletionFixtureService(t, f)
	service.SetLoop(f, f)
	now := time.Now()
	service.HandleCommandCompletion(t.Context(), bgprocess.Completion{SessionID: "session", Handle: "handle", OriginTool: "verify", RunID: "run", ToolCallID: "call", ExitCode: 1, FinishedAt: now, Tail: "failed check",
		ProgramStop: bgprocess.ProgramStop{Code: "COMMAND_OPTION_UNSUPPORTED", Feedback: "refusal details"}})
	report, ok := service.Report("session", "handle")
	t.Logf("completion report for manual render inspection:\n%s", report)
	if !ok || !strings.Contains(report, "failed check") || !strings.Contains(report, "policy guidance") ||
		!strings.Contains(report, "program_stop_code=COMMAND_OPTION_UNSUPPORTED") {
		t.Fatalf("retained report=%q found=%v", report, ok)
	}
	if len(f.wakes) != 1 || len(f.emitted) != 0 {
		t.Fatalf("wake=%v emit=%v", f.wakes, f.emitted)
	}
	f.waiting = false
	service.HandleCommandCompletion(t.Context(), bgprocess.Completion{SessionID: "session", Handle: "another", OriginTool: "command", FinishedAt: now})
	if len(f.emitted) != 1 || len(f.wakes) != 1 {
		t.Fatalf("unsubscribed completion wake=%v emit=%v", f.wakes, f.emitted)
	}
	service.HandleCommandRefusal(t.Context(), bgprocess.RefusalNotice{SessionID: "session", Handle: "handle", OriginTool: "command", StartedAt: now, Unshown: 2})
	if len(f.emitted) != 2 {
		t.Fatalf("unsubscribed refusal=%v", f.emitted)
	}
	f.waiting = true
	service.HandleCommandRefusal(t.Context(), bgprocess.RefusalNotice{SessionID: "session", Handle: "handle", OriginTool: "command", StartedAt: now})
	if len(f.wakes) != 2 || f.wakes[1] != anchor.ProcessRefused {
		t.Fatalf("refusal wake=%v", f.wakes)
	}
	seen := &bgprocess.ExitObservation{}
	seen.Observe()
	seenCompletion := bgprocess.Completion{SessionID: "session", Handle: "seen", ExitObservation: seen, FinishedAt: now}
	service.HandleCommandCompletion(t.Context(), seenCompletion)
	if len(f.emitted) != 2 {
		t.Fatalf("observed exit emitted guidance: %v", f.emitted)
	}
	if _, found := service.Report("session", "seen"); !found {
		t.Fatal("observed exit lost the report for an explicit wait")
	}

	newExit := &bgprocess.ExitObservation{}
	seenCompletion.Handle, seenCompletion.ExitObservation = "fresh", newExit
	service.HandleCommandCompletion(t.Context(), seenCompletion)
	service.Observe("session", "fresh")
	var observed bool
	testutil.FailErr(t, "read terminal observation", service.database.QueryRowContext(t.Context(),
		"SELECT observed FROM command_completions WHERE session_id = ? AND handle = ?", "session", "fresh",
	).Scan(&observed))
	if !observed || len(f.emitted) != 3 {
		t.Fatalf("retained report was not observed: delivered=%t signals=%v", observed, f.emitted)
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
	svc := &Service{Background: bg, Held: heldcall.New(nil, nil)}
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

func TestHandleSubjectResolvesHeldAndUnknownHandles(t *testing.T) {
	var nilSvc *Service
	if got := nilSvc.HandleSubject("s", "h"); got != "" {
		t.Fatalf("nil service = %q", got)
	}
	held := heldcall.New(nil, nil)
	bg := bgprocess.NewRegistry(bgprocess.DefaultConfig(), bgprocess.Hooks{})
	svc := &Service{Background: bg, Held: held}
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
	release := make(chan struct{})
	defer close(release)
	outcome, err := held.Run(t.Context(), heldcall.Spec{
		SessionID: "s", Tool: "fetch_url", ToolCallID: "c1", Budget: 10 * time.Millisecond, DisplayTitle: "fetch url · https://example.com",
	}, func(ctx context.Context) heldcall.Settled {
		<-release
		return heldcall.Settled{Outcome: api.ToolResultOutcomeCompleted}
	})
	if err != nil || outcome.Handle == "" {
		t.Fatalf("start held call: %v %+v", err, outcome)
	}
	if got := svc.HandleSubject("s", outcome.Handle); got != "fetch url · https://example.com" {
		t.Fatalf("held subject = %q", got)
	}
	fallbackOut, err := held.Run(t.Context(), heldcall.Spec{
		SessionID: "s", Tool: "survey_repo", ToolCallID: "c2", Budget: 10 * time.Millisecond,
	}, func(ctx context.Context) heldcall.Settled {
		<-release
		return heldcall.Settled{Outcome: api.ToolResultOutcomeCompleted}
	})
	if err != nil || fallbackOut.Handle == "" {
		t.Fatalf("start fallback held call: %v %+v", err, fallbackOut)
	}
	if got := svc.HandleSubject("s", fallbackOut.Handle); got != "survey repo" {
		t.Fatalf("fallback held subject = %q", got)
	}
	if got := svc.HandleSubject("other", outcome.Handle); got != "" {
		t.Fatalf("foreign session subject = %q", got)
	}
}

func TestTwoUserStoppedCommandsBetweenTurnsQueueSeparatelyWithCommandLinesAndReason(t *testing.T) {
	f := &completionFixture{}
	service := newCompletionFixtureService(t, f)
	service.SetLoop(f, f)
	now := time.Now()

	service.HandleCommandCompletion(t.Context(), bgprocess.Completion{
		SessionID:         "session",
		Handle:            "bg-1",
		OriginTool:        "command",
		TerminationReason: bgprocess.TerminationStoppedByUser,
		ExitCode:          -1,
		FinishedAt:        now,
		Stages:            []hostcmd.StageResult{{Command: "npm run dev"}},
	})
	service.HandleCommandCompletion(t.Context(), bgprocess.Completion{
		SessionID:         "session",
		Handle:            "bg-2",
		OriginTool:        "command",
		TerminationReason: bgprocess.TerminationStoppedByUser,
		ExitCode:          -1,
		FinishedAt:        now,
		Stages:            []hostcmd.StageResult{{Command: "tail -f app.log"}},
	})

	if len(f.envelopes) != 2 {
		t.Fatalf("emitted envelopes = %d, want 2", len(f.envelopes))
	}
	if f.envelopes[0].Subject != "bg-1" || !strings.Contains(f.envelopes[0].CommandCompletionDigest, "termination=stopped_by_user") || !strings.Contains(f.envelopes[0].CommandCompletionDigest, "command=npm run dev") {
		t.Fatalf("first envelope = %+v", f.envelopes[0])
	}
	if f.envelopes[1].Subject != "bg-2" || !strings.Contains(f.envelopes[1].CommandCompletionDigest, "termination=stopped_by_user") || !strings.Contains(f.envelopes[1].CommandCompletionDigest, "command=tail -f app.log") {
		t.Fatalf("second envelope = %+v", f.envelopes[1])
	}
}

func TestWatchedProcessRefusalWakesTheWaitButItsExitDoesNot(t *testing.T) {
	f := &completionFixture{waiting: true, watched: "watched"}
	service := newCompletionFixtureService(t, f)
	service.SetLoop(f, f)
	now := time.Now()
	service.HandleCommandRefusal(t.Context(), bgprocess.RefusalNotice{SessionID: "session", Handle: "watched", OriginTool: "command", StartedAt: now, Unshown: 1})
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

func TestCompletionDeliveryRespectsTerminationReasonRouting(t *testing.T) {
	f := &completionFixture{}
	service := newCompletionFixtureService(t, f)
	service.SetLoop(f, f)
	now := time.Now()

	for _, teardownReason := range []bgprocess.TerminationReason{
		bgprocess.TerminationChatDeleted,
		bgprocess.TerminationProjectDeleted,
		bgprocess.TerminationAppQuit,
		bgprocess.TerminationWorkerCompleted,
		bgprocess.TerminationWorkerCancelled,
	} {
		service.HandleCommandCompletion(t.Context(), bgprocess.Completion{
			SessionID:         "session",
			Handle:            "h-" + string(teardownReason),
			OriginTool:        "command",
			TerminationReason: teardownReason,
			FinishedAt:        now,
		})
	}
	if len(f.emitted) != 0 || len(f.wakes) != 0 {
		t.Fatalf("teardown completions delivered to session: emitted=%v wakes=%v", f.emitted, f.wakes)
	}

	service.HandleCommandCompletion(t.Context(), bgprocess.Completion{
		SessionID:         "session",
		Handle:            "h-agent",
		OriginTool:        "command",
		TerminationReason: bgprocess.TerminationStoppedByAgent,
		FinishedAt:        now,
	})
	if len(f.emitted) != 0 {
		t.Fatalf("stopped_by_agent emitted unrequested completion kick: %v", f.emitted)
	}

	for _, liveReason := range []bgprocess.TerminationReason{
		bgprocess.TerminationExited,
		bgprocess.TerminationTimedOut,
		bgprocess.TerminationStoppedByUser,
		bgprocess.TerminationRootDetached,
	} {
		service.HandleCommandCompletion(t.Context(), bgprocess.Completion{
			SessionID:         "session",
			Handle:            "h-" + string(liveReason),
			OriginTool:        "command",
			TerminationReason: liveReason,
			FinishedAt:        now,
		})
	}
	if len(f.emitted) != 4 {
		t.Fatalf("live session completions emitted = %d, want 4", len(f.emitted))
	}
}

func TestStoppedJobDeliversRefusalsNothingShowed(t *testing.T) {
	f := &completionFixture{}
	service := newCompletionFixtureService(t, f)
	service.SetLoop(f, f)
	refused := confine.Observation{Refusals: confine.SandboxRefusals{Witness: confine.WitnessKernel, Refusals: []confine.SandboxRefusal{
		{Operation: "network-bind", Target: "/Users/person/.lima/colima/ha.sock", Count: 1, Recovery: confine.RecoverHostExecution},
	}}}
	stopped := bgprocess.Completion{
		SessionID: "session", Handle: "h-refused", OriginTool: "command", ExitCode: 130,
		TerminationReason: bgprocess.TerminationStoppedByAgent, FinishedAt: time.Now(),
		ProgramStop: bgprocess.ProgramStop{Code: "TOOL_OWNER_INTERRUPTED"}, Observation: refused, UnshownRefusals: 1,
	}
	service.HandleCommandCompletion(t.Context(), stopped)
	if len(f.emitted) != 1 || f.emitted[0] != anchor.ProcessFinished {
		t.Fatalf("stopped job with unshown refusals emitted %v", f.emitted)
	}
	digest := f.envelopes[0].CommandCompletionDigest
	stop, refusal, remedy := strings.Index(digest, "program_stop_code=TOOL_OWNER_INTERRUPTED"), strings.Index(digest, "sandbox_refusals:"), strings.Index(digest, "policy guidance")
	if stop < 0 || refusal < stop || remedy < refusal {
		t.Fatalf("digest does not show the interruption, then the refusal, then the remedy:\n%s", digest)
	}

	stopped.Handle, stopped.UnshownRefusals = "h-shown", 0
	service.HandleCommandCompletion(t.Context(), stopped)
	if len(f.emitted) != 1 {
		t.Fatalf("stopped job whose refusals were shown emitted again: %v", f.emitted)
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
	service.Observe("session", "unreported-handle")

	completion := bgprocess.Completion{
		SessionID:         "session",
		Handle:            "bg-git",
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
	if len(f.captures) != 1 || f.captures[0].Command != "git push origin main" {
		t.Fatalf("source run captures = %+v, want 1 git push capture", f.captures)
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

func TestCommandCompletionPresentationClaimsAcrossWaitWatchAndKick(t *testing.T) {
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

	// Explicit watch claims completion without enqueueing a fallback kick, while recording verification.
	rec1, err := watches.Register(t.Context(), watch.RegisterRequest{
		Owner:      owner,
		Conditions: []awaitstore.Condition{{Kind: watch.ConditionProcessDone, Handles: []string{"cmd-watched"}}},
	})
	testutil.FailErr(t, "register watch", err)

	service.HandleCommandCompletion(t.Context(), bgprocess.Completion{
		SessionID:  "session",
		Handle:     "cmd-watched",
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
		t.Fatalf("explicit watch completion leaked kick=%v wake=%v", f.emitted, f.wakes)
	}
	view1, err := watches.Inspect(t.Context(), owner, rec1.Handle)
	testutil.FailErr(t, "inspect watched completion", err)
	if view1.PendingMatches != 1 {
		t.Fatalf("pending watch matches = %d, want 1", view1.PendingMatches)
	}

	// Uncovered completion queues one fallback kick; a later watch claim transfers and drops that queued kick.
	service.HandleCommandCompletion(t.Context(), bgprocess.Completion{
		SessionID:  "session",
		Handle:     "cmd-transfer",
		OriginTool: "command",
		RunID:      "occ-transfer",
		Stages:     []hostcmd.StageResult{{Command: "echo transfer"}},
		FinishedAt: now,
	})
	if len(f.emitted) != 1 || len(f.captures) != 2 {
		t.Fatalf("fallback kick emitted=%d captures=%d, want 1 and 2", len(f.emitted), len(f.captures))
	}
	_, err = watches.Register(t.Context(), watch.RegisterRequest{
		Owner:      owner,
		Conditions: []awaitstore.Condition{{Kind: watch.ConditionProcessDone, Handles: []string{"cmd-transfer"}}},
	})
	testutil.FailErr(t, "register transfer watch", err)
	service.HandleCommandCompletion(t.Context(), bgprocess.Completion{
		SessionID:  "session",
		Handle:     "cmd-transfer",
		OriginTool: "command",
		RunID:      "occ-transfer",
		FinishedAt: now,
	})
	if len(f.emitted) != 0 || len(f.dropped) != 1 || f.dropped[0] != "cmd-transfer" {
		t.Fatalf("expected queued kick dropped on watch claim: emitted=%v dropped=%v", f.emitted, f.dropped)
	}

	// An already-admitted kick supplies its receipt ID without leaving a second pending notification.
	_, err = watch.ClaimPresentation(t.Context(), watches, owner, "occ-admitted", watch.ClaimFallbackKick, true, "msg-kick-receipt-1")
	testutil.FailErr(t, "seed admitted kick", err)
	recAdmitted, err := watches.Register(t.Context(), watch.RegisterRequest{
		Owner:      owner,
		Conditions: []awaitstore.Condition{{Kind: watch.ConditionProcessDone, Handles: []string{"cmd-admitted"}}},
	})
	testutil.FailErr(t, "register post-admission watch", err)
	service.HandleCommandCompletion(t.Context(), bgprocess.Completion{
		SessionID:  "session",
		Handle:     "cmd-admitted",
		OriginTool: "command",
		RunID:      "occ-admitted",
		FinishedAt: now,
	})
	viewAdmitted, err := watches.Inspect(t.Context(), owner, recAdmitted.Handle)
	testutil.FailErr(t, "inspect post-admission watch", err)
	if viewAdmitted.PendingMatches != 0 || len(viewAdmitted.RetainedRefs) != 1 || viewAdmitted.RetainedRefs[0] != "msg-kick-receipt-1" {
		t.Fatalf("expected admitted receipt attached with 0 pending matches: %+v", viewAdmitted)
	}
}

type workerSessionFixture struct {
	*completionFixture
	sess *api.Session
}

func (w *workerSessionFixture) Get(context.Context, string) (*api.Session, error) {
	return w.sess, nil
}

func TestWorkerCommandCompletionAndRefusalNotices(t *testing.T) {
	ctx := t.Context()
	guidance.SetGuidanceRenderer(promptstest.GuidanceRenderer(t))
	database := testdbfixture.Open(t, "worker-process-notices.db")
	testdbseed.InsertSession(t, database, "parent-session", testdbseed.DefaultProjectID)
	testdbseed.InsertChildSession(t, database, "worker-session", "parent-session")

	base := &completionFixture{waiting: true}
	f := &workerSessionFixture{
		completionFixture: base,
		sess: &api.Session{
			ID:              "worker-session",
			ParentSessionID: "parent-session",
			Status:          api.SessionStatusBusy,
		},
	}
	service := New(database, f, base, base, base)
	service.SetLoop(base, base)
	watches := watch.NewStore(database, nil, watch.ProjectRootAuthority(database))
	service.SetWatches(watches)
	now := time.Now()

	// 1. Worker sleeping on a matching wait: both callbacks wake the wait and do not queue a duplicate notice.
	service.HandleCommandCompletion(ctx, bgprocess.Completion{
		SessionID: "worker-session", Handle: "handle", OriginTool: "command", RunID: "run-wait", FinishedAt: now,
	})
	service.HandleCommandRefusal(ctx, bgprocess.RefusalNotice{
		SessionID: "worker-session", Handle: "handle", OriginTool: "command", StartedAt: now, Unshown: 1,
	})
	if len(base.wakes) != 2 || base.wakes[0] != anchor.ProcessFinished || base.wakes[1] != anchor.ProcessRefused || len(base.emitted) != 0 {
		t.Fatalf("worker with wait: wakes=%v emitted=%v", base.wakes, base.emitted)
	}

	// 2. Worker without a wait: both callbacks emit notices (the binding decides, not IsWorkerChild).
	base.waiting = false
	service.HandleCommandCompletion(ctx, bgprocess.Completion{
		SessionID: "worker-session", Handle: "cmd-unwatched", OriginTool: "command", RunID: "run-unwatched", FinishedAt: now,
	})
	service.HandleCommandRefusal(ctx, bgprocess.RefusalNotice{
		SessionID: "worker-session", Handle: "cmd-running", OriginTool: "command", StartedAt: now, Unshown: 1,
	})
	if len(base.emitted) != 2 || base.emitted[0] != anchor.ProcessFinished || base.emitted[1] != anchor.ProcessRefused || len(base.wakes) != 2 {
		t.Fatalf("worker without wait: wakes=%v emitted=%v", base.wakes, base.emitted)
	}

	// A watch claim on a worker still suppresses the fallback completion notice.
	_, err := watches.Register(ctx, watch.RegisterRequest{
		Owner:      watch.Owner{Kind: watch.OwnerSession, ProjectID: testdbseed.DefaultProjectID, SessionID: "worker-session"},
		Conditions: []awaitstore.Condition{{Kind: watch.ConditionProcessDone, Handles: []string{"cmd-watched"}}},
	})
	testutil.FailErr(t, "register worker watch", err)
	service.HandleCommandCompletion(ctx, bgprocess.Completion{
		SessionID: "worker-session", Handle: "cmd-watched", OriginTool: "command", RunID: "run-watched", FinishedAt: now,
	})
	if len(base.emitted) != 2 || len(base.wakes) != 2 {
		t.Fatalf("worker watched completion emitted duplicate: wakes=%v emitted=%v", base.wakes, base.emitted)
	}

	// 3. Worker that finished in the meantime (idle, no wait): neither callback wakes/restarts it.
	f.sess = &api.Session{
		ID:              "worker-session",
		ParentSessionID: "parent-session",
		Status:          api.SessionStatusIdle,
	}
	service.HandleCommandCompletion(ctx, bgprocess.Completion{
		SessionID: "worker-session", Handle: "cmd-late", OriginTool: "command", RunID: "run-late", FinishedAt: now,
	})
	service.HandleCommandRefusal(ctx, bgprocess.RefusalNotice{
		SessionID: "worker-session", Handle: "cmd-late", OriginTool: "command", StartedAt: now, Unshown: 1,
	})
	if len(base.wakes) != 2 {
		t.Fatalf("finished worker was woken by late notice: wakes=%v", base.wakes)
	}
}

type failOnceSessionStore struct {
	failOnce bool
	sess     *api.Session
}

func (s *failOnceSessionStore) Get(context.Context, string) (*api.Session, error) {
	if s.failOnce {
		s.failOnce = false
		return nil, errors.New("chat store unavailable")
	}
	return s.sess, nil
}

// TestHandleCommandRefusalDeliversWithoutChatWithAndWithoutWait verifies that a
// transient chat-read failure drops only added policy advice, still wakes a
// waiting session or queues the refusal, and returns false when nothing took it.
func TestHandleCommandRefusalDeliversWithoutChatWithAndWithoutWait(t *testing.T) {
	ctx := t.Context()
	obs := confine.Observation{
		Applied: true,
		Running: true,
		Refusals: confine.SandboxRefusals{
			Witness:  confine.WitnessKernel,
			Refusals: []confine.SandboxRefusal{{Operation: "network-bind", Target: "/tmp/u.sock", Count: 1, Recovery: confine.RecoverHostExecution}},
		},
	}
	notice := bgprocess.RefusalNotice{
		SessionID: "worker-session", Handle: "handle", OriginTool: "command",
		Mode: bgprocess.JobModeBackground, StartedAt: time.Now(), Unshown: 1, Observation: obs,
	}

	// 1. With a matching wait and unreadable chat: wakes wait without added advice.
	baseWait := &completionFixture{waiting: true}
	var wokenEnv anchor.Envelope
	storeWait := &failOnceSessionStore{failOnce: true, sess: &api.Session{ID: "worker-session"}}
	svcWait := New(testdbfixture.Open(t, "refusal-wait.db"), storeWait, baseWait, baseWait, baseWait)
	svcWait.SetLoop(baseWait, captureRefusalNudge{base: baseWait, onRefused: func(env anchor.Envelope) { wokenEnv = env }})
	if !svcWait.HandleCommandRefusal(ctx, notice) {
		t.Fatal("HandleCommandRefusal returned false when wait accepted refusal without chat")
	}
	if len(baseWait.wakes) != 1 || baseWait.wakes[0] != anchor.ProcessRefused {
		t.Fatalf("wakes = %v, want [process.refused]", baseWait.wakes)
	}
	if wokenEnv.CommandRefusal == nil {
		t.Fatal("wait refusal envelope omitted CommandRefusal")
	}
	wokenDigest := wokenEnv.CommandRefusal(ctx)
	if !strings.Contains(wokenDigest, "sandbox_refusals:") || strings.Contains(wokenDigest, "policy guidance") {
		t.Fatalf("wait refusal digest without chat = %q", wokenDigest)
	}
	if !strings.Contains(wokenDigest, "state=unknown") {
		t.Fatalf("refusal without background registry should report state=unknown, got %q", wokenDigest)
	}

	// 2. Without a wait and unreadable chat once: queues refusal; at delivery when
	// chat is readable again, CommandRefusal includes the added advice.
	baseQueue := &completionFixture{waiting: false}
	storeQueue := &failOnceSessionStore{failOnce: true, sess: &api.Session{ID: "worker-session"}}
	svcQueue := New(testdbfixture.Open(t, "refusal-queue.db"), storeQueue, baseQueue, baseQueue, baseQueue)
	svcQueue.SetLoop(baseQueue, baseQueue)
	if !svcQueue.HandleCommandRefusal(ctx, notice) {
		t.Fatal("HandleCommandRefusal returned false when queue accepted refusal without chat")
	}
	if len(baseQueue.emitted) != 1 || baseQueue.emitted[0] != anchor.ProcessRefused {
		t.Fatalf("emitted = %v, want [process.refused]", baseQueue.emitted)
	}
	env := baseQueue.envelopes[0]
	if env.CommandRefusal == nil {
		t.Fatal("queued refusal envelope omitted live CommandRefusal")
	}
	firstRender := env.CommandRefusal(ctx)
	if !strings.Contains(firstRender, "sandbox_refusals:") || strings.Contains(firstRender, "policy guidance") {
		t.Fatalf("initial queued digest without chat = %q", firstRender)
	}
	delivered := env.CommandRefusal(ctx)
	if !strings.Contains(delivered, "sandbox_refusals:") || !strings.Contains(delivered, "policy guidance") {
		t.Fatalf("delivered refusal after chat recovered = %q", delivered)
	}

	// 3. Neither wait nor guidance queue available: returns false so refusals stay unshown.
	svcNone := New(testdbfixture.Open(t, "refusal-none.db"), storeQueue, baseQueue, baseQueue, nil)
	if svcNone.HandleCommandRefusal(ctx, notice) {
		t.Fatal("HandleCommandRefusal returned true when neither wait nor queue took it")
	}

	// 4. Wait drops the wake because the wait ended in between: falls back to Guidance.EmitQueued.
	baseEnded := &completionFixture{waiting: false}
	svcEnded := New(testdbfixture.Open(t, "refusal-ended.db"), storeQueue, baseEnded, baseEnded, baseEnded)
	svcEnded.SetLoop(baseEnded, staticRefusalNudge{state: api.WakeStateHeld, reason: api.WakeReasonActiveHold})
	if !svcEnded.HandleCommandRefusal(ctx, notice) {
		t.Fatal("HandleCommandRefusal returned false when wait ended in between and queue accepted")
	}
	if len(baseEnded.emitted) != 1 || baseEnded.emitted[0] != anchor.ProcessRefused {
		t.Fatalf("emitted after wait ended = %v, want [process.refused]", baseEnded.emitted)
	}

	// 5. Wait drops the wake because the user stopped the session: does not queue and returns false.
	baseStopped := &completionFixture{waiting: false}
	svcStopped := New(testdbfixture.Open(t, "refusal-stopped.db"), storeQueue, baseStopped, baseStopped, baseStopped)
	svcStopped.SetLoop(baseStopped, staticRefusalNudge{state: api.WakeStateDropped, reason: api.WakeReasonUserStopped})
	if svcStopped.HandleCommandRefusal(ctx, notice) {
		t.Fatal("HandleCommandRefusal returned true when session was stopped by user")
	}
	if len(baseStopped.emitted) != 0 {
		t.Fatalf("stopped session queued refusal = %v, want none", baseStopped.emitted)
	}
}

type staticRefusalNudge struct {
	state  api.WakeState
	reason api.WakeReason
}

func (staticRefusalNudge) NudgeProcessFinished(context.Context, string, string, anchor.Envelope) {}
func (n staticRefusalNudge) NudgeProcessRefused(ctx context.Context, sessionID, _ string, _ anchor.Envelope) *actionoutcome.Ticket {
	s := &actionoutcome.Session{Wakes: actionoutcome.NewHistory[actionoutcome.WakeRecord](1)}
	ticket := s.Receive(ctx, sessionID, 1, string(anchor.ProcessRefused))
	ticket.Record(n.state, n.reason, "", "")
	return ticket
}

type captureRefusalNudge struct {
	base      *completionFixture
	onRefused func(anchor.Envelope)
}

func (c captureRefusalNudge) NudgeProcessFinished(ctx context.Context, s, h string, env anchor.Envelope) {
	c.base.NudgeProcessFinished(ctx, s, h, env)
}

func (c captureRefusalNudge) NudgeProcessRefused(ctx context.Context, s, h string, env anchor.Envelope) *actionoutcome.Ticket {
	ticket := c.base.NudgeProcessRefused(ctx, s, h, env)
	if c.onRefused != nil {
		c.onRefused(env)
	}
	return ticket
}
