package workerops_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workerlane"
	"github.com/lycaon/lycaon/internal/workerops"
	"github.com/lycaon/lycaon/internal/workerrecords"
	"github.com/lycaon/lycaon/internal/workerroster"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestRecordedLaneAfterRestart(t *testing.T) {
	f := newFixture(t)
	f.round(t, "survey", "complete", "")
	_, err := f.instruct(t, "implement", workerops.Instruction{
		Worker: "surveyor", Instructions: "implement", AgentType: "implementer",
	}, f.enqueue("first"))
	testutil.FailErr(t, "start write round", err)
	f.settle(t, "first", "complete", "cp-first")
	enqueued := len(f.enqueued)
	root := filepath.Join(t.TempDir(), "branch")
	testutil.FailErr(t, "create branch", os.Mkdir(root, 0o700))
	metaDir := enginepaths.MetaDirForBranchRoot(root)
	meta := workspace.JobMeta{
		Roots:            []workspace.JobMetaRoot{{ID: "app", Path: t.TempDir(), Label: "app", IsPrimary: true}},
		SnapshotComplete: true,
	}
	testutil.FailErr(t, "write branch record", workspace.WriteJobMeta(metaDir, meta))
	_, err = f.records.RecordPreparation(t.Context(), f.coord, op("prepared"), f.workerID, workerrecords.Preparation{
		BindingGeneration: 1, PreparationRef: root,
	})
	testutil.FailErr(t, "record preparation", err)

	path := filepath.Join(f.db.DataDir(), "ops.db")
	testutil.FailErr(t, "close store", f.db.Close())
	testutil.FailErr(t, "damage branch record", os.WriteFile(filepath.Join(metaDir, "state.json"), []byte("{"), 0o600))
	f.db = testdbfixture.OpenPath(t, path)
	f.records = workerrecords.New(f.db)
	f.svc.Reader = workerops.NewReader(f.records, f.jobs, f.dec, nil, nil)
	board := workerroster.Source{Reader: f.svc.Reader}
	rows, err := board.Board(t.Context(), "coord")
	testutil.FailErr(t, "board", err)
	if len(rows) != 1 || rows[0].State != api.WorkerStateRecovering || rows[0].Reason != api.WorkerStateReasonRecoveryRequired || rows[0].WorkspaceState != api.WorkerRosterWorkspaceStateRecovering {
		t.Errorf("board after damage = %+v, want recovery required", rows)
	}
	lanes := workerlane.New(workspace.NewManager(filepath.Dir(root), platform.NewSelector(platform.Config{}), workspace.Filesystem{}), f.records)
	facts, err := lanes.FactsFor(t.Context(), workerlane.NewM14State(f.jobs), nil, nil, f.coord, f.workerID, workerlane.Assignment{Write: true})
	if err == nil && workerlane.Select(facts).Hold != workerlane.HoldRecovery {
		t.Errorf("damaged lane was not held: %+v", facts)
	}
	if _, err := workspace.LoadBranchLayout(root); err == nil {
		t.Error("tool setup accepted the damaged branch")
	}
	_, err = f.instruct(t, "next", workerops.Instruction{Worker: "surveyor", Instructions: "continue"}, f.enqueue("next"))
	var refusal *toolrejection.ToolReject
	err = worker.ToolRejectFromError(t.Context(), "instructions.insert", "surveyor", "", err)
	if !errors.As(err, &refusal) || refusal.Code != policycode.InstructWorkerRecovering || len(f.enqueued) != enqueued {
		t.Fatalf("instruction after damage = %v, queued %v", err, f.enqueued)
	}
	if refusal.Data["worker_workspace_unreadable"] != true {
		t.Errorf("wrong recovery cause for damaged record: %+v", refusal.Data)
	}

	testutil.FailErr(t, "restore record", workspace.WriteJobMeta(metaDir, meta))
	rows, err = board.Board(t.Context(), "coord")
	testutil.FailErr(t, "board after restore", err)
	if len(rows) != 1 || rows[0].State == api.WorkerStateRecovering {
		t.Fatalf("board after restore = %+v", rows)
	}

	f.jobs["first"].MergeStatus = api.WorkerMergeStatusRebasing
	_, err = f.instruct(t, "during-landing", workerops.Instruction{Worker: "surveyor", Instructions: "continue"}, f.enqueue("next"))
	err = worker.ToolRejectFromError(t.Context(), "instructions.insert", "surveyor", "", err)
	if !errors.As(err, &refusal) || refusal.Code != policycode.InstructWorkerRecovering || refusal.Data["worker_workspace_unreadable"] != false || len(f.enqueued) != enqueued {
		t.Fatalf("instruction during landing = %v, queued %v", err, f.enqueued)
	}
	f.jobs["first"].MergeStatus = api.WorkerMergeStatusMerged
	_, err = f.instruct(t, "after-recovery", workerops.Instruction{Worker: "surveyor", Instructions: "continue"}, f.enqueue("next"))
	testutil.FailErr(t, "instruct after recovery", err)
	if len(f.enqueued) != enqueued+1 {
		t.Fatalf("jobs after recovery = %v", f.enqueued)
	}
}
