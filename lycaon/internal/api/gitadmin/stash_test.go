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

type stubStashOperator struct {
	*git.Manager
	operate func(ctx context.Context, dir string, req git.OperationRequest) (git.OperationResult, error)
}

func (m *stubStashOperator) Operate(ctx context.Context, dir string, req git.OperationRequest) (git.OperationResult, error) {
	if m.operate != nil {
		return m.operate(ctx, dir, req)
	}
	return m.Manager.Operate(ctx, dir, req)
}

func TestHandleGitStashPopDelegatesToOperateWithDefaultRef(t *testing.T) {
	dir, mgr := initRealGitRepoForTest(t)
	proj := &project.Project{
		ID:    "proj-pop-delegate",
		Name:  "PopDelegate",
		Roots: []project.Root{{ID: "root-1", Label: "main", Path: dir}},
	}
	repos := git.DiscoverRepos(t.Context(), proj.SourceRoots())
	if len(repos) != 1 {
		t.Fatalf("expected 1 repo, got %d", len(repos))
	}

	testutil.FailErr(t, "write A", os.WriteFile(filepath.Join(dir, "base.txt"), []byte("from-stash-A\n"), 0o644))
	testutil.FailErr(t, "stash A", mgr.Stash(t.Context(), dir, "stash-A"))

	var seen git.OperationRequest
	calls := 0
	wrapped := &stubStashOperator{
		Manager: mgr,
		operate: func(ctx context.Context, repoDir string, req git.OperationRequest) (git.OperationResult, error) {
			calls++
			seen = req
			return mgr.Operate(ctx, repoDir, req)
		},
	}

	h := &Handler{
		ProjectRegistry: &stubProjectRegistry{project: proj},
		Board:           &board.SnapshotBuilder{Git: mgr},
		git:             mgr,
		stashOps:        wrapped,
		responses:       &httpio.Responder{Notices: loadNoticeCatalogForTest(t), Logger: slog.Default()},
	}

	w := postStashRequest(t, h, proj.ID, repos[0].ID, wire.GitStashRequest{Action: "pop"})
	if w.Code != http.StatusOK {
		t.Fatalf("HandleGitStash pop status = %d, want 200 (body=%s)", w.Code, w.Body.String())
	}
	if calls != 1 || seen.Kind != "stash" || seen.Action != "pop" || seen.Ref != "stash@{0}" {
		t.Fatalf("Operate called %d times with %+v, want 1 call with stash/pop/stash@{0}", calls, seen)
	}

	remaining, err := mgr.ListStashes(t.Context(), dir, 0, 10)
	testutil.FailErr(t, "list stashes", err)
	if len(remaining) != 0 {
		t.Fatalf("remaining stashes = %+v, want empty", remaining)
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

	// The stash entry must remain listed so the user can retry after resolving.
	remaining, err := mgr.ListStashes(t.Context(), dir, 0, 10)
	testutil.FailErr(t, "list stashes after conflicting pop", err)
	if len(remaining) != 1 || remaining[0].OID != wantOID {
		t.Fatalf("remaining stashes = %+v, want conflicting stash %q preserved", remaining, wantOID)
	}
}

func TestHandleGitStashApplyReportsConflict(t *testing.T) {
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

	testutil.FailErr(t, "write stashed change", os.WriteFile(filepath.Join(dir, "base.txt"), []byte("stashed-version\n"), 0o644))
	testutil.FailErr(t, "push stash", mgr.Stash(t.Context(), dir, "conflict-stash"))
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
		t.Fatalf("conflicting apply returned HTTP 200, want error with conflict details (body=%s)", w.Body.String())
	}
	var body wire.ErrorResponse
	testutil.FailErr(t, "decode apply conflict response", json.Unmarshal(w.Body.Bytes(), &body))
	if body.Code != wire.ApiErrorCodeGitStashFailed {
		t.Fatalf("code = %q, want %q", body.Code, wire.ApiErrorCodeGitStashFailed)
	}
	if body.Details["action"] != "apply" || body.Details["status"] != string(git.OperationConflicts) {
		t.Fatalf("apply conflict details = %#v, want action=apply and status=conflicts", body.Details)
	}
	rawConflicts, ok := body.Details["conflicts"].([]any)
	if !ok || len(rawConflicts) == 0 || rawConflicts[0] != "base.txt" {
		t.Fatalf("apply conflict paths = %#v, want [base.txt]", body.Details["conflicts"])
	}
}

