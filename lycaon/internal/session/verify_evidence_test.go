package session

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/inspector"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/verification"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubVerifyConfig struct{ cmd string }

var exitZero = 0

func (s stubVerifyConfig) VerifyTestCommand(string) string { return s.cmd }

// verifyGateHarness creates a session with persistent evidence.
func verifyGateHarness(t *testing.T, declared string) (*Host, *api.Session, []api.Message, *sessionstore.Repositories) {
	t.Helper()
	ctx := context.Background()
	sessions := storetest.New(t, "verify-proj")
	mgr := NewHost(sessions, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	mgr.SetDataDir(t.TempDir())
	mgr.Verification.SetEvidenceStore(inspector.NewJSONLStore(inspector.DefaultEvidenceDir))
	mgr.Verification.SetRevisionSource(func(_ context.Context, root string) (string, string) {
		return invocation.SourceRevisionForRoot(root)
	})
	if declared != "" {
		mgr.Verification.SetVerifyConfig(stubVerifyConfig{cmd: declared})
	}
	sess, err := sessions.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, "verify-proj")
	testutil.FailErr(t, "create verify session", err)
	sess.WorkspacePath = testdbseed.OrchestrationWorkspace(t, sessions.DB(), sess.ID)
	history := []api.Message{{Role: api.MessageRoleUser, Content: "do the work", CreatedAt: time.Now().Add(-time.Minute)}}
	return mgr, sess, history, sessions
}

// statedRun supplies a terminal invocation result.
func statedRun(command string, exitCode int) tools.SourceRunCapture {
	verdict := api.SourceVerdictPassed
	if exitCode != 0 {
		verdict = api.SourceVerdictFailed
	}
	return tools.SourceRunCapture{Command: command, ExitCode: exitCode, Verdict: verdict, IsCheck: true, Cwd: "."}
}

func recordVerify(t *testing.T, m *Host, sess *api.Session, command string, exitCode int) {
	t.Helper()
	run := statedRun(command, exitCode)
	run.SourceRevision, run.SourceRootDigest = invocation.SourceRevisionForRoot(sess.WorkspacePath)
	m.Verification.RecordSourceRunEvidence(context.Background(), sess.ID, sess, verification.ProducerVerify, run)
}

func recordCommand(t *testing.T, m *Host, sess *api.Session, command string, exitCode int) {
	t.Helper()
	run := statedRun(command, exitCode)
	run.SourceRevision, run.SourceRootDigest = invocation.SourceRevisionForRoot(sess.WorkspacePath)
	m.Verification.RecordSourceRunEvidence(context.Background(), sess.ID, sess, verification.ProducerCommand, run)
}

// workSince appends a completed write so the turn counts as implementation work.
func workSince(history []api.Message) []api.Message {
	return append(history,
		api.Message{Role: api.MessageRoleAssistant, ToolCalls: []api.ToolCall{{ID: "c1", Name: "write", Args: map[string]any{"path": "a.go"}}}},
		api.Message{Role: api.MessageRoleTool, Content: "ok", ToolResult: &api.ToolResult{
			Outcome:   api.ToolResultOutcomeCompleted,
			FileEdits: []api.FileEditSnapshot{{Path: "a.go"}},
		}},
	)
}

type verifyWorkflowStub struct {
	stubWorkflowManifest
	required bool
}

func (s verifyWorkflowStub) ActivePhaseRequiresEvidence(context.Context, string, string) (bool, error) {
	return s.required, nil
}

func TestWorkflowVerifyGateStateRequiresExplicitWorkflowEvidence(t *testing.T) {
	mgr, sess, history, _ := verifyGateHarness(t, "")
	history = workSince(history)
	if required, passed, repair, unverified := mgr.Verification.WorkflowGateState(context.Background(), sess, history); required || passed || repair || unverified {
		t.Fatalf("changed source invented a workflow gate: (%v,%v,%v,%v)", required, passed, repair, unverified)
	}

	mgr.SetWorkflowDomains(workflowDomainFixture(verifyWorkflowStub{required: true}))
	if required, passed, repair, unverified := mgr.Verification.WorkflowGateState(context.Background(), sess, history); !required || passed || repair || unverified {
		t.Fatalf("required workflow gate = (%v,%v,%v,%v) want (true,false,false,false)", required, passed, repair, unverified)
	}
}

