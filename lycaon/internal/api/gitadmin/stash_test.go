package gitadmin

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/board"
	lyexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/usernotice"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type stubProjectRegistry struct {
	project.Registry
	project *project.Project
}

func (r *stubProjectRegistry) Get(_ context.Context, id string) (*project.Project, error) {
	if r.project != nil && r.project.ID == id {
		return r.project, nil
	}
	return nil, project.ErrNotFound
}

func runGitCmd(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "git", append([]string{"-C", dir}, args...)...)
	cmd.Env = append(lyexec.InheritedEnviron(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func initRealGitRepoForTest(t *testing.T) (string, *git.Manager) {
	t.Helper()
	dir := t.TempDir()
	mgr := git.NewManager()
	testutil.FailErr(t, "git init", mgr.Init(t.Context(), dir))
	testutil.FailErr(t, "write seed", os.WriteFile(filepath.Join(dir, "base.txt"), []byte("seed\n"), 0o644))
	runGitCmd(t, dir, "add", "base.txt")
	runGitCmd(t, dir, "commit", "-m", "initial")
	return dir, mgr
}

func loadNoticeCatalogForTest(t *testing.T) *usernotice.Catalog {
	t.Helper()
	cfg, err := usernotice.LoadNoticeDir(filepath.Join("..", "..", "..", "config", "packs", "painted-wolf", "platform", "host", "user-notices"))
	testutil.FailErr(t, "load user notices", err)
	return usernotice.NewCatalog(cfg)
}

func postStashRequest(t *testing.T, h *Handler, projID, repoID string, payload wire.GitStashRequest) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(payload)
	testutil.FailErr(t, "marshal stash request", err)
	req := httptest.NewRequest(http.MethodPost, "/v1/projects/"+projID+"/git/repos/"+repoID+"/stash", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", projID)
	rctx.URLParams.Add("repo_id", repoID)
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	w := httptest.NewRecorder()
	h.HandleGitStash(w, req)
	return w
}

type interleavingStashManager struct {
	*git.Manager
	afterApply func()
	dropErr    error
}

func (m *interleavingStashManager) Operate(ctx context.Context, dir string, req git.OperationRequest) (git.OperationResult, error) {
	if req.Kind == "stash" && req.Action == "drop" && m.dropErr != nil {
		return git.OperationResult{Status: git.OperationFailed}, m.dropErr
	}
	res, err := m.Manager.Operate(ctx, dir, req)
	if err == nil && res.Status.Succeeded() && req.Kind == "stash" && req.Action == "apply" && m.afterApply != nil {
		m.afterApply()
	}
	return res, err
}

func TestStashPopDropsOnlyResolvedOIDWhenAnotherStashInterleaves(t *testing.T) {
	dir, mgr := initRealGitRepoForTest(t)
	proj := &project.Project{
		ID:    "proj-pop-race",
		Name:  "PopRace",
		Roots: []project.Root{{ID: "root-1", Label: "main", Path: dir}},
	}
	repos := git.DiscoverRepos(t.Context(), proj.SourceRoots())
	if len(repos) != 1 {
		t.Fatalf("expected 1 repo, got %d", len(repos))
	}

	// Push stash A (modifies base.txt).
	testutil.FailErr(t, "write A", os.WriteFile(filepath.Join(dir, "base.txt"), []byte("from-stash-A\n"), 0o644))
	testutil.FailErr(t, "stash A", mgr.Stash(t.Context(), dir, "stash-A"))

	oidA, err := git.ResolveOptionalObject(t.Context(), dir, "stash@{0}")
	testutil.FailErr(t, "resolve stash A", err)
	if oidA == "" {
		t.Fatal("expected resolved OID for stash A")
	}

	var oidB string
	wrapped := &interleavingStashManager{
		Manager: mgr,
		afterApply: func() {
			// Push a new stash B after HandleGitStash applies stash A and before it drops.
			testutil.FailErr(t, "write B", os.WriteFile(filepath.Join(dir, "other.txt"), []byte("from-stash-B\n"), 0o644))
			runGitCmd(t, dir, "add", "other.txt")
			runGitCmd(t, dir, "stash", "push", "-m", "stash-B", "--", "other.txt")
			var rErr error
			oidB, rErr = git.ResolveOptionalObject(t.Context(), dir, "stash@{0}")
			testutil.FailErr(t, "resolve stash B", rErr)
		},
	}

	h := &Handler{
		ProjectRegistry: &stubProjectRegistry{project: proj},
		Board:           &board.SnapshotBuilder{Git: mgr},
		git:             mgr,
		stashOps:        wrapped,
		responses:       &httpio.Responder{Notices: loadNoticeCatalogForTest(t), Logger: slog.Default()},
	}

	// Send the pop through HandleGitStash; without OID pinning, drop(stash@{0}) drops stash B.
	w := postStashRequest(t, h, proj.ID, repos[0].ID, wire.GitStashRequest{Action: "pop"})
	if w.Code != http.StatusOK {
		t.Fatalf("HandleGitStash pop status = %d, want 200 (body=%s)", w.Code, w.Body.String())
	}
	if oidB == "" || oidB == oidA {
		t.Fatalf("expected distinct interleaved stash B OID, got oidA=%q oidB=%q", oidA, oidB)
	}

	remaining, err := mgr.ListStashes(t.Context(), dir, 0, 10)
	testutil.FailErr(t, "list stashes", err)
	if len(remaining) != 1 || remaining[0].OID != oidB {
		t.Fatalf("remaining stashes = %+v, want only new stash B (%s) and old stash A (%s) gone", remaining, oidB, oidA)
	}

	gotBase, err := os.ReadFile(filepath.Join(dir, "base.txt"))
	testutil.FailErr(t, "read base.txt", err)
	if string(gotBase) != "from-stash-A\n" {
		t.Fatalf("base.txt = %q, want stash A content", string(gotBase))
	}
}

func TestHandleGitStashFailureCarriesActionAndCompletedStep(t *testing.T) {
	dir, mgr := initRealGitRepoForTest(t)
	proj := &project.Project{
		ID:    "proj-stash",
		Name:  "Stash",
		Roots: []project.Root{{ID: "root-1", Label: "main", Path: dir}},
	}
	repos := git.DiscoverRepos(t.Context(), proj.SourceRoots())
	if len(repos) != 1 {
		t.Fatalf("expected 1 repo, got %d", len(repos))
	}
	repoID := repos[0].ID
	catalog := loadNoticeCatalogForTest(t)
	h := &Handler{
		ProjectRegistry: &stubProjectRegistry{project: proj},
		Board:           &board.SnapshotBuilder{Git: mgr},
		git:             mgr,
		responses:       &httpio.Responder{Notices: catalog, Logger: slog.Default()},
	}

	decodeErr := func(t *testing.T, w *httptest.ResponseRecorder) wire.ErrorResponse {
		t.Helper()
		var body wire.ErrorResponse
		testutil.FailErr(t, "decode error response", json.Unmarshal(w.Body.Bytes(), &body))
		if body.Code != wire.ApiErrorCodeGitStashFailed {
			t.Fatalf("code = %q, want %q (status=%d body=%s)", body.Code, wire.ApiErrorCodeGitStashFailed, w.Code, w.Body.String())
		}
		return body
	}

	// 1. apply failure carries action=apply and renders apply-specific notice.
	applyBody := decodeErr(t, postStashRequest(t, h, proj.ID, repoID, wire.GitStashRequest{
		Action: "apply",
		Ref:    "stash@{99}",
	}))
	if applyBody.Details["action"] != "apply" || applyBody.Details["completed_step"] != nil {
		t.Fatalf("apply details = %#v, want action=apply without completed_step", applyBody.Details)
	}

	// 2. drop failure carries action=drop and renders drop-specific notice.
	dropBody := decodeErr(t, postStashRequest(t, h, proj.ID, repoID, wire.GitStashRequest{
		Action: "drop",
		Ref:    "stash@{99}",
	}))
	if dropBody.Details["action"] != "drop" || dropBody.Details["completed_step"] != nil {
		t.Fatalf("drop details = %#v, want action=drop without completed_step", dropBody.Details)
	}

	// 3. pop failure before apply carries action=pop without completed_step.
	popBeforeApplyBody := decodeErr(t, postStashRequest(t, h, proj.ID, repoID, wire.GitStashRequest{
		Action: "pop",
		Ref:    "stash@{99}",
	}))
	if popBeforeApplyBody.Details["action"] != "pop" || popBeforeApplyBody.Details["completed_step"] != nil {
		t.Fatalf("pop-before-apply details = %#v, want action=pop without completed_step", popBeforeApplyBody.Details)
	}

	// 4. pop where apply succeeds and drop fails in a real repository:
	// pre-creating .git/refs/stash.lock allows git stash apply (read-only on refs/stash)
	// while causing git stash drop (which updates refs/stash) to fail.
	testutil.FailErr(t, "write stashed change", os.WriteFile(filepath.Join(dir, "base.txt"), []byte("popped-content\n"), 0o644))
	testutil.FailErr(t, "create stash", mgr.Stash(t.Context(), dir, "pop-target"))

	lockPath := filepath.Join(dir, ".git", "refs", "stash.lock")
	testutil.FailErr(t, "create stash.lock", os.WriteFile(lockPath, []byte("lock"), 0o600))
	t.Cleanup(func() { _ = os.Remove(lockPath) })

	popAfterApplyBody := decodeErr(t, postStashRequest(t, h, proj.ID, repoID, wire.GitStashRequest{
		Action: "pop",
	}))
	if popAfterApplyBody.Details["action"] != "pop" || popAfterApplyBody.Details["completed_step"] != "apply" {
		t.Fatalf("pop-after-apply details = %#v, want action=pop and completed_step=apply", popAfterApplyBody.Details)
	}

	// Verify the working tree actually received the applied stash changes.
	gotBase, err := os.ReadFile(filepath.Join(dir, "base.txt"))
	testutil.FailErr(t, "read base.txt after partial pop", err)
	if string(gotBase) != "popped-content\n" {
		t.Fatalf("base.txt = %q, want applied stash content", string(gotBase))
	}

	// Rendered notices must distinguish push, apply, drop, pop-failed, and pop-applied-drop-failed.
	pushNotice := catalog.RenderWire(string(wire.ApiErrorCodeGitStashFailed), map[string]any{"action": "push"})
	if applyBody.Message == pushNotice.Message || dropBody.Message == pushNotice.Message {
		t.Fatalf("apply/drop reused push notice: push=%q apply=%q drop=%q", pushNotice.Message, applyBody.Message, dropBody.Message)
	}
	if popAfterApplyBody.Message == pushNotice.Message || popAfterApplyBody.Message == popBeforeApplyBody.Message {
		t.Fatalf("partial pop did not distinguish applied-then-drop-failed: %q", popAfterApplyBody.Message)
	}
	if strings.Contains(popAfterApplyBody.Message, "save the working changes") {
		t.Fatalf("partial pop still claims stash save failed: %q", popAfterApplyBody.Message)
	}
}

func TestHandleGitStashPopPreservesCompletedStepOnGuardError(t *testing.T) {
	dir, mgr := initRealGitRepoForTest(t)
	proj := &project.Project{
		ID:    "proj-pop-guard",
		Name:  "PopGuard",
		Roots: []project.Root{{ID: "root-1", Label: "main", Path: dir}},
	}
	repos := git.DiscoverRepos(t.Context(), proj.SourceRoots())
	if len(repos) != 1 {
		t.Fatalf("expected 1 repo, got %d", len(repos))
	}
	testutil.FailErr(t, "write stashed change", os.WriteFile(filepath.Join(dir, "base.txt"), []byte("popped-content\n"), 0o644))
	testutil.FailErr(t, "create stash", mgr.Stash(t.Context(), dir, "pop-guard"))

	h := &Handler{
		ProjectRegistry: &stubProjectRegistry{project: proj},
		Board:           &board.SnapshotBuilder{Git: mgr},
		git:             mgr,
		stashOps:        &interleavingStashManager{Manager: mgr, dropErr: git.ErrExpectedHeadMismatch},
		responses:       &httpio.Responder{Notices: loadNoticeCatalogForTest(t), Logger: slog.Default()},
	}

	w := postStashRequest(t, h, proj.ID, repos[0].ID, wire.GitStashRequest{Action: "pop"})
	if w.Code != wire.ApiErrorCodeGitStateChanged.HTTPStatus() {
		t.Fatalf("HandleGitStash pop guard error status = %d, want %d (body=%s)", w.Code, wire.ApiErrorCodeGitStateChanged.HTTPStatus(), w.Body.String())
	}
	var body wire.ErrorResponse
	testutil.FailErr(t, "decode guard error", json.Unmarshal(w.Body.Bytes(), &body))
	if body.Details["action"] != "pop" || body.Details["completed_step"] != "apply" {
		t.Fatalf("pop guard error details = %#v, want action=pop and completed_step=apply", body.Details)
	}
}

func TestHandleGitStashPopPreservesStashAndReportsConflict(t *testing.T) {
	dir, mgr := initRealGitRepoForTest(t)
	proj := &project.Project{
		ID:    "proj-pop-conflict",
		Name:  "PopConflict",
		Roots: []project.Root{{ID: "root-1", Label: "main", Path: dir}},
	}
	repos := git.DiscoverRepos(t.Context(), proj.SourceRoots())
	if len(repos) != 1 {
		t.Fatalf("expected 1 repo, got %d", len(repos))
	}

	// Create a stash that edits base.txt.
	testutil.FailErr(t, "write stashed change", os.WriteFile(filepath.Join(dir, "base.txt"), []byte("stashed-version\n"), 0o644))
	testutil.FailErr(t, "push stash", mgr.Stash(t.Context(), dir, "conflict-stash"))
	wantOID, err := git.ResolveOptionalObject(t.Context(), dir, "stash@{0}")
	testutil.FailErr(t, "resolve stash OID", err)
	if wantOID == "" {
		t.Fatal("expected stash OID before pop")
	}

	// Commit a conflicting change to base.txt so applying the stash conflicts.
	testutil.FailErr(t, "write conflicting commit", os.WriteFile(filepath.Join(dir, "base.txt"), []byte("committed-conflict\n"), 0o644))
	runGitCmd(t, dir, "add", "base.txt")
	runGitCmd(t, dir, "commit", "-m", "conflicting base.txt change")

	h := &Handler{
		ProjectRegistry: &stubProjectRegistry{project: proj},
		Board:           &board.SnapshotBuilder{Git: mgr},
		git:             mgr,
		responses:       &httpio.Responder{Notices: loadNoticeCatalogForTest(t), Logger: slog.Default()},
	}

	w := postStashRequest(t, h, proj.ID, repos[0].ID, wire.GitStashRequest{Action: "pop"})
	if w.Code == http.StatusOK {
		t.Fatalf("conflicting pop returned HTTP 200, want error with visible conflict status (body=%s)", w.Body.String())
	}

	var body wire.ErrorResponse
	testutil.FailErr(t, "decode conflict response", json.Unmarshal(w.Body.Bytes(), &body))
	if body.Code != wire.ApiErrorCodeGitStashFailed {
		t.Fatalf("code = %q, want %q (status=%d body=%s)", body.Code, wire.ApiErrorCodeGitStashFailed, w.Code, w.Body.String())
	}
	if body.Details["action"] != "pop" || body.Details["status"] != string(git.OperationConflicts) {
		t.Fatalf("conflict details = %#v, want action=pop and status=conflicts", body.Details)
	}
	rawConflicts, ok := body.Details["conflicts"].([]any)
	if !ok || len(rawConflicts) == 0 || rawConflicts[0] != "base.txt" {
		t.Fatalf("conflict paths = %#v, want [base.txt]", body.Details["conflicts"])
	}
	if !strings.Contains(strings.ToLower(body.Message), "conflict") {
		t.Fatalf("response message %q does not surface conflict", body.Message)
	}

	// The stash entry must remain listed so the user can retry after resolving.
	remaining, err := mgr.ListStashes(t.Context(), dir, 0, 10)
	testutil.FailErr(t, "list stashes after conflicting pop", err)
	if len(remaining) != 1 || remaining[0].OID != wantOID {
		t.Fatalf("remaining stashes = %+v, want conflicting stash %q preserved", remaining, wantOID)
	}
}

func TestHandleGitStashApplyReportsConflictLikePop(t *testing.T) {
	dir, mgr := initRealGitRepoForTest(t)
	proj := &project.Project{
		ID:    "proj-apply-conflict",
		Name:  "ApplyConflict",
		Roots: []project.Root{{ID: "root-1", Label: "main", Path: dir}},
	}
	repos := git.DiscoverRepos(t.Context(), proj.SourceRoots())
	if len(repos) != 1 {
		t.Fatalf("expected 1 repo, got %d", len(repos))
	}

	// Create a stash that edits base.txt.
	testutil.FailErr(t, "write stashed change", os.WriteFile(filepath.Join(dir, "base.txt"), []byte("stashed-version\n"), 0o644))
	testutil.FailErr(t, "push stash", mgr.Stash(t.Context(), dir, "conflict-stash"))
	wantOID, err := git.ResolveOptionalObject(t.Context(), dir, "stash@{0}")
	testutil.FailErr(t, "resolve stash OID", err)
	if wantOID == "" {
		t.Fatal("expected stash OID before apply")
	}

	// Commit a conflicting change to base.txt so applying the stash conflicts.
	testutil.FailErr(t, "write conflicting commit", os.WriteFile(filepath.Join(dir, "base.txt"), []byte("committed-conflict\n"), 0o644))
	runGitCmd(t, dir, "add", "base.txt")
	runGitCmd(t, dir, "commit", "-m", "conflicting base.txt change")

	h := &Handler{
		ProjectRegistry: &stubProjectRegistry{project: proj},
		Board:           &board.SnapshotBuilder{Git: mgr},
		git:             mgr,
		responses:       &httpio.Responder{Notices: loadNoticeCatalogForTest(t), Logger: slog.Default()},
	}

	w := postStashRequest(t, h, proj.ID, repos[0].ID, wire.GitStashRequest{Action: "apply", Ref: "stash@{0}"})
	if w.Code == http.StatusOK {
		t.Fatalf("conflicting apply returned HTTP 200, want error with visible conflict status (body=%s)", w.Body.String())
	}

	var body wire.ErrorResponse
	testutil.FailErr(t, "decode conflict response", json.Unmarshal(w.Body.Bytes(), &body))
	if body.Code != wire.ApiErrorCodeGitStashFailed {
		t.Fatalf("code = %q, want %q (status=%d body=%s)", body.Code, wire.ApiErrorCodeGitStashFailed, w.Code, w.Body.String())
	}
	if body.Details["action"] != "apply" || body.Details["status"] != string(git.OperationConflicts) {
		t.Fatalf("conflict details = %#v, want action=apply and status=conflicts", body.Details)
	}
	rawConflicts, ok := body.Details["conflicts"].([]any)
	if !ok || len(rawConflicts) == 0 || rawConflicts[0] != "base.txt" {
		t.Fatalf("conflict paths = %#v, want [base.txt]", body.Details["conflicts"])
	}
	if !strings.Contains(strings.ToLower(body.Message), "conflict") {
		t.Fatalf("response message %q does not surface conflict", body.Message)
	}

	remaining, err := mgr.ListStashes(t.Context(), dir, 0, 10)
	testutil.FailErr(t, "list stashes after conflicting apply", err)
	if len(remaining) != 1 || remaining[0].OID != wantOID {
		t.Fatalf("remaining stashes = %+v, want conflicting stash %q preserved", remaining, wantOID)
	}
}

type stubStashStatusManager struct {
	*git.Manager
	status git.OperationStatus
}

func (m *stubStashStatusManager) Operate(context.Context, string, git.OperationRequest) (git.OperationResult, error) {
	return git.OperationResult{Available: true, Attempted: true, Status: m.status}, nil
}

func TestHandleGitStashRejectsNonSucceededStatus(t *testing.T) {
	dir, mgr := initRealGitRepoForTest(t)
	proj := &project.Project{
		ID:    "proj-stash-undeclared",
		Name:  "StashUndeclared",
		Roots: []project.Root{{ID: "root-1", Label: "main", Path: dir}},
	}
	repos := git.DiscoverRepos(t.Context(), proj.SourceRoots())
	if len(repos) != 1 {
		t.Fatalf("expected 1 repo, got %d", len(repos))
	}

	for _, action := range []string{"apply", "drop"} {
		t.Run(action, func(t *testing.T) {
			h := &Handler{
				ProjectRegistry: &stubProjectRegistry{project: proj},
				Board:           &board.SnapshotBuilder{Git: mgr},
				git:             mgr,
				stashOps:        &stubStashStatusManager{Manager: mgr, status: git.OperationStatus("undeclared")},
				responses:       &httpio.Responder{Notices: loadNoticeCatalogForTest(t), Logger: slog.Default()},
			}
			w := postStashRequest(t, h, proj.ID, repos[0].ID, wire.GitStashRequest{Action: action})
			if w.Code == http.StatusOK {
				t.Fatalf("%s with undeclared status returned HTTP 200, want error (body=%s)", action, w.Body.String())
			}
		})
	}
}
