package hostcontracts

import (
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/catalogview"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// An editor action reads only the checkout the person selected. A checkout of
// another project, a folder the checkout does not hold and a file outside the
// folder are refused before a prompt is admitted, never answered from the
// project's own files.
func TestEditorActionReadsOnlyTheSelectedCheckout(t *testing.T) {
	srv, host, projectID := contractfixture.NewWorktreeTestServer(t)
	moduleRoot := configlayout.FindModuleRoot()
	host.SetEffectiveCatalogDeps(moduleRoot, extpackstest.StockCatalog(t), nil)
	host.Catalog.SetCatalogViewCache(catalogview.NewCache(moduleRoot, slog.New(slog.DiscardHandler)))

	chat := contractfixture.CreateSessionForProject(t, srv, projectID)
	linkedChat, _, linked := contractfixture.CreateBoundSession(t, srv, projectID)
	linkedRoot := contractfixture.GetSourceWorkspaceView(t, srv, projectID, linkedChat.ID).Roots[0]
	const file = "README.md"
	testutil.FailErr(t, "edit the linked file", os.WriteFile(filepath.Join(linkedRoot.Path, file), []byte("linked text\n"), 0o600))

	registry := srv.Sources.Workspace.ProjectRegistry
	change, err := registry.AttachRoot(t.Context(), projectID, project.AttachRootParams{
		Path: contractfixture.InitCommittedRepoDir(t), Label: "second",
	})
	testutil.FailErr(t, "attach a second repository", err)
	secondRootID := change.Added.ID
	other := contractfixture.CreateProjectForTest(t, srv, contractfixture.InitCommittedRepoDir(t))
	_, _, foreign := contractfixture.CreateBoundSession(t, srv, other.ID)
	if secondRootID == "" || linked.WorktreeID == "" || foreign.WorktreeID == "" || linked.Branch == "" {
		t.Fatalf("incomplete fixture: second root %q linked %+v foreign %+v", secondRootID, linked, foreign)
	}

	target := "/v1/sessions/" + chat.ID + "/commands/" + url.PathEscape("painted-wolf/platform:editor-verb-summarize") + "/invoke"
	inLinked := "?worktree_id=" + linked.WorktreeID
	for _, tc := range []struct {
		name, query, rootID, path string
		refusal                   wire.ApiErrorCode
	}{
		{name: "linked checkout", query: inLinked, rootID: linkedRoot.ID, path: file},
		{
			name: "checkout of another project", query: "?worktree_id=" + foreign.WorktreeID,
			rootID: linkedRoot.ID, path: file, refusal: wire.ApiErrorCodeWorktreeNotFound,
		},
		{
			name: "folder of another repository", query: inLinked,
			rootID: secondRootID, path: file, refusal: wire.ApiErrorCodeContributionNotAuthorized,
		},
		{
			name: "folder of another project", query: inLinked,
			rootID: other.Roots[0].ID, path: file, refusal: wire.ApiErrorCodeContributionNotAuthorized,
		},
		{
			name: "file outside the folder", query: inLinked,
			rootID: linkedRoot.ID, path: "../" + file, refusal: wire.ApiErrorCodeContributionNotAuthorized,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			frame, err := srv.Admin.Extensions.Contributions.CaptureContributionFrame(t.Context(), projectID, change.After.Roots[0].Path)
			testutil.FailErr(t, "capture contributions", err)
			req := wire.CommandInvokeRequest{
				OperationID: uuid.NewString(), FrameRevision: frame.Revision,
				Context: &wire.CommandInvokeContext{RootID: tc.rootID, Path: tc.path, StartLine: 1, EndLine: 1},
			}
			rec := contractfixture.SendWorktreeJSON(t, srv, http.MethodPost, target+tc.query, req)
			contractfixture.DrainBackground(t, srv)
			row, readErr := host.Submissions.GetPromptSubmission(t.Context(), req.OperationID)
			if tc.refusal != "" {
				refused := contractfixture.DecodeErr(t, rec)
				if rec.Code != tc.refusal.HTTPStatus() || refused.Code != tc.refusal {
					t.Fatalf("answered %d %s, want %s", rec.Code, rec.Body.String(), tc.refusal)
				}
				if !errors.Is(readErr, store.ErrPromptSubmissionNotFound) {
					t.Fatalf("refused action left a prompt behind: %+v (%v)", row, readErr)
				}
				return
			}
			if rec.Code != http.StatusAccepted {
				t.Fatalf("answered %d %s, want accepted", rec.Code, rec.Body.String())
			}
			testutil.FailErr(t, "read the admitted prompt", readErr)
			if !strings.Contains(row.InputJSON, "linked text") || !strings.Contains(row.InputJSON, linked.Branch) {
				t.Fatalf("prompt lacks the linked line or its branch: %s", row.InputJSON)
			}
		})
	}
}
