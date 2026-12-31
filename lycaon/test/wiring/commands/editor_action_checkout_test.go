package commands

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestEditorActionCheckout(t *testing.T) {
	ctx := t.Context()
	dir := gitrepo.CanonicalDir(t.TempDir())
	const path = "notes.txt"
	testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(dir, path), []byte("main-disk\n"), 0o600))
	gittest.InitCommit(t, dir, "seed")
	h := wiring.BuildForTest(t)
	p, err := h.Server.Sources.Workspace.ProjectRegistry.Create(ctx, project.CreateParams{
		Roots: []project.AttachRootParams{{Path: dir, Label: "repo"}},
	})
	testutil.FailErr(t, "create project", err)
	base := "/v1/projects/" + p.ID
	repos := doJSON[wire.GitReposView](t, h, http.MethodGet, base+"/git/repos", nil, http.StatusOK)
	if len(repos.Repos) != 1 {
		t.Fatalf("expected one repository, got %d", len(repos.Repos))
	}
	createChat := func() wire.Session {
		return doJSON[wire.Session](t, h, http.MethodPost, "/v1/sessions", wire.CreateSessionRequest{
			ProjectID: p.ID, Posture: wire.SessionPostureBuild,
		}, http.StatusAccepted)
	}
	mainChat, linkedChat := createChat(), createChat()
	testutil.FailErr(t, "prepare chats", h.Server.WaitForBackground(ctx))
	bind := doJSON[wire.GitWorktreeView](t, h, http.MethodPut, "/v1/sessions/"+linkedChat.ID+"/git-worktree",
		wire.GitWorktreeBindRequest{RepoID: repos.Repos[0].RepoID, Branch: "session/selection-" + uuid.NewString()[:8]}, http.StatusOK)
	binding, bound, err := h.Store.Sessions.GetWorktreeBinding(ctx, linkedChat.ID)
	testutil.FailErr(t, "load binding", err)
	if !bound || !bind.Bound || bind.WorktreeID == "" || bind.Branch == "" {
		t.Fatal("linked session has no named checkout")
	}
	testutil.FailErr(t, "seed linked file", os.WriteFile(filepath.Join(binding.WorktreePath, path), []byte("linked-disk\n"), 0o600))

	const mainQ = "?checkout_target=project"
	linkedQ := "?worktree_id=" + bind.WorktreeID
	open := func(query string) wire.EditorDocument {
		return doJSON[wire.EditorDocument](t, h, http.MethodPost, base+"/editor-documents"+query, wire.OpenEditorDocumentRequest{
			ClientID: "window", RootID: p.Roots[0].ID, Path: path,
		}, http.StatusCreated)
	}
	change := func(doc wire.EditorDocument, line string) wire.EditorDocument {
		return doJSON[wire.EditorDocument](t, h, http.MethodPut, base+"/editor-documents/"+doc.ID, wire.ReplaceEditorDocumentRequest{
			ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: doc.Revision,
			Content: line + "\nunselected-line\n", EOL: "lf",
		}, http.StatusOK)
	}
	main := change(open(mainQ), "main-draft")
	linked := change(open(linkedQ), "linked-draft")
	if main.ID == linked.ID || main.BranchID == linked.BranchID || main.Revision != linked.Revision || linked.Revision <= 0 {
		t.Fatal("need independent drafts at the same revision")
	}

	const edit = "editor-run-inline-edit"
	const inspect = "editor-verb-summarize"
	const denied = wire.ApiErrorCodeContributionNotAuthorized
	check := func(name string, chat wire.Session, command, query string, revision int64, wantLine string, rejection wire.ApiErrorCode) {
		t.Run(name, func(t *testing.T) {
			frame, err := h.Server.Admin.Extensions.Contributions.CaptureContributionFrame(ctx, p.ID, dir)
			testutil.FailErr(t, "capture command frame", err)
			req := wire.CommandInvokeRequest{
				OperationID: uuid.NewString(), FrameRevision: frame.Revision,
				Context: &wire.CommandInvokeContext{
					RootID: p.Roots[0].ID, Path: path, StartLine: 1, EndLine: 1, DocumentRevision: int(revision),
				},
			}
			if command == edit {
				req.Context.Instruction = "Replace the selected line."
			}
			target := "/v1/sessions/" + chat.ID + "/commands/" + url.PathEscape("painted-wolf/platform:"+command) + "/invoke"
			res := doRaw(t, h, http.MethodPost, target+query, req)
			testutil.FailErr(t, "finish invocation", h.Server.WaitForBackground(ctx))
			row, readErr := h.Store.Submissions.GetPromptSubmission(ctx, req.OperationID)
			if rejection != "" {
				if !errors.Is(readErr, store.ErrPromptSubmissionNotFound) {
					t.Errorf("rejected action must leave no submission, lookup error = %v", readErr)
				}
				status := http.StatusForbidden
				if rejection == wire.ApiErrorCodeWorktreeUnavailable {
					status = http.StatusConflict
				}
				var failure wire.ErrorResponse
				testutil.FailErr(t, "decode refusal", json.Unmarshal(res.Body.Bytes(), &failure))
				if res.Code != status || failure.Code != rejection {
					t.Errorf("got %d %q, want %d %q", res.Code, failure.Code, status, rejection)
				}
				return
			}
			if res.Code != http.StatusAccepted {
				t.Fatalf("invoke status = %d, want 202", res.Code)
			}
			testutil.FailErr(t, "read admitted prompt", readErr)
			var prompt promptinput.Input
			testutil.FailErr(t, "decode admitted prompt", prompt.ReadJournal(row.InputJSON))
			found := false
			for _, part := range prompt.ContentParts {
				if part.Origin == wire.MessageOriginRetrieval && strings.Contains(part.Content, wantLine) {
					found = true
				}
			}
			if !found || row.SessionID != chat.ID {
				t.Errorf("missing selection %q in invoking chat", wantLine)
			}
			for _, marker := range []string{"main-disk", "linked-disk", "main-draft", "linked-draft", "unselected-line"} {
				if marker != wantLine && strings.Contains(prompt.Text, marker) {
					t.Errorf("prompt included unexpected source %q", marker)
				}
			}
			if command == inspect {
				if !strings.Contains(prompt.Text, bind.Branch) {
					t.Error("cross-checkout inspection omitted the selected branch")
				}
				// Both documents have this revision. Only the checkout distinguishes these requests.
				replay := doJSON[wire.CommandInvokeResponse](t, h, http.MethodPost, target+query, req, http.StatusAccepted)
				if replay.MessageID != row.ID {
					t.Error("exact replay did not return the admitted message")
				}
				conflict := doJSON[wire.ErrorResponse](t, h, http.MethodPost, target+mainQ, req, http.StatusConflict)
				if conflict.Code != wire.ApiErrorCodeIdempotencyConflict {
					t.Errorf("changed checkout replay error = %q", conflict.Code)
				}
			}
		})
	}
	check("main default", mainChat, edit, "", main.Revision, "main-draft", "")
	check("linked default", linkedChat, edit, "", linked.Revision, "linked-draft", "")
	check("inspect linked from main", mainChat, inspect, linkedQ, linked.Revision, "linked-draft", "")
	check("cannot edit linked from main", mainChat, edit, linkedQ, linked.Revision, "", denied)
	check("cannot edit main from linked", linkedChat, edit, mainQ, main.Revision, "", denied)

	// Main still has the revision the linked client saw before its draft advanced.
	linked = change(linked, "new-linked-selection")
	if linked.Revision <= main.Revision {
		t.Fatal("linked draft did not advance independently")
	}
	check("stale linked selection matches main revision", linkedChat, edit, linkedQ, main.Revision, "", denied)
	check("current linked selection", linkedChat, edit, linkedQ, linked.Revision, "new-linked-selection", "")
	check("current main selection", mainChat, edit, mainQ, main.Revision, "main-draft", "")

	main = change(main, "fresh-main-selection")
	if main.Revision != linked.Revision {
		t.Fatal("need matching revisions to detect fallback to main")
	}
	testutil.FailErr(t, "detach fixture directory", os.Rename(binding.WorktreePath, binding.WorktreePath+"-offline"))
	check("missing checkout cannot fall back", mainChat, inspect, linkedQ, linked.Revision, "", wire.ApiErrorCodeWorktreeUnavailable)
}
