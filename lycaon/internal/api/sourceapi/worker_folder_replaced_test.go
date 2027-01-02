package sourceapi

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/branchgen"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/sourcetree"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/worker/workertest"
	"github.com/lycaon/lycaon/internal/workeridentity"
	"github.com/lycaon/lycaon/internal/workerworkspace"
	"github.com/lycaon/lycaon/internal/workspace"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// Every way to show a chat's workers again mounts an open folder that was
// replaced, with the view still answering.
func TestOpenWorkerFolderSurvivesItsReplacement(t *testing.T) {
	for name, showAgain := range map[string]func(context.Context, *Trees, *sourceView, string) error{
		"workers refreshed": func(ctx context.Context, trees *Trees, view *sourceView, _ string) error {
			trees.refreshTreeWorkers(ctx, view)
			return nil
		},
		"chat selected": func(ctx context.Context, trees *Trees, view *sourceView, chatID string) error {
			return trees.selectTreeChat(ctx, view, chatID, nil)
		},
	} {
		t.Run(name, func(t *testing.T) {
			sessions := storetest.New(t)
			database := sessions.DB()
			services := worker.NewSQLServices(database, 1)
			queue := services.Queue
			server := newSourceHandlerFixture(t, func(d *Deps) { d.SessionStore, d.Tasks, d.Branches = sessions, services.Tasks, queue.Branches })
			p := sourceViewFixtureProject(t, server)
			chat, err := sessions.Sessions.Create(t.Context(), wire.CreateSessionRequest{ProjectID: p.ID, Posture: wire.SessionPostureBuild}, p.ID)
			testutil.FailErr(t, "create chat", err)
			scope := pagedview.Scope{Person: chat.OwnerPersonID, Project: p.ID}

			root := p.Roots[0]
			branch := workertest.NewBranch(t, database)
			testutil.FailErr(t, "describe branch", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(branch), workspace.JobMeta{
				Roots:            []workspace.JobMetaRoot{{ID: root.ID, Label: root.Label, Path: root.Path, IsPrimary: true}},
				SnapshotComplete: true,
			}))
			testutil.FailErr(t, "write first file", os.WriteFile(filepath.Join(branch, "first.txt"), []byte("first\n"), 0o600))
			jobID, err := queue.EnqueueWithProjectID(t.Context(), p.ID, wire.WorkerTask{
				AgentType: "implementer", Prompt: "write", Brief: "write", ProjectID: p.ID, ParentSessionID: chat.ID, WorkspacePath: root.Path,
				Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
			})
			testutil.FailErr(t, "enqueue worker", err)
			workertest.BindBranch(t, database, jobID, branch)

			incarnations := branchgen.New()
			server.Workspace.WorkerWorkspaces = workerworkspace.New(workerworkspace.Dependencies{
				Database: database, Sessions: sessions.Sessions, Tasks: services.Tasks, Branches: queue.Branches,
				Projects: server.Workspace.ProjectRegistry, Incarnations: incarnations,
			})
			workers, err := server.Trees.chatWorkerWorkspaces(t.Context(), scope, chat.ID, true)
			testutil.FailErr(t, "read workers", err)
			view := server.Trees.newTreeView(scope, p, wire.SourceTreeViewCreate{
				Kind: "tree", ClientID: "window:replaced", WorkspaceID: p.WorkspaceID(),
				Intent: wire.SourceTreeIntent{ChatID: chat.ID, IncludeWorkers: true},
			}, chatLocationProjection{}, workers)
			deadlocked := false
			t.Cleanup(func() {
				if deadlocked {
					view.cancel()
					return
				}
				view.close()
			})

			key := workeridentity.WorkspaceKey(p.ID, "", jobID)
			lists := func(path string) func() bool {
				return func() bool {
					frame, err := captureTreeFrame(t.Context(), view)
					if err != nil {
						return false
					}
					for _, row := range frame.Rows {
						if row.Address == (sourcetree.Address{WorkspaceKey: key, Root: root.ID, Path: path}) {
							return true
						}
					}
					return false
				}
			}
			testutil.FailErr(t, "open worker folder", view.navigation.tree.Toggle(t.Context(), nil, sourcetree.Address{WorkspaceKey: key, Root: key, Path: "."}, false))
			testutil.WaitFor(t, "first file listed", lists("first.txt"))

			testutil.FailErr(t, "write second file", os.WriteFile(filepath.Join(branch, "second.txt"), []byte("second\n"), 0o600))
			replaced := incarnations.Advance(branch)

			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
			defer cancel()
			shown := make(chan error, 1)
			go func() { shown <- showAgain(ctx, server.Trees, view, chat.ID) }()
			select {
			case err := <-shown:
				testutil.FailErr(t, "show workers again", err)
			case <-ctx.Done():
				deadlocked = true
				t.Fatal("the view waits for itself while it mounts the replaced folder")
			}

			snapshot, err := view.snapshot(t.Context())
			testutil.FailErr(t, "read view", err)
			if got := snapshot.Tree.WorkerWorkspaces; len(got) != 1 || got[0].Incarnation != replaced {
				t.Fatalf("workers after replacement = %+v, want incarnation %s", got, replaced)
			}
			testutil.WaitFor(t, "replaced folder listed", lists("second.txt"))
		})
	}
}

func captureTreeFrame(ctx context.Context, view *sourceView) (sourcetree.Frame, error) {
	presentation, err := view.navigation.tree.Capture(ctx)
	if err != nil {
		return sourcetree.Frame{}, err
	}
	defer presentation.Close()
	return presentation.Frame(ctx, sourcetree.FrameRequest{Limit: 50})
}
