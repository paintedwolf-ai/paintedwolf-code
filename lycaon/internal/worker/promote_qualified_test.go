package worker

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCheckpointDistinguishesLiteralAndQualifiedPaths(t *testing.T) {
	for _, action := range []api.WorkerPromoteResolutionAction{api.WorkerPromoteResolutionActionKeepTheirs, api.WorkerPromoteResolutionActionDrop} {
		t.Run(string(action), func(t *testing.T) {
			ctx := t.Context()
			const literal, qualified = "./@library/file.txt", "@library/file.txt"
			f := overlayNewSQLFixture(t, map[string][]byte{qualified: []byte("base\n")})
			library := t.TempDir()
			primaryFile, libraryFile := filepath.Join(f.primary, qualified), filepath.Join(library, "file.txt")
			testutil.FailErr(t, "seed library", os.WriteFile(libraryFile, []byte("base\n"), 0644))
			id, err := f.svcs.Queue.Enqueue(ctx, api.WorkerTask{ID: "literal", ParentSessionID: f.parent, ProjectID: testdbseed.DefaultProjectID, WorkspacePath: f.primary, AgentType: "implementer", Prompt: "edit", Brief: "edit", Scope: &api.TaskScope{Mode: api.TaskScopeModeWrite}})
			testutil.FailErr(t, "enqueue", err)
			branch := filepath.Join(f.dataDir, "worker-branches", id)
			testutil.FailErr(t, "make branch", os.MkdirAll(branch, 0755))
			baseline := testbaseline.Durable(t, "primary", f.sqlDB, id, f.primary)
			store := openRecoveryCheckpointStore(t)
			core, err := layeredfs.New(layeredfs.Config{ViewID: "view", BackingDir: t.TempDir(), Roots: []layeredfs.RootSpec{
				{ID: "primary", Label: "primary", TrunkPath: f.primary, IsPrimary: true}, {ID: "library", Label: "library", TrunkPath: library}}})
			testutil.FailErr(t, "open layered worker", err)
			defer func() { _ = core.ReleaseView() }()
			_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "primary", Rel: qualified}, []byte("worker\n"), 0644)
			testutil.FailErr(t, "edit literal", err)
			_, err = core.WriteFile(layeredfs.QualifiedPath{RootID: "library", Rel: "file.txt"}, []byte("library\n"), 0644)
			testutil.FailErr(t, "edit library", err)
			pub, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{Core: core, Store: store, WorkerID: id, TaskID: id, ProjectID: testdbseed.DefaultProjectID})
			testutil.FailErr(t, "make publisher", err)
			_, err = pub.Publish(ctx, checkpoint.PublishRequest{CheckpointID: "paired", Trigger: checkpoint.TriggerWorkerCompletion})
			testutil.FailErr(t, "publish", err)
			meta := workspace.JobMeta{Roots: []workspace.JobMetaRoot{{ID: "primary", Label: "primary", Path: f.primary, IsPrimary: true}, {ID: "library", Label: "library", Path: library}}, SnapshotComplete: true, LastPublishedCheckpointID: "paired", CheckpointStoreDir: store.RootDir()}
			testutil.FailErr(t, "record checkpoint", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(branch), meta))
			_, err = NewSQLStore(f.sqlDB).SetWorkerWorkspace(ctx, id, branch, baseline)
			testutil.FailErr(t, "bind worker", err)
			testutil.FailErr(t, "pending", f.svcs.Promotions.SetMergeStatus(ctx, id, api.WorkerMergeStatusPending))
			testutil.FailErr(t, "diverge primary", os.WriteFile(primaryFile, []byte("trunk\n"), 0644))
			for _, selection := range [][]string{{literal}, {qualified}, {literal, qualified}, {"./@library"}, {"@library"}, nil} {
				out, err := f.merge.PreviewForSession(ctx, f.parent, id, "summary", selection)
				testutil.FailErr(t, "preview", err)
				wantLiteral, wantLibrary := selection == nil || slices.Contains(selection, literal) || slices.Contains(selection, "./@library"), selection == nil || slices.Contains(selection, qualified) || slices.Contains(selection, "@library")
				if slices.Contains(out.Paths, literal) != wantLiteral || slices.Contains(out.Paths, qualified) != wantLibrary ||
					slices.Contains(out.CleanPaths, qualified) != wantLibrary || slices.Contains(out.CleanPaths, literal) ||
					(wantLiteral && (len(out.Conflicts) != 1 || out.Conflicts[0].Path != literal)) || (!wantLiteral && len(out.Conflicts) != 0) {
					t.Errorf("selection %q reported paths %q clean %q conflicts %+v", selection, out.Paths, out.CleanPaths, out.Conflicts)
				}
			}
			assertFile := func(file, want string) {
				got, err := os.ReadFile(file)
				testutil.FailErr(t, "read project", err)
				if string(got) != want {
					t.Fatalf("%s content %q, want %q", file, got, want)
				}
			}
			if _, err := f.merge.PromoteOverlay(ctx, f.parent, id, api.PromoteOverlayInput{}); err == nil {
				t.Fatal("accepted unresolved primary conflict")
			}
			assertFile(primaryFile, "trunk\n")
			assertFile(libraryFile, "base\n")
			out, err := f.merge.PromoteOverlay(ctx, f.parent, id, api.PromoteOverlayInput{Resolutions: []api.WorkerPromoteResolution{{Path: literal, Action: action}}})
			testutil.FailErr(t, "resolve literal", err)
			if out.Status != api.WorkerMergeStatusMerged {
				t.Fatalf("status %s", out.Status)
			}
			if action == api.WorkerPromoteResolutionActionDrop {
				assertFile(primaryFile, "trunk\n")
			} else {
				assertFile(primaryFile, "worker\n")
			}
			assertFile(libraryFile, "library\n")
		})
	}
}
