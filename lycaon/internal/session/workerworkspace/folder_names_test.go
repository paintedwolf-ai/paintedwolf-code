package workerworkspace_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/session/workerworkspace"
	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

type oneWorker struct{ task *api.WorkerTask }

func (w oneWorker) Get(id string) (*api.WorkerTask, bool) { return w.task, id == w.task.ID }
func (w oneWorker) ReadTask(_ context.Context, id string) (*api.WorkerTask, bool, error) {
	task, found := w.Get(id)
	return task, found, nil
}

// The folder variables that a prompt lists are those that the same reader's
// calls set, each naming a folder that is there. This holds for every workspace
// kind and after every change to the project's folders.
func TestListedFolderVariablesAreTheOnesSet(t *testing.T) {
	type world struct {
		registry *project.SQLRegistry
		id       string
		roots    []projectroot.RootRef
	}
	attach := func(t *testing.T, w world) {
		dir := filepath.Join(t.TempDir(), "later")
		testutil.FailErr(t, "create folder", os.Mkdir(dir, 0o700))
		_, err := w.registry.AttachRoot(t.Context(), w.id, project.AttachRootParams{Path: dir, Label: "later"})
		testutil.FailErr(t, "attach folder", err)
	}
	rename := func(t *testing.T, w world) {
		label := "renamed"
		_, err := w.registry.PatchRoot(t.Context(), w.id, w.roots[1].ID, project.PatchRootParams{Label: &label})
		testutil.FailErr(t, "rename folder", err)
	}
	detach := func(t *testing.T, w world) {
		_, err := w.registry.DetachRoot(t.Context(), w.id, w.roots[1].ID)
		testutil.FailErr(t, "detach folder", err)
	}
	changes := map[string][]func(*testing.T, world){
		"none": nil, "attached": {attach}, "renamed": {rename}, "detached": {detach},
		"attached and renamed": {attach, rename}, "attached and detached": {attach, detach},
	}
	for _, reader := range []string{"chat", "worker in the project", "worker with a branch"} {
		for name, change := range changes {
			t.Run(reader+"/"+name, func(t *testing.T) {
				registry := projecttest.NewRegistry(t)
				base := t.TempDir()
				var attached []project.AttachRootParams
				for _, label := range []string{"app", "draft"} {
					dir := filepath.Join(base, label)
					testutil.FailErr(t, "create folder", os.Mkdir(dir, 0o700))
					attached = append(attached, project.AttachRootParams{Path: dir, Label: label})
				}
				created, err := registry.Create(t.Context(), project.CreateParams{Roots: attached})
				testutil.FailErr(t, "create project", err)
				w := world{registry: registry, id: created.ID, roots: project.RootRefsFrom(created)}

				chats := scope.New(nil)
				chats.SetProjects(registry)
				workers := workerworkspace.New(nil, chats, func(string) (tools.BranchWorkspace, error) { return nil, nil })
				t.Cleanup(workers.Close)
				chats.SetFolders(workers.Folders)

				ctx := t.Context()
				sess := &api.Session{ID: "chat", ProjectID: w.id, WorkspaceRootID: w.roots[0].ID}
				if reader != "chat" {
					sess.ID, sess.ParentSessionID = "child", "chat"
					task := &api.WorkerTask{ID: "job", ChildSessionID: "child", ParentSessionID: "chat", WorkspaceKind: api.WorkerWorkspaceKindProject}
					if reader == "worker with a branch" {
						branch := filepath.Join(t.TempDir(), "branch")
						for _, root := range w.roots {
							dir, err := projectroot.BranchDirForID(root.ID)
							testutil.FailErr(t, "branch folder", err)
							testutil.FailErr(t, "create branch folder", os.MkdirAll(filepath.Join(branch, dir), 0o700))
						}
						testbaseline.RecordRoots(t, branch, w.roots)
						task.WorkspaceKind, task.WorkspaceRoot = api.WorkerWorkspaceKindOwnFolder, branch
						task.Scope = &api.TaskScope{Mode: api.TaskScopeModeWrite}
					}
					workers.SetTasks(oneWorker{task: task})
					ctx = workercontext.WithJob(ctx, task.ID)
				}
				for _, apply := range change {
					apply(t, w)
				}

				rows, _, _, _, err := chats.PromptRootRows(ctx, sess)
				testutil.FailErr(t, "list folders", err)
				roots, err := chats.Roots(ctx, sess)
				testutil.FailErr(t, "project folders", err)
				call, err := workers.Enrich(ctx, sess, tools.ToolContext{Source: tools.InvocationSource{Roots: roots, ActiveRootID: sess.WorkspaceRootID}})
				testutil.FailErr(t, "bind call", err)
				set := projectpaths.FolderVariables(call)
				if len(rows) == 0 || len(rows) != len(set) {
					t.Fatalf("listed %v, set %v", rows, set)
				}
				for _, row := range rows {
					variable, _ := row["variable"].(string)
					if info, err := os.Stat(set[variable]); err != nil || !info.IsDir() {
						t.Fatalf("listed $%s is set to %q: %v", variable, set[variable], err)
					}
				}
			})
		}
	}
}
