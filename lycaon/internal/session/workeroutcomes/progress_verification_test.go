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