func TestVerifyGateState_undeclaredReadOnlyHasNothingToVerify(t *testing.T) {
	mgr, sess, history, _ := verifyGateHarness(t, "")
	if p, r, u, err := mgr.Verification.GateState(context.Background(), sess, history); err != nil || p || r || u {
		t.Fatalf("no command, no work = (pass %v, repair %v, unverified %v, err %v) want all false and nil err", p, r, u, err)
	}
	// An undeclared project can still provide explicit proof through verify.
	recordVerify(t, mgr, sess, "go test ./...", 0)
	if p, _, _, err := mgr.Verification.GateState(context.Background(), sess, history); err != nil || !p {
		t.Fatalf("undeclared: explicit passing verify should cover the current revision: pass=%v err=%v", p, err)
	}
}

func TestVerifyGateState_undeclaredWithWorkIsUnverified(t *testing.T) {
	mgr, sess, history, _ := verifyGateHarness(t, "")
	history = workSince(history)
	if p, r, u, err := mgr.Verification.GateState(context.Background(), sess, history); err != nil || p || r || u {
		t.Fatalf("work, no attempt = (pass %v, repair %v, unverified %v, err %v) want all false and nil err", p, r, u, err)
	}
	recordVerify(t, mgr, sess, "go test ./...", 0)
	if p, _, u, err := mgr.Verification.GateState(context.Background(), sess, history); err != nil || !p || u {
		t.Fatalf("undeclared explicit pass = (pass %v, unverified %v, err %v) want (true,false,nil)", p, u, err)
	}
}

func TestVerifyGateState_failingExitIsRepair(t *testing.T) {
	mgr, sess, history, _ := verifyGateHarness(t, "go test ./...")
	recordVerify(t, mgr, sess, "go test ./...", 1)
	p, r, u, err := mgr.Verification.GateState(context.Background(), sess, history)
	if err != nil || p || !r || u {
		t.Fatalf("one failing exit = (pass %v, repair %v, unverified %v, err %v) want (false,true,false,nil)", p, r, u, err)
	}
}

func TestVerifyGateState_capExhaustedIsUnverified(t *testing.T) {
	mgr, sess, history, _ := verifyGateHarness(t, "go test ./...")
	// Under the cap: still repair.
	recordVerify(t, mgr, sess, "go test ./...", 1)
	recordVerify(t, mgr, sess, "go test ./...", 1)
	if _, r, u, _ := mgr.Verification.GateState(context.Background(), sess, history); !r || u {
		t.Fatalf("under cap = (repair %v, unverified %v) want (true,false)", r, u)
	}
	// At the cap (3 failing attempts): stop steering to repair, admit unverified.
	recordVerify(t, mgr, sess, "go test ./...", 1)
	p, r, u, _ := mgr.Verification.GateState(context.Background(), sess, history)
	if p || r || !u {
		t.Fatalf("at cap = (pass %v, repair %v, unverified %v) want (false,false,true)", p, r, u)
	}
	// A later pass still wins over an exhausted run.
	recordVerify(t, mgr, sess, "go test ./...", 0)
	if p, _, u, _ := mgr.Verification.GateState(context.Background(), sess, history); !p || u {
		t.Fatalf("pass after exhaustion = (pass %v, unverified %v) want (true,false)", p, u)
	}
}

func TestVerifyGateState_declaredCommandMatch(t *testing.T) {
	mgr, sess, history, _ := verifyGateHarness(t, "./task check")
	// A selected command narrows the gate's accepted evidence.
	recordVerify(t, mgr, sess, "go test ./...", 0)
	if p, _, _, _ := mgr.Verification.GateState(context.Background(), sess, history); p {
		t.Fatal("declared gate must not pass on an unrelated command")
	}
	recordVerify(t, mgr, sess, "./task check", 0)
	if p, _, _, _ := mgr.Verification.GateState(context.Background(), sess, history); !p {
		t.Fatal("declared command passing should satisfy the gate")
	}
}

