package gitadmin

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/project/worktrees"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/usernotice"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestCheckoutAdmittedAndResolveValidation(t *testing.T) {
	if CheckoutAdmitted("") || CheckoutAdmitted("   ") {
		t.Fatal("expected blank checkout path to be refused")
	}
	var nilHandler *Handler
	_, _, code, _, ok := nilHandler.ResolveCheckoutProject(context.Background(), nil, "not-a-uuid")
	if ok || code != wire.ApiErrorCodeInvalidRequest {
		t.Fatalf("expected invalid_request for malformed UUID, got ok=%v code=%q", ok, code)
	}
	_, _, code, _, ok = nilHandler.ResolveCheckoutProject(context.Background(), nil, "00000000-0000-4000-8000-000000000001")
	if ok || code != wire.ApiErrorCodeWorktreeNotFound {
		t.Fatalf("expected worktree_not_found on nil handler, got ok=%v code=%q", ok, code)
	}
}

func TestWriteCheckoutMutationErrorMappings(t *testing.T) {
	h := &Handler{responses: &httpio.Responder{Logger: slog.Default()}}
	cases := []struct {
		err        error
		wantStatus int
	}{
		{err: worktrees.ErrCheckoutNotFound, wantStatus: http.StatusNotFound},
		{err: worktrees.ErrCheckoutRetired, wantStatus: http.StatusConflict},
		{err: worktrees.ErrCheckoutUnavailable, wantStatus: http.StatusConflict},
		{err: worktrees.ErrCheckoutUnread, wantStatus: http.StatusInternalServerError},
		{err: git.ErrExpectedHeadMismatch, wantStatus: http.StatusConflict},
	}
	for _, tc := range cases {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/projects/p/git/repos/r/commit", nil)
		writeCheckoutMutationError(h, w, req, wire.ApiErrorCodeGitCommitFailed, "commit failed", tc.err)
		if w.Code != tc.wantStatus {
			t.Fatalf("err=%v status=%d want=%d body=%s", tc.err, w.Code, tc.wantStatus, w.Body.String())
		}
	}
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/projects/p/git/repos/r/commit", nil)
	writeCheckoutMutationError(h, w, req, wire.ApiErrorCodeGitCommitFailed, "commit failed", errors.New("boom"))
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("fallback status=%d want=422 body=%s", w.Code, w.Body.String())
	}
}

// Each reason a pull took nothing has an answer of its own, which names the
// branch or remote the person has to act on.
func TestEveryPullRefusalReachesThePerson(t *testing.T) {
	answer := refusalAnswers(t)
	upstream := git.Upstream{Branch: "topic", Remote: "origin", Branches: []string{"gone"}}
	local := git.Upstream{Branch: "topic", Remote: ".", Branches: []string{"base"}}
	if remote := (&git.PullRefusal{Reason: git.PullUpstreamMissing, Upstream: local}).Data()["git_pull_remote"]; remote != "" {
		t.Errorf("a local upstream is said to be on the remote %q", remote)
	}
	seen := map[string]string{answer(wire.ApiErrorCodeGitPullFailed, errors.New("boom")): "any other failure"}
	for _, tc := range []struct {
		refusal git.PullRefusal
		names   []string
	}{
		{git.PullRefusal{Reason: git.PullDetachedHead}, nil},
		{git.PullRefusal{Reason: git.PullWithoutUpstream, Upstream: git.Upstream{Branch: "topic"}}, []string{"topic"}},
		{git.PullRefusal{Reason: git.PullUpstreamMissing, Upstream: upstream}, []string{"topic", "origin", "gone"}},
		{git.PullRefusal{Reason: git.PullUpstreamMissing, Upstream: local}, []string{"topic", "base"}},
		{git.PullRefusal{Reason: git.PullRemoteWithoutRef, NamedRemote: "mirror"}, []string{"mirror"}},
		{git.PullRefusal{Reason: git.PullSeveralBranches, Upstream: upstream}, nil},
		{git.PullRefusal{Reason: git.PullBranchesDiverged, Upstream: upstream}, nil},
	} {
		got := answer(wire.ApiErrorCodeGitPullFailed, &tc.refusal)
		if other, taken := seen[got]; taken {
			t.Errorf("%s has the same answer as %s: %s", tc.refusal.Reason, other, got)
		}
		seen[got] = tc.refusal.Reason
		for _, name := range tc.names {
			if !strings.Contains(got, name) {
				t.Errorf("%s does not name %s: %s", tc.refusal.Reason, name, got)
			}
		}
	}
}

