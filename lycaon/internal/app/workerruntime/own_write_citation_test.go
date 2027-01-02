package workerruntime

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

// A worker's report cites the file as it is in the worker's own copy.
func TestAWorkerCitesTheLinesItWroteInItsCopy(t *testing.T) {
	runtime, invocation := reportingWorker(t, "worker-own-write.db")
	task, ok := runtime.Tasks.Lookup(t.Context(), invocation.Identity.WorkerJobID)
	if !ok {
		t.Fatal("worker job is missing")
	}
	runtime.deps.Sessions.Manager.Workspace.SetProjects(project.NewSQLRegistry(runtime.deps.Storage.Database))
	roots, err := runtime.deps.Sessions.Manager.Workspace.ProjectRoots(t.Context(), task.ProjectID)
	testutil.FailErr(t, "project roots", err)
	root := roots[0]
	task.WorkspaceRoot = filepath.Join(t.TempDir(), "copy")
	testutil.FailErr(t, "make the copy", os.Mkdir(task.WorkspaceRoot, 0o755))
	label := root.Label
	if label == "" {
		label = "project"
	}
	testutil.FailErr(t, "record the copy", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(task.WorkspaceRoot), workspace.JobMeta{
		Roots: []workspace.JobMetaRoot{{ID: root.ID, Path: root.Path, Label: label, IsPrimary: true}},
	}))
	text := []byte("one\ntwo\n")
	testutil.FailErr(t, "write in the copy", os.WriteFile(filepath.Join(task.WorkspaceRoot, "new.txt"), text, 0o644))
	branch, err := sourcebranch.ForWorker(task.ID)
	testutil.FailErr(t, "name the branch", err)
	testutil.FailErr(t, "record the write", sourceledger.New(runtime.deps.Storage.Database, t.TempDir(), sourceledger.Timing{}).Record(t.Context(), sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: root.ID, Path: "new.txt", EntryKind: sourceledger.EntryKindFile},
		ProjectID:      task.ProjectID, BranchID: branch, SessionID: task.ChildSessionID, JobID: task.ID,
		Origin: api.SourceChangeOriginAgent, Op: api.SourceChangeOpCreate, After: text, AfterSize: int64(len(text)),
	}))

	input, err := runtime.workerReportInput(t.Context(), task, invocation, workercompletion.WorkerCompletionReport{})
	testutil.FailErr(t, "assemble the report", err)
	ledger, err := input.Ledger.LoadLedger(t.Context(), task.ChildSessionID)
	testutil.FailErr(t, "load the round's evidence", err)
	at := evidence.CitationRoots{Roots: input.ProjectRoots, ActiveRootID: input.ActiveRootID, ProjectDir: input.ProjectDir, Checkout: input.Checkout}
	if got := guidance.FindingCitation(at, ledger, "new.txt", 2, ""); got == "" {
		t.Error("the worker cannot cite a line it wrote")
	}
	testutil.FailErr(t, "change the copy", os.WriteFile(filepath.Join(task.WorkspaceRoot, "new.txt"), []byte("one\nother\n"), 0o644))
	if got := guidance.FindingCitation(at, ledger, "new.txt", 2, ""); got != "" {
		t.Errorf("a changed file was cited as %s", got)
	}
}