func TestVerifyGateState_sourceChangeInvalidatesPass(t *testing.T) {
	mgr, sess, history, _ := verifyGateHarness(t, "./task check")
	recordVerify(t, mgr, sess, "./task check", 0)
	if passed, _, _, _ := mgr.Verification.GateState(context.Background(), sess, history); !passed {
		t.Fatal("current revision did not accept its verify evidence")
	}
	repochangetest.Touch(t, sess.WorkspacePath)
	if passed, repair, unverified, _ := mgr.Verification.GateState(context.Background(), sess, history); passed || !repair || unverified {
		t.Fatalf("stale pass must retain its attempt: pass=%v repair=%v unverified=%v", passed, repair, unverified)
	}
	// Reverification of the new generation restores the gate.
	recordVerify(t, mgr, sess, "./task check", 0)
	if passed, _, _, _ := mgr.Verification.GateState(context.Background(), sess, history); !passed {
		t.Fatal("new revision did not accept fresh verify evidence")
	}
}

// Launch-only captures carry no terminal evidence.
func TestRecordSourceRunEvidenceIgnoresLaunchOnlyCapture(t *testing.T) {
	for _, producer := range []string{verification.ProducerVerify, verification.ProducerCommand} {
		t.Run(producer, func(t *testing.T) {
			mgr, sess, history, _ := verifyGateHarness(t, "./task check")
			mgr.Verification.RecordSourceRunEvidence(t.Context(), sess.ID, sess, producer, tools.SourceRunCapture{})
			if passed, repair, exhausted, _ := mgr.Verification.GateState(t.Context(), sess, history); passed || repair || exhausted {
				t.Fatalf("launch recorded as terminal evidence: pass=%v repair=%v exhausted=%v", passed, repair, exhausted)
			}
		})
	}
}

func TestVerifyGateState_undeclaredCommandPassSatisfies(t *testing.T) {
	mgr, sess, history, _ := verifyGateHarness(t, "")
	history = workSince(history)
	recordCommand(t, mgr, sess, "./ntp_check.py --json", 0)
	if p, _, u, _ := mgr.Verification.GateState(context.Background(), sess, history); !p || u {
		t.Fatalf("undeclared command pass = (pass %v, unverified %v) want (true,false)", p, u)
	}
}

func TestVerifyGateStateDeclaredAcceptsMatchingCommandPass(t *testing.T) {
	mgr, sess, history, _ := verifyGateHarness(t, "./task check")
	recordCommand(t, mgr, sess, "./task check", 0)
	if p, _, _, _ := mgr.Verification.GateState(context.Background(), sess, history); !p {
		t.Fatal("declared gate must accept its command through either execution tool")
	}
}

func TestVerifyGateState_commandUnverifiableCountsAsAttempt(t *testing.T) {
	mgr, sess, history, _ := verifyGateHarness(t, "")
	mgr.Verification.RecordSourceRunEvidence(context.Background(), sess.ID, sess, verification.ProducerCommand, tools.SourceRunCapture{
		Command: "./ntp_check.py --json", ExitCode: 1, Verdict: api.SourceVerdictUnverifiable,
		IsCheck: true,
	})
	p, r, u, _ := mgr.Verification.GateState(context.Background(), sess, history)
	if p || !r || u {
		t.Fatalf("unverifiable command = (pass %v, repair %v, unverified %v) want (false,true,false)", p, r, u)
	}
}

func TestWorkflowSourceVerifyPassedReadsCurrentSessionEvidence(t *testing.T) {
	ctx := t.Context()
	sessionStore := storetest.New(t, "verify-proj")
	mgr := NewHost(sessionStore, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	mgr.SetDataDir(t.TempDir())
	mgr.Verification.SetEvidenceStore(inspector.NewJSONLStore(inspector.DefaultEvidenceDir))
	mgr.Verification.SetRevisionSource(func(_ context.Context, root string) (string, string) {
		return invocation.SourceRevisionForRoot(root)
	})
	sess, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{ProjectID: "verify-proj"}, "verify-proj")
	testutil.FailErr(t, "create verify session", err)
	testdbseed.BindSessionWorkspace(t, sessionStore.DB(), sess.ID, t.TempDir())
	sess, err = sessionStore.Sessions.Get(ctx, sess.ID)
	testutil.FailErr(t, "reload session workspace", err)
	testutil.FailErr(t, "append user boundary", sessionStore.Transcript.AppendMessages(ctx, sess.ID, api.Message{
		ID: "user-1", Role: api.MessageRoleUser, Content: "fix it", CreatedAt: time.Now().Add(-time.Minute),
	}))
	recordVerify(t, mgr, sess, "go test ./...", 0)

	passed, err := mgr.Verification.WorkflowSourceVerifyPassed(ctx, sess.ID)
	testutil.FailErr(t, "WorkflowSourceVerifyPassed", err)
	if !passed {
		t.Fatal("current passing source verification was not projected to workflow conditions")
	}
}

