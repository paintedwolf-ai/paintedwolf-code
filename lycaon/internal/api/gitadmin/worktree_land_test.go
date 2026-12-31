package gitadmin

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/board"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/execution"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/turnexecution"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type stubLandSessionRepo struct {
	store.SessionRepository
	sess    *wire.Session
	binding *store.WorktreeBinding
}

func (r *stubLandSessionRepo) Get(_ context.Context, id string) (*wire.Session, error) {
	if r.sess != nil && r.sess.ID == id {
		return r.sess, nil
	}
	return nil, errors.New("session not found")
}

func (r *stubLandSessionRepo) GetWorktreeBinding(_ context.Context, id string) (*store.WorktreeBinding, bool, error) {
	if r.binding != nil && r.sess != nil && r.sess.ID == id {
		return r.binding, true, nil
	}
	return nil, false, nil
}

func newLandTestHandler(t *testing.T, repoDir string, mgr *git.Manager, baseBranch, wtPath, topicBranch, sessID string) Handler {
	t.Helper()
	proj := &project.Project{
		ID:    "proj-" + sessID,
		Name:  "LandTest",
		Roots: []project.Root{{ID: "root-1", Label: "main", Path: repoDir}},
	}
	repos := git.DiscoverRepos(t.Context(), proj.SourceRoots())
	if len(repos) != 1 {
		t.Fatalf("expected 1 repo, got %d", len(repos))
	}
	sessRepo := &stubLandSessionRepo{
		sess: &wire.Session{ID: sessID, ProjectID: proj.ID},
		binding: &store.WorktreeBinding{
			SessionID:    sessID,
			RepoID:       repos[0].ID,
			Toplevel:     repoDir,
			BaseBranch:   baseBranch,
			WorktreePath: wtPath,
			Branch:       topicBranch,
		},
	}
	return Handler{
		Board:           &board.SnapshotBuilder{Git: mgr},
		ProjectRegistry: &stubProjectRegistry{project: proj},
		SessionStore:    sessRepo,
		Sessions: &session.Host{
			Runner: &turnexecution.Service{Execution: execution.NewLifetime(nil)},
		},
		git:       mgr,
		responses: &httpio.Responder{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))},
	}
}

func postLandWorktree(t *testing.T, h *Handler, sessID string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/sessions/"+sessID+"/worktree/land", nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", sessID)
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, rctx))
	w := httptest.NewRecorder()
	h.HandleGitWorktreeLand(w, req)
	return w
}

func assertMergeAbortedCleanly(t *testing.T, repoDir string) {
	t.Helper()
	if _, statErr := os.Stat(filepath.Join(repoDir, ".git", "MERGE_HEAD")); !os.IsNotExist(statErr) {
		t.Fatalf("MERGE_HEAD still present after failed land (stat err=%v)", statErr)
	}
	statusCmd := exec.CommandContext(t.Context(), "git", "-C", repoDir, "status", "--porcelain")
	statusOut, err := statusCmd.CombinedOutput()
	testutil.FailErr(t, "git status after aborted merge", err)
	if strings.TrimSpace(string(statusOut)) != "" {
		t.Fatalf("repo not clean after aborted merge:\n%s", string(statusOut))
	}
}

