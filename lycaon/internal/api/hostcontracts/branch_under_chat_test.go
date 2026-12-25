package hostcontracts

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	hostapi "github.com/lycaon/lycaon/internal/api"
	contractfixture "github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/project/worktrees"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// The worktree of a chat keeps its branch, whichever project, repository or
// checkout record a request names it by, and also when it cannot be read
// whether a chat works there.
func TestTheBranchUnderAChatStays(t *testing.T) {
	srv, _, projectID := contractfixture.NewWorktreeTestServer(t)
	_, repoID, view := contractfixture.CreateBoundSession(t, srv, projectID)
	folder := gitrepo.CanonicalDir(view.Path)
	attached, err := projecttest.CreateWithRoot(t.Context(), srv.Sources.Workspace.ProjectRegistry, folder)
	testutil.FailErr(t, "attach the worktree as a project", err)
	branch := strings.TrimSpace(gittest.Run(t, folder, "branch", "--show-current"))
	gittest.Run(t, folder, "branch", "existing")

	targets := map[string]string{
		"by its checkout record":           fmt.Sprintf("/v1/projects/%s/git/repos/%s/checkout?worktree_id=%s", projectID, repoID, view.WorktreeID),
		"as the folder of another project": fmt.Sprintf("/v1/projects/%s/git/repos/%s/checkout", attached.ID, git.DeriveRepoID(folder)),
	}
	unread := map[string]string{
		"every read works":             "",
		"the chats cannot be read":     "session_worktrees",
		"the checkouts cannot be read": "source_worktrees",
	}
	inventory := srv.Admin.Git.Worktrees
	t.Cleanup(func() { srv.Admin.Git.Worktrees = inventory })
	for target, url := range targets {
		for state, query := range unread {
			t.Run(target+", "+state, func(t *testing.T) {
				gittest.Run(t, folder, "checkout", branch)
				srv.Admin.Git.Worktrees = inventory
				if query != "" {
					srv.Admin.Git.Worktrees = unreadableWorktrees(srv, query)
				}
				for _, request := range []wire.GitCheckoutRequest{{Branch: "existing"}, {Branch: strings.ReplaceAll(t.Name(), " ", "-"), Create: true}} {
					w := contractfixture.PostWorktreeJSON(t, srv, url, request)
					now := strings.TrimSpace(gittest.Run(t, folder, "branch", "--show-current"))
					if w.Code == http.StatusOK || now != branch {
						t.Errorf("%+v = %d, the chat's folder is on %q, want %q", request, w.Code, now, branch)
					}
				}
			})
		}
	}
}

func unreadableWorktrees(srv *hostapi.Server, query string) *worktrees.Inventory {
	return worktrees.New(unavailableWorktreeLookup{Handle: srv.Admin.Git.Database, query: query}, worktrees.Options{Git: srv.Admin.Git.ConcreteManager()})
}

// What cannot be read refuses only for as long as it cannot be read, and a
// folder no chat works in switches.
func TestAFolderWithoutAChatSwitches(t *testing.T) {
	srv, _, projectID := contractfixture.NewWorktreeTestServer(t)
	_, repoID, _ := contractfixture.CreateBoundSession(t, srv, projectID)
	url := fmt.Sprintf("/v1/projects/%s/git/repos/%s/checkout", projectID, repoID)
	request := wire.GitCheckoutRequest{Branch: "elsewhere", Create: true}

	inventory := srv.Admin.Git.Worktrees
	t.Cleanup(func() { srv.Admin.Git.Worktrees = inventory })
	srv.Admin.Git.Worktrees = unreadableWorktrees(srv, "session_worktrees")
	refused := contractfixture.PostWorktreeJSON(t, srv, url, request)
	if refused.Code == http.StatusOK {
		t.Fatalf("switched without knowing who works there: %s", refused.Body.String())
	}
	srv.Admin.Git.Worktrees = inventory
	if w := contractfixture.PostWorktreeJSON(t, srv, url, request); w.Code != http.StatusOK {
		t.Fatalf("switch = %d %s", w.Code, w.Body.String())
	}
}
