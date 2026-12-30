package workeroutcomes_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/inspector"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/progress/progresstest"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/session/verification"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type verificationPhase bool

func (p verificationPhase) ActivePhaseRequiresEvidence(_ context.Context, _, kind string) (bool, error) {
	return bool(p) && kind == "verify", nil
}

func TestProgressSurveysSourceOnlyForVerificationEvidence(t *testing.T) {
	ctx := t.Context()
	repochangetest.DisableSentinel(t)
	root := t.TempDir()
	repochangetest.Watch(t, root)
	repochangetest.Acquire(t)
	path := filepath.Join(root, "input.txt")
	testutil.FailErr(t, "seed source", os.WriteFile(path, []byte("initial"), 0o600))
	ledger := sourceledger.New(testdbfixture.Open(t, "store.db"), t.TempDir(), sourceledger.Timing{})
	t.Cleanup(func() { _ = ledger.Snapshots.Close() })
	sess := &api.Session{ID: "root", WorkspacePath: root, ProjectID: "project"}
	sessions := &progressSessions{}
	checks := verification.New(sessions, sessions, nil, nil)
	checks.SetDataDir(t.TempDir())
	checks.SetEvidenceStore(inspector.NewJSONLStore(inspector.DefaultEvidenceDir))
	checks.SetSourceObservations(ledger.Inventory)
	rows := progresstest.New(t, sess.ID)
	state := workeroutcomes.NewState(workeroutcomes.StatePorts{
		SessionStore: sessions, TranscriptStore: sessions, Progress: rows, Verification: checks,
	})
	before := ledger.Snapshots.Metrics()
	for _, required := range []bool{false, true} {
		if required {
			progresstest.SeedRows(t, rows, sess.ID, progress.RowSpec{Label: "Verify"})
		}
		checks.SetWorkflow(verificationPhase(required))
		current := state.ForSession(ctx, sess)
		if !current.WrapupGatesLoaded || current.ProgressMissing == required {
			t.Fatalf("unexpected state with verification required=%v: %+v", required, current)
		}
		if after := ledger.Snapshots.Metrics(); after != before {
			t.Errorf("progress without evidence touched source (required=%v): %+v -> %+v", required, before, after)
		}
	}

	rev, digest := checks.SettledRevision(ctx, root)
	if rev == "" || digest == "" || ledger.Snapshots.Metrics().Surveys == before.Surveys {
		t.Fatal("explicit source capture did not survey the workspace")
	}
	checks.RecordSourceRunTerminal(ctx, sess, sess.ID, verification.ProducerVerify, tools.SourceRunCapture{
		CheckID: "check", Command: "check", Cwd: ".", IsCheck: true, Verdict: api.SourceVerdictPassed,
		SourceRevision: rev, SourceRootDigest: digest,
	}, time.Now().UTC())
	if _, passed, repair, unknown := checks.WorkflowGateState(ctx, sess, nil); !passed || repair || unknown {
		t.Fatal("current receipt did not satisfy verification")
	}
	testutil.FailErr(t, "change source", os.WriteFile(path, []byte("changed source"), 0o600))
	if _, passed, _, _ := checks.WorkflowGateState(ctx, sess, nil); passed {
		t.Fatal("changed source retained a passing verdict")
	}
}

func TestBatchReadyForSynthesisStaysClosedOnUnidentifiedSourceAndOpensOnExhaustedAttempts(t *testing.T) {
	ctx := t.Context()
	sess := &api.Session{ID: "root", WorkspacePath: t.TempDir(), ProjectID: "project"}
	sessions := &progressSessions{}
	checks := verification.New(sessions, sessions, nil, nil)
	checks.SetDataDir(t.TempDir())
	checks.SetEvidenceStore(inspector.NewJSONLStore(inspector.DefaultEvidenceDir))
	checks.SetWorkflow(verificationPhase(true))
	rows := progresstest.New(t, sess.ID)
	seeded := progresstest.SeedRows(t, rows, sess.ID, progress.RowSpec{Label: "Verify"})
	snap := progresstest.UpdateRows(t, rows, sess.ID, progress.UpdateRowSpec{
		ID:    seeded.Rows[0].ID,
		State: progresstest.State(progress.ProgressStateDone),
	})
	stateSvc := workeroutcomes.NewState(workeroutcomes.StatePorts{
		SessionStore: sessions, TranscriptStore: sessions, Progress: rows, Verification: checks,
	})

	// Record one check, then make source identification return empty revision/digest.
	checks.SetRevisionSource(func(context.Context, string) (string, string) { return "", "" })
	checks.RecordSourceRunTerminal(ctx, sess, sess.ID, verification.ProducerVerify, tools.SourceRunCapture{
		CheckID: "check-unidentified", Command: "make check", Cwd: ".", IsCheck: true, Verdict: api.SourceVerdictPassed,
		SourceRevision: "revision", SourceRootDigest: "digest",
	}, time.Now().UTC())

	required, passed, repair, unverified := checks.WorkflowGateState(ctx, sess, nil)
	if !required || passed || repair || unverified {
		t.Fatalf("unidentified source WorkflowGateState = required=%t passed=%t repair=%t unverified=%t", required, passed, repair, unverified)
	}
	reading := stateSvc.ForSession(ctx, sess)
	if reading.BatchReadyForSynthesis {
		t.Fatalf("BatchReadyForSynthesis opened on unidentified source: %+v", reading)
	}
	if workeroutcomes.BatchReadyForSynthesis(reading, workeroutcomes.ParentReading{Known: true}, snap, required, passed || unverified) {
		t.Fatalf("direct BatchReadyForSynthesis opened on unidentified source")
	}

	// Control: genuinely exhausted attempts against an identified source allow synthesis to proceed.
	checks.SetRevisionSource(func(context.Context, string) (string, string) { return "revision", "digest" })
	for i := range verification.MaxAttemptsPerRun {
		checks.RecordSourceRunTerminal(ctx, sess, sess.ID, verification.ProducerVerify, tools.SourceRunCapture{
			CheckID: "check-fail-" + string(rune('a'+i)), Command: "make check", Cwd: ".", IsCheck: true, Verdict: api.SourceVerdictFailed,
			SourceRevision: "revision", SourceRootDigest: "digest",
		}, time.Now().UTC())
	}
	required, passed, repair, unverified = checks.WorkflowGateState(ctx, sess, nil)
	if !required || passed || repair || !unverified {
		t.Fatalf("exhausted control WorkflowGateState = required=%t passed=%t repair=%t unverified=%t", required, passed, repair, unverified)
	}
	reading = stateSvc.ForSession(ctx, sess)
	if !reading.BatchReadyForSynthesis {
		t.Fatalf("BatchReadyForSynthesis stayed closed after genuinely exhausted attempts: %+v", reading)
	}
	if !workeroutcomes.BatchReadyForSynthesis(reading, workeroutcomes.ParentReading{Known: true}, snap, required, passed || unverified) {
		t.Fatalf("direct BatchReadyForSynthesis stayed closed after genuinely exhausted attempts")
	}
}