func TestSourceRunEvidenceRequiresTerminalVerdict(t *testing.T) {
	for _, outcome := range []string{"", "unknown"} {
		t.Run(outcome, func(t *testing.T) {
			mgr, sess, history, _ := verifyGateHarness(t, "project-check")
			run := statedRun("project-check", 0)
			run.Verdict = outcome
			run.SourceRevision, run.SourceRootDigest = invocation.SourceRevisionForRoot(sess.WorkspacePath)
			mgr.Verification.RecordSourceRunEvidence(t.Context(), sess.ID, sess, verification.ProducerCommand, run)
			records, err := mgr.Verification.ReadSourceRecords(t.Context(), sess)
			testutil.FailErr(t, "read terminal evidence", err)
			if len(records) != 1 || records[0].GateVerdict != string(evidence.GateVerdictUnverifiable) {
				t.Fatalf("missing terminal verdict inferred an outcome: %+v", records)
			}
			if passed, _, _, _ := mgr.Verification.GateState(t.Context(), sess, history); passed {
				t.Fatal("exit code alone satisfied a workflow gate")
			}
		})
	}
}

func TestCommandCompletionRecordsPromotedCommandEvidence(t *testing.T) {
	ctx := context.Background()
	sessionStore := storetest.New(t, "verify-proj")
	mgr := NewHost(sessionStore, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	mgr.SetDataDir(t.TempDir())
	evidenceStore := inspector.NewJSONLStore(inspector.DefaultEvidenceDir)
	mgr.Verification.SetEvidenceStore(evidenceStore)
	sess, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{ProjectID: "verify-proj"}, "verify-proj")
	testutil.FailErr(t, "create completion session", err)

	finishedAt := time.Now().UTC()
	mgr.Processes.HandleCommandCompletion(ctx, bgprocess.Completion{
		Handle: "command-1", SessionID: sess.ID, ProjectID: sess.ProjectID,
		OriginTool: "command", RunID: sess.ID, Mode: bgprocess.JobModeAwaited,
		StartedAt: finishedAt.Add(-time.Minute), FinishedAt: finishedAt,
		TerminationReason: bgprocess.TerminationExited, ExitCode: 0,
		Stages: []hostcmd.StageResult{{Command: "./ntp_check.py --json", ExitCode: &exitZero}},
	})

	records, err := evidenceStore.ReadAll(
		ctx, mgr.Workspace.HostDataDir(sess.ProjectID), sess.ID, verification.VerifySlot, evidence.GateTypeVerify,
	)
	testutil.FailErr(t, "read completion command evidence", err)
	if len(records) != 1 {
		t.Fatalf("completion evidence records = %d want 1", len(records))
	}
	if records[0].TypedGateVerdict() != evidence.GateVerdictPassed {
		t.Fatalf("completion verdict = %q want passed", records[0].TypedGateVerdict())
	}
	if got, _ := records[0].Artifacts["producer"].(string); got != verification.ProducerCommand {
		t.Fatalf("producer = %q", got)
	}
}

func TestCommandCompletionRecordsPromotedVerifyEvidence(t *testing.T) {
	ctx := context.Background()
	sessionStore := storetest.New(t, "verify-proj")
	mgr := NewHost(sessionStore, Models{Client: nil, Provider: nil, Limits: settings.DefaultSessionLimits(), Cost: nil}, nil)
	mgr.SetDataDir(t.TempDir())
	evidenceStore := inspector.NewJSONLStore(inspector.DefaultEvidenceDir)
	mgr.Verification.SetEvidenceStore(evidenceStore)
	sess, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{ProjectID: "verify-proj"}, "verify-proj")
	testutil.FailErr(t, "create completion session", err)

	finishedAt := time.Now().UTC()
	mgr.Processes.HandleCommandCompletion(ctx, bgprocess.Completion{
		Handle: "command-1", SessionID: sess.ID, ProjectID: sess.ProjectID,
		OriginTool: "verify", RunID: sess.ID, Mode: bgprocess.JobModeAwaited,
		StartedAt: finishedAt.Add(-time.Minute), FinishedAt: finishedAt,
		TerminationReason: bgprocess.TerminationExited, ExitCode: 0,
		Stages: []hostcmd.StageResult{{Command: "./task check-fast", ExitCode: &exitZero}},
	})

	records, err := evidenceStore.ReadAll(
		ctx, mgr.Workspace.HostDataDir(sess.ProjectID), sess.ID, verification.VerifySlot, evidence.GateTypeVerify,
	)
	testutil.FailErr(t, "read completion verify evidence", err)
	if len(records) != 1 {
		t.Fatalf("completion evidence records = %d want 1", len(records))
	}
	if records[0].TypedGateVerdict() != evidence.GateVerdictPassed {
		t.Fatalf("completion verdict = %q want passed", records[0].TypedGateVerdict())
	}
}