func TestHandleGitStashReadsStashResultOutcomes(t *testing.T) {
	dir, mgr := initRealGitRepoForTest(t)
	proj := &project.Project{
		ID:    "proj-stash-result",
		Name:  "StashResult",
		Roots: []project.Root{{ID: "root-1", Label: "main", Path: dir}},
	}
	repos := git.DiscoverRepos(t.Context(), proj.SourceRoots())
	if len(repos) != 1 {
		t.Fatalf("expected 1 repo, got %d", len(repos))
	}

	catalog := loadNoticeCatalogForTest(t)
	cases := []struct {
		name              string
		action            string
		res               git.OperationResult
		wantCompletedStep any
		err               error
	}{
		{
			name:              "pop applied then another entry put back",
			action:            "pop",
			res:               git.OperationResult{Status: git.OperationFailed, Stash: git.StashResult{Step: git.StashApplied, PutBack: "deadbeef"}},
			wantCompletedStep: "apply",
		},
		{
			name:              "pop applied then another entry lost and not put back",
			action:            "pop",
			res:               git.OperationResult{Status: git.OperationFailed, Stash: git.StashResult{Step: git.StashApplied, Lost: []git.StashEntry{{OID: "deadbeef"}}, NotPutBack: true}},
			wantCompletedStep: "apply",
		},
		{
			name:              "pop applied then another command changed list",
			action:            "pop",
			res:               git.OperationResult{Status: git.OperationFailed, Stash: git.StashResult{Step: git.StashStillListed, Lost: []git.StashEntry{{OID: "deadbeef"}}}},
			wantCompletedStep: "apply",
		},
		{
			name:   "drop another entry put back",
			action: "drop",
			res:    git.OperationResult{Status: git.OperationFailed, Stash: git.StashResult{PutBack: "deadbeef"}},
		},
		{
			name:   "drop another entry lost and not put back",
			action: "drop",
			res:    git.OperationResult{Status: git.OperationFailed, Stash: git.StashResult{Lost: []git.StashEntry{{OID: "deadbeef"}}, NotPutBack: true}},
		},
		{
			name:   "drop still listed",
			action: "drop",
			res:    git.OperationResult{Status: git.OperationFailed, Stash: git.StashResult{Step: git.StashStillListed}},
		},
		{
			name:   "drop unknown",
			action: "drop",
			res:    git.OperationResult{Status: git.OperationFailed, Stash: git.StashResult{Step: git.StashDropUnknown}},
		},
		{
			name:   "apply partly applied",
			action: "apply",
			res:    git.OperationResult{Status: git.OperationFailed, Stash: git.StashResult{Step: git.StashPartlyApplied}},
		},
		{
			name:                  "pop cannot observe the drop",
			action:                "pop",
			res:                   git.OperationResult{Status: git.OperationFailed, Stash: git.StashResult{Step: git.StashDropUnknown}},
			wantCompletedStep: "apply",
		},
		{
			name:   "apply refused before changing files",
			action: "apply",
			err:    &git.OperationError{Reason: git.ReasonIgnoredFilesInTheWay, Paths: []string{"generated"}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := &Handler{
				ProjectRegistry: &stubProjectRegistry{project: proj},
				Board:           &board.SnapshotBuilder{Git: mgr},
				git:             mgr,
				stashOps: &stubStashOperator{
					Manager: mgr,
					operate: func(context.Context, string, git.OperationRequest) (git.OperationResult, error) {
						return tc.res, tc.err
					},
				},
				responses: &httpio.Responder{Notices: catalog, Logger: slog.Default()},
			}
			w := postStashRequest(t, h, proj.ID, repos[0].ID, wire.GitStashRequest{Action: tc.action, Ref: "stash@{0}"})
			if w.Code == http.StatusOK {
				t.Fatalf("status = 200, want error")
			}
			var body wire.ErrorResponse
			testutil.FailErr(t, "decode response", json.Unmarshal(w.Body.Bytes(), &body))
			if body.Details["action"] != tc.action {
				t.Fatalf("action = %#v, want %q", body.Details["action"], tc.action)
			}
			if body.Details["completed_step"] != tc.wantCompletedStep {
				t.Fatalf("completed_step = %#v, want %#v", body.Details["completed_step"], tc.wantCompletedStep)
			}
			stash := tc.res.Stash
			if body.Details["stash_step"] != string(stash.Step) ||
				body.Details["put_back"] != (stash.PutBack != "") ||
				body.Details["not_put_back"] != stash.NotPutBack ||
				body.Details["missing_entries"] != float64(len(stash.Lost)) {
				t.Fatalf("stash outcome lost in response: %+v for %+v", body.Details, stash)
			}
			if tc.err != nil && (body.Details["reason"] != git.ReasonIgnoredFilesInTheWay || body.Details["path"] != "generated") {
				t.Fatalf("refusal details lost: %+v", body.Details)
			}
		})
	}
}