func TestHandleGitWorktreeLandConflictCasesThroughRealRoute(t *testing.T) {
	t.Run("list_failed_sets_conflicts_unavailable_and_aborts_merge", func(t *testing.T) {
		repoDir, mgr := initRealGitRepoForTest(t)
		baseBranch, err := mgr.Branch(t.Context(), repoDir)
		testutil.FailErr(t, "base branch", err)

		wtPath := filepath.Join(t.TempDir(), "topic-wt")
		topicBranch := "session/topic-list-failed"
		testutil.FailErr(t, "add worktree", mgr.AddWorktree(t.Context(), repoDir, wtPath, topicBranch, baseBranch))

		testutil.FailErr(t, "write base conflict", os.WriteFile(filepath.Join(repoDir, "base.txt"), []byte("base edit\n"), 0o644))
		runGitCmd(t, repoDir, "commit", "-am", "base edit")
		testutil.FailErr(t, "write topic conflict", os.WriteFile(filepath.Join(wtPath, "base.txt"), []byte("topic edit\n"), 0o644))
		runGitCmd(t, wtPath, "commit", "-am", "topic edit")

		// Force git diff -z --name-only --diff-filter=U to fail while git merge and git merge --abort still succeed.
		runGitCmd(t, repoDir, "config", "diff.orderFile", filepath.Join(t.TempDir(), "missing-orderfile"))

		h := newLandTestHandler(t, repoDir, mgr, baseBranch, wtPath, topicBranch, "sess-list-failed")
		w := postLandWorktree(t, &h, "sess-list-failed")

		if w.Code != http.StatusConflict {
			t.Fatalf("status = %d, want %d; body=%s", w.Code, http.StatusConflict, w.Body.String())
		}
		var apiErr wire.ErrorResponse
		testutil.FailErr(t, "decode error response", json.Unmarshal(w.Body.Bytes(), &apiErr))
		if apiErr.Code != wire.ApiErrorCodeWorktreeLandBlocked {
			t.Fatalf("error code = %q, want %q", apiErr.Code, wire.ApiErrorCodeWorktreeLandBlocked)
		}
		if got := apiErr.Details["reason"]; got != "conflict" {
			t.Fatalf("details.reason = %#v, want \"conflict\"", got)
		}
		if got := apiErr.Details["conflicts_unavailable"]; got != nil {
			t.Fatalf("details.conflicts_unavailable = %#v, want omitted when merge-tree resolves conflict paths", got)
		}
		if paths, ok := apiErr.Details["conflicts"].([]any); !ok || len(paths) != 1 || paths[0] != "base.txt" {
			t.Fatalf("details.conflicts = %#v, want [\"base.txt\"]", apiErr.Details["conflicts"])
		}
		assertMergeAbortedCleanly(t, repoDir)
	})

	t.Run("conflicts_unavailable_response_sets_flag_and_empty_conflicts", func(t *testing.T) {
		h := Handler{
			responses: &httpio.Responder{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))},
		}
		w := httptest.NewRecorder()
		h.writeLandBlocked(w, "main", "conflict", landBlockedFacts{pathsUnavailable: true})
		if w.Code != http.StatusConflict {
			t.Fatalf("status = %d, want %d; body=%s", w.Code, http.StatusConflict, w.Body.String())
		}
		var apiErr wire.ErrorResponse
		testutil.FailErr(t, "decode error response", json.Unmarshal(w.Body.Bytes(), &apiErr))
		if apiErr.Code != wire.ApiErrorCodeWorktreeLandBlocked {
			t.Fatalf("error code = %q, want %q", apiErr.Code, wire.ApiErrorCodeWorktreeLandBlocked)
		}
		if got, ok := apiErr.Details["conflicts_unavailable"].(bool); !ok || !got {
			t.Fatalf("details.conflicts_unavailable = %#v, want true", apiErr.Details["conflicts_unavailable"])
		}
		if paths, ok := apiErr.Details["conflicts"].([]any); !ok || len(paths) != 0 {
			t.Fatalf("details.conflicts = %#v, want empty slice", apiErr.Details["conflicts"])
		}
	})

	t.Run("list_empty_omits_conflicts_unavailable", func(t *testing.T) {
		repoDir, mgr := initRealGitRepoForTest(t)
		baseBranch, err := mgr.Branch(t.Context(), repoDir)
		testutil.FailErr(t, "base branch", err)

		wtPath := filepath.Join(t.TempDir(), "topic-wt")
		topicBranch := "session/topic-list-empty"
		testutil.FailErr(t, "add worktree", mgr.AddWorktree(t.Context(), repoDir, wtPath, topicBranch, baseBranch))

		testutil.FailErr(t, "write topic commit", os.WriteFile(filepath.Join(wtPath, "topic.txt"), []byte("topic\n"), 0o644))
		runGitCmd(t, wtPath, "add", "topic.txt")
		runGitCmd(t, wtPath, "commit", "-m", "topic commit")
		// Leave base dirty so land returns worktree_land_blocked with an empty conflicts list.
		testutil.FailErr(t, "dirty base", os.WriteFile(filepath.Join(repoDir, "base.txt"), []byte("dirty\n"), 0o644))

		h := newLandTestHandler(t, repoDir, mgr, baseBranch, wtPath, topicBranch, "sess-list-empty")
		w := postLandWorktree(t, &h, "sess-list-empty")

		if w.Code != http.StatusConflict {
			t.Fatalf("status = %d, want %d; body=%s", w.Code, http.StatusConflict, w.Body.String())
		}
		var apiErr wire.ErrorResponse
		testutil.FailErr(t, "decode error response", json.Unmarshal(w.Body.Bytes(), &apiErr))
		if apiErr.Code != wire.ApiErrorCodeWorktreeLandBlocked {
			t.Fatalf("error code = %q, want %q", apiErr.Code, wire.ApiErrorCodeWorktreeLandBlocked)
		}
		if got := apiErr.Details["reason"]; got != "base_dirty" {
			t.Fatalf("details.reason = %#v, want \"base_dirty\"", got)
		}
		if _, present := apiErr.Details["conflicts_unavailable"]; present {
			t.Fatalf("details.conflicts_unavailable = %#v, want omitted when list is empty", apiErr.Details["conflicts_unavailable"])
		}
		if paths, ok := apiErr.Details["conflicts"].([]any); !ok || len(paths) != 0 {
			t.Fatalf("details.conflicts = %#v, want empty slice", apiErr.Details["conflicts"])
		}
	})

	t.Run("quoted_filename_preserved_and_merge_aborted", func(t *testing.T) {
		repoDir, mgr := initRealGitRepoForTest(t)
		baseBranch, err := mgr.Branch(t.Context(), repoDir)
		testutil.FailErr(t, "base branch", err)

		relPath := filepath.Join("dir", `a "quoted" file.txt`)
		baseFile := filepath.Join(repoDir, relPath)
		testutil.FailErr(t, "mkdir base", os.MkdirAll(filepath.Dir(baseFile), 0o700))
		testutil.FailErr(t, "write seed", os.WriteFile(baseFile, []byte("seed\n"), 0o644))
		runGitCmd(t, repoDir, "add", filepath.ToSlash(relPath))
		runGitCmd(t, repoDir, "commit", "-m", "seed quoted file")

		wtPath := filepath.Join(t.TempDir(), "topic-wt")
		topicBranch := "session/topic-quoted"
		testutil.FailErr(t, "add worktree", mgr.AddWorktree(t.Context(), repoDir, wtPath, topicBranch, baseBranch))

		testutil.FailErr(t, "write base conflict", os.WriteFile(baseFile, []byte("base version\n"), 0o644))
		runGitCmd(t, repoDir, "commit", "-am", "base edit")
		topicFile := filepath.Join(wtPath, relPath)
		testutil.FailErr(t, "write topic conflict", os.WriteFile(topicFile, []byte("topic version\n"), 0o644))
		runGitCmd(t, wtPath, "commit", "-am", "topic edit")

		h := newLandTestHandler(t, repoDir, mgr, baseBranch, wtPath, topicBranch, "sess-quoted")
		w := postLandWorktree(t, &h, "sess-quoted")

		if w.Code != http.StatusConflict {
			t.Fatalf("status = %d, want %d; body=%s", w.Code, http.StatusConflict, w.Body.String())
		}
		var apiErr wire.ErrorResponse
		testutil.FailErr(t, "decode error response", json.Unmarshal(w.Body.Bytes(), &apiErr))
		if apiErr.Code != wire.ApiErrorCodeWorktreeLandBlocked {
			t.Fatalf("error code = %q, want %q", apiErr.Code, wire.ApiErrorCodeWorktreeLandBlocked)
		}
		if got := apiErr.Details["reason"]; got != "conflict" {
			t.Fatalf("details.reason = %#v, want \"conflict\"", got)
		}
		if _, present := apiErr.Details["conflicts_unavailable"]; present {
			t.Fatalf("details.conflicts_unavailable = %#v, want omitted when diff succeeded", apiErr.Details["conflicts_unavailable"])
		}
		wantPaths := []any{filepath.ToSlash(relPath)}
		if !reflect.DeepEqual(apiErr.Details["conflicts"], wantPaths) {
			t.Fatalf("details.conflicts = %#v, want %#v", apiErr.Details["conflicts"], wantPaths)
		}
		assertMergeAbortedCleanly(t, repoDir)
	})

	t.Run("merge_conflict_zero_paths_non_unavailable_omits_conflicts_unavailable", func(t *testing.T) {
		repoDir, mgr := initRealGitRepoForTest(t)
		baseBranch, err := mgr.Branch(t.Context(), repoDir)
		testutil.FailErr(t, "base branch", err)

		wtPath := filepath.Join(t.TempDir(), "topic-wt")
		topicBranch := "session/topic-zero-path-conflict"
		testutil.FailErr(t, "add worktree", mgr.AddWorktree(t.Context(), repoDir, wtPath, topicBranch, baseBranch))

		h := newLandTestHandler(t, repoDir, mgr, baseBranch, wtPath, topicBranch, "sess-zero-path-conflict")
		h.landOps = &zeroPathConflictGitManager{}
		w := postLandWorktree(t, &h, "sess-zero-path-conflict")

		if w.Code != http.StatusConflict {
			t.Fatalf("status = %d, want %d; body=%s", w.Code, http.StatusConflict, w.Body.String())
		}
		var apiErr wire.ErrorResponse
		testutil.FailErr(t, "decode error response", json.Unmarshal(w.Body.Bytes(), &apiErr))
		if apiErr.Code != wire.ApiErrorCodeWorktreeLandBlocked {
			t.Fatalf("error code = %q, want %q", apiErr.Code, wire.ApiErrorCodeWorktreeLandBlocked)
		}
		if got := apiErr.Details["reason"]; got != "conflict" {
			t.Fatalf("details.reason = %#v, want \"conflict\"", got)
		}
		if _, present := apiErr.Details["conflicts_unavailable"]; present {
			t.Fatalf("details.conflicts_unavailable = %#v, want omitted when PathsUnavailable is false", apiErr.Details["conflicts_unavailable"])
		}
		if paths, ok := apiErr.Details["conflicts"].([]any); !ok || len(paths) != 0 {
			t.Fatalf("details.conflicts = %#v, want empty slice", apiErr.Details["conflicts"])
		}
	})
}

type zeroPathConflictGitManager struct{}

func (*zeroPathConflictGitManager) LandWorktree(context.Context, git.WorktreeLandRequest) (int, error) {
	return 0, &git.MergeConflictError{Paths: nil, PathsUnavailable: false}
}