func TestVerifyGateStatePreservesSelectedBashSemantics(t *testing.T) {
	for _, tc := range []struct {
		name, selected, executed string
		passed                   bool
	}{
		{"selected substitution", `value=$(printf checked); test "$value" = checked`, `value=$(printf checked); test "$value" = checked`, true},
		{"literal is not expansion", `test "$value" = checked`, `test '$value' = checked`, false},
		{"redirect destination", `tool > expected`, `tool > other`, false},
		{"control operator", `check && report`, `check || report`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mgr, sess, history, _ := verifyGateHarness(t, tc.selected)
			recordVerify(t, mgr, sess, tc.executed, 0)
			if passed, _, _, _ := mgr.Verification.GateState(t.Context(), sess, history); passed != tc.passed {
				t.Fatalf("selected=%q executed=%q passed=%v", tc.selected, tc.executed, passed)
			}
		})
	}
}

func TestVerifyGateRejectsIncompleteSourceEvidence(t *testing.T) {
	for _, missing := range []string{"revision", "root", "verdict"} {
		t.Run(missing, func(t *testing.T) {
			mgr, sess, history, _ := verifyGateHarness(t, "./task check")
			run := statedRun("./task check", 0)
			run.SourceRevision, run.SourceRootDigest = invocation.SourceRevisionForRoot(sess.WorkspacePath)
			switch missing {
			case "revision":
				run.SourceRevision = ""
			case "root":
				run.SourceRootDigest = ""
			case "verdict":
				run.Verdict = ""
			}
			mgr.Verification.RecordSourceRunEvidence(t.Context(), sess.ID, sess, verification.ProducerVerify, run)
			if passed, _, _, _ := mgr.Verification.GateState(t.Context(), sess, history); passed {
				t.Fatalf("missing %s accepted as a current pass", missing)
			}
		})
	}
}

func TestProgramVerificationEvidenceRetainsVerdictScope(t *testing.T) {
	const program = "019af176-8bc7-7000-8000-000000000001"
	for _, tc := range []struct {
		program string
		isCheck bool
		scope   any
	}{
		{program: "", isCheck: true, scope: nil},
		{program: program, isCheck: true, scope: "check"},
		{program: program, isCheck: false, scope: "program"},
	} {
		t.Run(fmt.Sprintf("%s check %v", tc.program, tc.isCheck), func(t *testing.T) {
			mgr, sess, _, _ := verifyGateHarness(t, "")
			evidenceStore := inspector.NewJSONLStore(inspector.DefaultEvidenceDir)
			mgr.Verification.SetEvidenceStore(evidenceStore)
			run := statedRun("false; printf reported", 0)
			run.ProgramID, run.IsCheck = tc.program, tc.isCheck
			mgr.Verification.RecordSourceRunEvidence(t.Context(), sess.ID, sess, verification.ProducerCommand, run)
			records, err := evidenceStore.ReadAll(t.Context(), mgr.Workspace.HostDataDir(sess.ProjectID), sess.ID, verification.VerifySlot, evidence.GateTypeVerify)
			testutil.FailErr(t, "read scoped verdict", err)
			if len(records) != 1 || records[0].TypedGateVerdict() != evidence.GateVerdictPassed {
				t.Fatalf("verification records = %+v", records)
			}
			id, named := records[0].Artifacts["program_id"]
			if scope := records[0].Artifacts["verdict_scope"]; named != (tc.program != "") || named && id != tc.program || scope != tc.scope {
				t.Fatalf("program = %v, scope = %v, want %q, %v", id, scope, tc.program, tc.scope)
			}
		})
	}
}
