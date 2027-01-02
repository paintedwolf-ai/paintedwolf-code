package verification

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/inspector"
	"github.com/lycaon/lycaon/internal/promptresult"
	"github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubVerifyWorkflow struct {
	required bool
	err      error
}

func (s stubVerifyWorkflow) ActivePhaseRequiresEvidence(context.Context, string, string) (bool, error) {
	return s.required, s.err
}

type stubVerifyCmdConfig struct{ cmd string }

func (s stubVerifyCmdConfig) VerifyTestCommand(string) string { return s.cmd }

type failingEvidenceStore struct{ err error }

func (f failingEvidenceStore) Append(context.Context, string, evidence.Record) error { return f.err }
func (f failingEvidenceStore) ReadAll(context.Context, string, string, string, evidence.GateType) ([]evidence.Record, error) {
	return nil, f.err
}

type unreadableBindings struct {
	scope.Store
	err error
}

func (s unreadableBindings) GetWorktreeBinding(context.Context, string) (*store.WorktreeBinding, bool, error) {
	return nil, false, s.err
}

func newSourceGateTestService(t *testing.T, rev, root string) (*Service, *api.Session, *string, *string) {
	t.Helper()
	sessions := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := sessions.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	sess.ProjectID, sess.WorkspacePath = "project", t.TempDir()

	curRev, curRoot := rev, root
	m := New(sessions.Sessions, sessions.Transcript, scope.New(sessions.Sessions), nil)
	m.SetDataDir(t.TempDir())
	m.SetEvidenceStore(inspector.NewJSONLStore(inspector.DefaultEvidenceDir))
	m.SetWorkflow(stubVerifyWorkflow{required: true})
	m.SetRevisionSource(func(context.Context, string) (string, string) {
		return curRev, curRoot
	})
	return m, sess, &curRev, &curRoot
}

func appendGateRecord(t *testing.T, m *Service, sess *api.Session, id, cmd, cwd, rev, root string, verdict evidence.GateVerdict, at time.Time) {
	t.Helper()
	rec := evidence.Record{
		GateType:    string(evidence.GateTypeVerify),
		RunID:       sess.ID,
		Slot:        VerifySlot,
		GateVerdict: string(verdict),
		RecordedAt:  at.UTC().Format(time.RFC3339Nano),
		Artifacts: map[string]any{
			"check_id":           id,
			"is_check":           true,
			"producer":           ProducerVerify,
			"command":            cmd,
			"cwd":                cwd,
			"source_revision":    rev,
			"source_root_digest": root,
		},
	}
	testutil.FailErr(t, "append evidence", m.evidenceStore.Append(t.Context(), m.EvidenceRootFor(sess), rec))
}