// refusalAnswers returns what a person reads when a change ends with an error.
func refusalAnswers(t *testing.T) func(wire.ApiErrorCode, error) string {
	t.Helper()
	cfg, err := usernotice.LoadNoticeDir(filepath.Join("..", "..", "..", "config", "packs", "painted-wolf", "platform", "host", "user-notices"))
	testutil.FailErr(t, "load notices", err)
	h := &Handler{responses: &httpio.Responder{Logger: slog.Default(), Notices: usernotice.NewCatalog(cfg)}}
	return func(code wire.ApiErrorCode, err error) string {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/projects/p/git/repos/r/change", nil)
		h.writeMutationGuardOrCommandError(w, req, code, "", err)
		var body wire.ErrorResponse
		testutil.FailErr(t, "decode the answer", json.Unmarshal(w.Body.Bytes(), &body))
		return body.Message + " " + body.SuggestedAction
	}
}

// Every change that can meet an ignored file tells the person which one.
func TestAnIgnoredFileInTheWayReachesThePerson(t *testing.T) {
	answer := refusalAnswers(t)
	for _, code := range []wire.ApiErrorCode{
		wire.ApiErrorCodeGitCheckoutFailed, wire.ApiErrorCodeGitPullFailed,
		wire.ApiErrorCodeGitStashFailed, wire.ApiErrorCodeGitDiscardFailed,
	} {
		got := answer(code, &git.OperationError{Reason: git.ReasonIgnoredFilesInTheWay, Paths: []string{"conf/.env"}})
		if !strings.Contains(got, "conf/.env") {
			t.Errorf("%s does not name the file: %s", code, got)
		}
	}
}

func TestALockedIndexNamesItsLockFile(t *testing.T) {
	const lock = "/work/project/.git/index.lock"
	if got := refusalAnswers(t)(wire.ApiErrorCodeGitCommitFailed, &git.IndexLockedError{LockFile: lock}); !strings.Contains(got, lock) {
		t.Errorf("the answer does not name the lock file: %s", got)
	}
	unfinished := &git.IndexLockedError{LockFile: lock, Unfinished: 4711}
	if got := refusalAnswers(t)(wire.ApiErrorCodeGitCommitFailed, unfinished); !strings.Contains(got, "4711") || strings.Contains(got, lock) {
		t.Errorf("the answer does not name the Git that still runs, or tells to delete its lock: %s", got)
	}
}

// Every change that needs large files renders the structured large-files notice
// through the real user-notice catalog rather than raw fallback prose.
func TestLargeFilesUnavailableReachesThePerson(t *testing.T) {
	answer := refusalAnswers(t)
	largeErr := &git.LargeFilesError{Paths: []string{"asset.bin"}, Output: "remote down"}
	for _, code := range []wire.ApiErrorCode{
		wire.ApiErrorCodeGitCheckoutFailed, wire.ApiErrorCodeGitPullFailed,
		wire.ApiErrorCodeGitStashFailed, wire.ApiErrorCodeGitDiscardFailed,
	} {
		got := answer(code, largeErr)
		if !strings.Contains(got, "Large files") || !strings.Contains(got, "Nothing was changed") {
			t.Errorf("%s did not render the large-files notice: %s", code, got)
		}
	}
	cfg, err := usernotice.LoadNoticeDir(filepath.Join("..", "..", "..", "config", "packs", "painted-wolf", "platform", "host", "user-notices"))
	testutil.FailErr(t, "load notices", err)
	h := &Handler{responses: &httpio.Responder{Logger: slog.Default(), Notices: usernotice.NewCatalog(cfg)}}
	w := httptest.NewRecorder()
	h.writeLandBlocked(w, "main", reasonLargeFilesUnavailable, landBlockedFacts{})
	var body wire.ErrorResponse
	testutil.FailErr(t, "decode land blocked", json.Unmarshal(w.Body.Bytes(), &body))
	if !strings.Contains(body.Message, "Large files") || !strings.Contains(body.SuggestedAction, "remote") {
		t.Errorf("worktree_land_blocked did not render the large-files notice: %q / %q", body.Message, body.SuggestedAction)
	}
}
