//go:build darwin || linux

package toolhost

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/progress"
	"github.com/lycaon/lycaon/internal/projectroot"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbseed"
	gittestsetup "github.com/lycaon/lycaon/internal/testsetup/git"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// A worker in one folder of the project and its chat in another hold the same
// files under other names, also when both work in a linked checkout. What the
// worker writes is external for the chat where it was written, and what the chat
// recorded is found by the worker where it is.
func TestAWorkerAndItsChatNameTheSameFileInEveryFolder(t *testing.T) {
	for _, linked := range []bool{false, true} {
		name := map[bool]string{false: "project", true: "linked checkout"}[linked]
		t.Run(name, func(t *testing.T) {
			gittestsetup.Enable()
			f := newComposedProgramFixture(t)
			base, err := filepath.EvalSymlinks(f.Dir)
			testutil.FailErr(t, "resolve the project", err)
			repo := filepath.Join(base, "repo")
			var refs []projectroot.RootRef
			for _, folder := range []string{"app", "vendor"} {
				dir := filepath.Join(repo, folder)
				testutil.FailErr(t, "create folder", os.MkdirAll(dir, 0o700))
				for _, file := range []string{"page.txt", "notes.txt"} {
					testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(dir, file), []byte("words of "+folder+"\n"), 0o600))
				}
				id := testdbseed.InsertProjectRootWithID(t, f.Database, testdbseed.DefaultProjectID, folder, dir)
				refs = append(refs, projectroot.RootRef{ID: id, Label: folder, Path: dir, IsPrimary: folder == "app"})
			}
			gittest.Init(t, repo)
			gittest.Run(t, repo, "config", "user.name", "Test")
			gittest.Run(t, repo, "config", "user.email", "test@example.com")
			gittest.Run(t, repo, "add", ".")
			gittest.Run(t, repo, "commit", "-q", "-m", "start")
			if linked {
				tree := filepath.Join(base, "linked")
				gittest.Run(t, repo, "worktree", "add", "-q", "-b", "linked", tree)
				refs = project.SubstituteWorktreeRoots(refs, project.Binding{Toplevel: repo, WorktreePath: tree})
				if len(refs) != 2 || refs[1].Path != filepath.Join(tree, "vendor") {
					t.Fatalf("folders in the linked checkout = %+v", refs)
				}
			}
			vendor := refs[1].Path

			sessions := sessionstore.NewSQL(f.Database)
			chat, err := sessions.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "create chat", err)
			worker, err := sessions.Sessions.CreateChild(t.Context(), chat, api.SpawnChildRequest{AgentType: "implementer"})
			testutil.FailErr(t, "create worker", err)
			_, err = f.Database.ExecContext(t.Context(), `UPDATE sessions SET workspace_root_id = 'vendor' WHERE id = ?`, worker.ID)
			testutil.FailErr(t, "move the worker to its folder", err)
			for session, file := range map[string]evidence.OriginFile{worker.ID: evidence.FileInRoot("vendor", "page.txt"), chat.ID: evidence.FileInRoot("app", "notes.txt")} {
				_, err := sessions.Evidence.CommitProgramHTTPProvenance(t.Context(), evidence.ProgramProvenanceTarget{SessionID: session}, evidence.ProgramHTTPProvenance{
					Origins: []evidence.FileOrigin{{File: file, External: true, URLs: []string{pageURL}}},
				})
				testutil.FailErr(t, "record a download", err)
			}

			f.Session = worker.ID
			testdbseed.InsertWorkflowRun(t, f.Database, "worker-run", worker.ID, testdbseed.DefaultProjectID)
			testutil.FailErr(t, "give the worker its progress", f.ReplaceProgress(progress.RowSpec{Label: "Save the pages", State: progress.ProgressStatePending}))
			f.Configure = func(tc *tools.ToolContext) {
				tc.Source.Roots, tc.Source.ActiveRootID = refs, "vendor"
				tc.Identity.ParentSessionID, tc.Identity.RootSessionID = chat.ID, chat.ID
			}
			runOriginCommand(t, f, `cp page.txt fetched.txt; cp notes.txt own.txt; cp ../app/notes.txt chats.txt`, false)
			for _, file := range []string{"fetched.txt", "own.txt", "chats.txt"} {
				_, err := os.Stat(filepath.Join(vendor, file))
				testutil.FailErr(t, "find what the worker wrote", err)
			}

			held, err := sessions.Evidence.ExternalCustody(t.Context(), chat.ID, "")
			testutil.FailErr(t, "read the chat's record", err)
			for _, file := range []string{"fetched.txt", "chats.txt", "own.txt"} {
				for _, folder := range []string{"app", "vendor"} {
					want := folder == "vendor" && file != "own.txt"
					if got := held.Of(evidence.FileInRoot(folder, file), nil).Held; got != want {
						t.Errorf("the chat finds %s in %s external: %v, want %v", file, folder, got, want)
					}
				}
			}
		})
	}
}