func TestEvaluateSourceGate_CurrentFailureStaleSupersededAndUnavailable(t *testing.T) {
	now := time.Now().UTC()
	history := []api.Message{{Role: api.MessageRoleUser, CreatedAt: now}}

	t.Run("single current failure or unverifiable justifies blocker without passing", func(t *testing.T) {
		for _, verdict := range []evidence.GateVerdict{evidence.GateVerdictFailed, evidence.GateVerdictUnverifiable} {
			m, sess, _, _ := newSourceGateTestService(t, "rev-1", "root-1")
			appendGateRecord(t, m, sess, "chk-1", "go test ./...", ".", "rev-1", "root-1", verdict, now.Add(time.Second))
			eval, err := m.EvaluateSourceGate(t.Context(), sess, history)
			testutil.FailErr(t, "EvaluateSourceGate", err)
			if !eval.Required || eval.Passed || !eval.CurrentFailed || !eval.HasSourceBlocker() {
				t.Fatalf("verdict=%s eval=%+v, want CurrentFailed and HasSourceBlocker", verdict, eval)
			}
		}
	})

	t.Run("stale failure after source edit is not a current failure", func(t *testing.T) {
		m, sess, curRev, _ := newSourceGateTestService(t, "rev-1", "root-1")
		appendGateRecord(t, m, sess, "chk-1", "go test ./...", ".", "rev-1", "root-1", evidence.GateVerdictFailed, now.Add(time.Second))
		*curRev = "rev-2"
		eval, err := m.EvaluateSourceGate(t.Context(), sess, history)
		testutil.FailErr(t, "EvaluateSourceGate", err)
		if eval.Passed || eval.CurrentFailed || eval.HasSourceBlocker() {
			t.Fatalf("stale failure must not justify blocker: eval=%+v", eval)
		}
	})

	t.Run("later pass supersedes earlier failure for same check", func(t *testing.T) {
		m, sess, _, _ := newSourceGateTestService(t, "rev-1", "root-1")
		appendGateRecord(t, m, sess, "chk-1", "go test ./...", ".", "rev-1", "root-1", evidence.GateVerdictFailed, now.Add(time.Second))
		appendGateRecord(t, m, sess, "chk-2", "go test ./...", ".", "rev-1", "root-1", evidence.GateVerdictPassed, now.Add(2*time.Second))
		eval, err := m.EvaluateSourceGate(t.Context(), sess, history)
		testutil.FailErr(t, "EvaluateSourceGate", err)
		if !eval.Passed || eval.CurrentFailed || eval.HasSourceBlocker() {
			t.Fatalf("later pass must supersede failure: eval=%+v", eval)
		}
	})

	t.Run("honors declared checker, folder, and turn boundary", func(t *testing.T) {
		m, sess, _, _ := newSourceGateTestService(t, "rev-1", "root-1")
		m.SetVerifyConfig(stubVerifyCmdConfig{cmd: "go test ./..."})
		// Prior turn failure
		appendGateRecord(t, m, sess, "chk-old", "go test ./...", ".", "rev-1", "root-1", evidence.GateVerdictFailed, now.Add(-time.Minute))
		// Wrong checker
		appendGateRecord(t, m, sess, "chk-other", "go test ./pkg/...", ".", "rev-1", "root-1", evidence.GateVerdictFailed, now.Add(time.Second))
		// Wrong folder
		appendGateRecord(t, m, sess, "chk-sub", "go test ./...", "sub", "rev-1", "root-1", evidence.GateVerdictFailed, now.Add(2*time.Second))
		eval, err := m.EvaluateSourceGate(t.Context(), sess, history)
		testutil.FailErr(t, "EvaluateSourceGate", err)
		if eval.Passed || eval.CurrentFailed || eval.HasSourceBlocker() {
			t.Fatalf("non-applicable failures must not justify blocker: eval=%+v", eval)
		}
	})

	t.Run("unavailable execution permits reporting limitation while callable or loadable does not", func(t *testing.T) {
		m, sess, _, _ := newSourceGateTestService(t, "rev-1", "root-1")
		noExecCtx := toolreach.WithRequest(t.Context(), toolreach.Offered([]string{"read"}))
		eval, err := m.EvaluateSourceGate(noExecCtx, sess, history)
		testutil.FailErr(t, "EvaluateSourceGate noExec", err)
		if eval.Passed || eval.CurrentFailed || !eval.ExecutionUnavailable || !eval.HasSourceBlocker() {
			t.Fatalf("unavailable execution eval=%+v, want ExecutionUnavailable without CurrentFailed", eval)
		}
		loadableCtx := toolreach.WithRequest(t.Context(), toolreach.Freeze([]string{"request_tools"}, toolsurface.Compile([]string{"request_tools"}, []string{"command"})).
			WithPrograms(func(name string) bool { return name == "verify" }))
		evalLoad, err := m.EvaluateSourceGate(loadableCtx, sess, history)
		testutil.FailErr(t, "EvaluateSourceGate loadable", err)
		if evalLoad.ExecutionUnavailable || evalLoad.HasSourceBlocker() {
			t.Fatalf("a loadable check must not count as unavailable: eval=%+v", evalLoad)
		}
	})

	t.Run("an unknown working folder keeps a passed check from opening the gate", func(t *testing.T) {
		m, sess, _, _ := newSourceGateTestService(t, "rev-1", "root-1")
		appendGateRecord(t, m, sess, "chk-1", "go test ./...", ".", "rev-1", "root-1", evidence.GateVerdictPassed, now.Add(time.Second))
		eval, err := m.EvaluateSourceGate(t.Context(), sess, history)
		testutil.FailErr(t, "EvaluateSourceGate", err)
		if !eval.Passed {
			t.Fatalf("eval=%+v, want Passed", eval)
		}
		wantErr := errors.New("binding read failed")
		m.workspace = scope.New(unreadableBindings{err: wantErr})
		eval, err = m.EvaluateSourceGate(t.Context(), sess, history)
		if !errors.Is(err, wantErr) || eval.Passed {
			t.Fatalf("eval=%+v err=%v, want %v and a closed gate", eval, err, wantErr)
		}
	})

	t.Run("read failures and unidentified source return error so state stays unknown", func(t *testing.T) {
		m, sess, curRev, curRoot := newSourceGateTestService(t, "", "")
		appendGateRecord(t, m, sess, "chk-1", "go test ./...", ".", "rev-1", "root-1", evidence.GateVerdictFailed, now.Add(time.Second))
		if _, err := m.EvaluateSourceGate(t.Context(), sess, history); err == nil {
			t.Fatal("unidentified source must return error")
		}
		*curRev, *curRoot = "rev-1", "root-1"
		wantErr := errors.New("evidence read failed")
		m.SetEvidenceStore(failingEvidenceStore{err: wantErr})
		if _, err := m.EvaluateSourceGate(t.Context(), sess, history); !errors.Is(err, wantErr) {
			t.Fatalf("evidence store error = %v, want %v", err, wantErr)
		}
	})
}

