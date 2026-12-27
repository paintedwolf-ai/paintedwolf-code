package app

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/editordoc/editordoctest"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
)

func TestPresenceDraftUsesPublishedContents(t *testing.T) {
	f := newDraftFixture(t, map[string][]byte{"edit.txt": []byte("original\n")}, nil)
	task, ok, err := f.drafts.readTask(t.Context(), draftJobID)
	testutil.FailErr(t, "read published task", err)
	if !ok {
		t.Fatal("published task missing")
	}
	store, err := checkpoint.NewStore(filepath.Join(enginepaths.WorkerRecoveryRootUnder(task.WorkspaceStateRoot), "checkpoints"))
	testutil.FailErr(t, "open checkpoint store", err)
	core, err := layeredfs.New(layeredfs.Config{
		ViewID: "draft-view", BackingDir: t.TempDir(),
		Roots: []layeredfs.RootSpec{{ID: f.rootID, Label: "root", TrunkPath: f.primary, IsPrimary: true}},
	})
	testutil.FailErr(t, "open worker view", err)
	t.Cleanup(func() { testutil.FailErr(t, "release view", core.ReleaseView()) })
	_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: f.rootID, Rel: "edit.txt"}, []byte("original\nadded\n"), 0o600)
	testutil.FailErr(t, "change worker file", err)
	publisher, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{Core: core, Store: store, WorkerID: task.ID, TaskID: task.ID, ProjectID: f.projectID})
	testutil.FailErr(t, "create publisher", err)
	_, err = publisher.Publish(t.Context(), checkpoint.PublishRequest{CheckpointID: "draft-result", Trigger: checkpoint.TriggerWorkerCompletion})
	testutil.FailErr(t, "publish result", err)
	meta, err := workspace.ReadBranchMeta(task.WorkspaceStateRoot, f.branch)
	testutil.FailErr(t, "read branch roots", err)
	meta.LastPublishedCheckpointID, meta.CheckpointStoreDir = "draft-result", store.RootDir()
	testutil.FailErr(t, "record result", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(f.branch), meta))

	for _, later := range []string{"original\n", "other\n"} {
		writeFixtureFile(t, f.branch, "edit.txt", later)
		got := f.ready(t, draftJobID)["edit.txt"]
		if got.Insertions == nil || *got.Insertions != 1 || got.Deletions == nil || *got.Deletions != 0 || len(got.Spans) != 1 || got.Spans[0].StartLine != 2 {
			t.Errorf("folder %q gave draft %+v", later, got)
		}
	}
}

func TestPresenceDraftWithoutReadableEditorState(t *testing.T) {
	f := newDraftFixture(t, map[string][]byte{"edit.txt": []byte("old\n"), "same.txt": []byte("old\n")},
		map[string][]byte{"edit.txt": []byte("new\n"), "same.txt": []byte("new\n")})
	writeFixtureFile(t, f.primary, "same.txt", "new\n")
	for _, unavailable := range []string{"roots", "documents"} {
		t.Run(unavailable, func(t *testing.T) {
			db := testdbfixture.Open(t, "unavailable.db")
			ledger := sourceledger.New(db, t.TempDir(), sourceledger.Timing{})
			roots := f.projects
			if unavailable == "roots" {
				roots = project.NewSQLRegistry(db)
			}
			view := f
			view.drafts.documents = editordoc.New(editordoctest.NewStore(db), ledger, ledger.History, roots, documentcore.New)
			testutil.FailErr(t, "disconnect editor store", db.Close())
			files := view.ready(t, draftJobID)
			got, ok := files["edit.txt"]
			if !ok || len(files) != 1 || got.Insertions != nil || got.Deletions != nil || len(got.Spans) != 0 {
				t.Fatalf("unexpected draft detail with unreadable %s: %s", unavailable, describeDrafts(files))
			}
		})
	}
}