func TestOnlySourceVerifyOpenLeavesAndAllowsBlockedSourceVerifyLeaves(t *testing.T) {
	if OnlySourceVerifyOpenLeaves(nil) || OnlySourceVerifyOpenLeaves([]string{}) {
		t.Fatal("empty open leaves must return false")
	}
	if !OnlySourceVerifyOpenLeaves([]string{" evidence_passed:verify "}) {
		t.Fatal("trimmed source verify leaf must return true")
	}
	if !OnlySourceVerifyOpenLeaves([]string{"evidence_passed:test"}) {
		t.Fatal("workflow test evidence alias must resolve to verify")
	}
	if OnlySourceVerifyOpenLeaves([]string{"evidence_passed:verify", "verdict"}) {
		t.Fatal("mixed open leaves must return false")
	}
	noSource := &promptresult.EligibilityDisposition{Status: promptresult.EligibilityStatusBlockedReport, SourceVerifyBlocked: false}
	if AllowsBlockedSourceVerifyLeaves(noSource, []string{"evidence_passed:verify"}) {
		t.Fatal("blocked_report without host source blocker must not waive verify leaf")
	}
	withSource := &promptresult.EligibilityDisposition{Status: promptresult.EligibilityStatusBlockedReport, SourceVerifyBlocked: true}
	if !AllowsBlockedSourceVerifyLeaves(withSource, []string{"evidence_passed:verify"}) {
		t.Fatal("blocked_report with host source blocker must allow verify leaf")
	}
	if AllowsBlockedSourceVerifyLeaves(withSource, []string{"evidence_passed:verify", "verdict"}) {
		t.Fatal("unrelated open leaf must still block")
	}
}

func TestEvaluateSourceGate_BlockerKeyChangesWhenBlockerIsReplaced(t *testing.T) {
	now := time.Now().UTC()
	history := []api.Message{{Role: api.MessageRoleUser, CreatedAt: now}}
	m, sess, _, _ := newSourceGateTestService(t, "rev-1", "root-1")
	appendGateRecord(t, m, sess, "chk-a1", "go test ./a", ".", "rev-1", "root-1", evidence.GateVerdictFailed, now.Add(time.Second))
	evalA, err := m.EvaluateSourceGate(t.Context(), sess, history)
	testutil.FailErr(t, "EvaluateSourceGate A", err)
	if !evalA.HasSourceBlocker() || evalA.BlockerKey == "" {
		t.Fatalf("expected non-empty BlockerKey for failure A, got %+v", evalA)
	}
	// A now passes, while B fails on the same source revision.
	appendGateRecord(t, m, sess, "chk-a2", "go test ./a", ".", "rev-1", "root-1", evidence.GateVerdictPassed, now.Add(2*time.Second))
	appendGateRecord(t, m, sess, "chk-b1", "go test ./b", ".", "rev-1", "root-1", evidence.GateVerdictFailed, now.Add(3*time.Second))
	evalB, err := m.EvaluateSourceGate(t.Context(), sess, history)
	testutil.FailErr(t, "EvaluateSourceGate B", err)
	if !evalB.HasSourceBlocker() || evalB.BlockerKey == "" || evalB.BlockerKey == evalA.BlockerKey {
		t.Fatalf("replaced blocker must produce a distinct BlockerKey: A=%q B=%q", evalA.BlockerKey, evalB.BlockerKey)
	}
}
