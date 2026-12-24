package contractfixture

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	hostapi "github.com/lycaon/lycaon/internal/api"
	"github.com/lycaon/lycaon/internal/board"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/testutil/llmtest"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func ActiveRepoID(t *testing.T, srv *hostapi.Server, projectID string) string {
	t.Helper()
	view := GitReposViaAPI(t, srv, projectID, "")
	if view.ActiveRepoID == "" {
		t.Fatalf("expected active_repo_id, got %#v", view)
	}
	return view.ActiveRepoID
}

func GitRepoURL(projectID, repoID, action string) string {
	return GitReposURL(projectID) + "/" + repoID + "/" + action
}

func GitReposURL(projectID string) string {
	return "/v1/projects/" + projectID + "/git/repos"
}

func GitReposViaAPI(t *testing.T, srv *hostapi.Server, projectID, sessionID string) wire.GitReposView {
	t.Helper()
	url := GitReposURL(projectID)
	if sessionID != "" {
		url += "?session_id=" + sessionID
	}
	req := NewAuthedRequest(http.MethodGet, url, nil)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("git repos = %d body = %s", w.Code, w.Body.String())
	}
	var view wire.GitReposView
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode repos: %v", err)
	}
	return view
}

// gitStatusSnapshot joins one status generation with its changed files.

type GitStatusSnapshot struct {
	wire.GitStatusSummary
	Files []wire.GitFileEntry
}

func GitStatusViaAPI(t *testing.T, srv *hostapi.Server, projectID, repoID string, sessionIDs ...string) GitStatusSnapshot {
	t.Helper()
	sessionID := ""
	if len(sessionIDs) > 0 {
		sessionID = sessionIDs[0]
	}
	// Readiness waits on the host's refresh within the test's own deadline; a fixed
	// wall-clock bound fails on loaded runners before the first status lands.
	var snapshot GitStatusSnapshot
	testutil.WaitFor(t, "git status is served", func() bool {
		published, ok := readGitStatus(t, srv, projectID, repoID, sessionID)
		if !ok || published.Refreshing {
			return false
		}
		snapshot = published
		return true
	})
	return snapshot
}

// GitStatusPublishedWhen waits for a published status snapshot, refreshing or
// not, that satisfies want. A caller names the facts it needs instead of
// waiting for the cache to report itself fresh.
func GitStatusPublishedWhen(t *testing.T, srv *hostapi.Server, projectID, repoID, sessionID, step string, want func(GitStatusSnapshot) bool) GitStatusSnapshot {
	t.Helper()
	var snapshot GitStatusSnapshot
	testutil.WaitFor(t, step, func() bool {
		published, ok := readGitStatus(t, srv, projectID, repoID, sessionID)
		if !ok || !want(published) {
			return false
		}
		snapshot = published
		return true
	})
	return snapshot
}

// readGitStatus reads the newest published status generation and its changed
// files. It reports false while no snapshot exists or when a newer generation
// lands between the two reads.
func readGitStatus(t *testing.T, srv *hostapi.Server, projectID, repoID, sessionID string) (GitStatusSnapshot, bool) {
	t.Helper()
	statusURL := GitRepoURL(projectID, repoID, "status")
	lens := ""
	if sessionID != "" {
		statusURL += "?session_id=" + sessionID
		lens = "&session_id=" + sessionID
	}
	req := NewAuthedRequest(http.MethodGet, statusURL, nil)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	if w.Code != http.StatusOK && w.Code != http.StatusAccepted {
		t.Fatalf("git status = %d body = %s", w.Code, w.Body.String())
	}
	if w.Code == http.StatusAccepted {
		return GitStatusSnapshot{}, false
	}
	var summary wire.GitStatusSummary
	if err := json.Unmarshal(w.Body.Bytes(), &summary); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	changesReq := NewAuthedRequest(http.MethodGet,
		fmt.Sprintf("%s?revision=%d&limit=500%s", GitRepoURL(projectID, repoID, "changes"), summary.Revision, lens), nil)
	changesW := httptest.NewRecorder()
	srv.ServeHTTP(changesW, changesReq)
	if changesW.Code == http.StatusAccepted {
		return GitStatusSnapshot{}, false
	}
	if changesW.Code != http.StatusOK {
		var refusal wire.ErrorResponse
		if json.Unmarshal(changesW.Body.Bytes(), &refusal) == nil && refusal.Code == wire.ApiErrorCodeCursorGenerationExpired {
			return GitStatusSnapshot{}, false
		}
		t.Fatalf("git changes = %d body = %s", changesW.Code, changesW.Body.String())
	}
	var changes wire.GitChangesPage
	if err := json.Unmarshal(changesW.Body.Bytes(), &changes); err != nil {
		t.Fatalf("decode changes: %v", err)
	}
	if changes.Revision != summary.Revision {
		return GitStatusSnapshot{}, false
	}
	return GitStatusSnapshot{GitStatusSummary: summary, Files: changes.Files}, true
}

func InitCommittedRepo(t *testing.T) (string, func(args ...string)) {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		gittest.Run(t, dir, args...)
	}
	gittest.Init(t, dir)
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("hello\n"), 0o600); err != nil {
		t.Fatalf("write README: %v", err)
	}
	run("add", "README.md")
	run("commit", "-m", "init")
	return dir, run
}

func InitDirtyRepo(t *testing.T) string {
	t.Helper()
	dir, _ := InitCommittedRepo(t)
	if err := os.WriteFile(filepath.Join(dir, "README.md"), []byte("changed\n"), 0o600); err != nil {
		t.Fatalf("modify README: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "new.txt"), []byte("new\n"), 0o600); err != nil {
		t.Fatalf("write new.txt: %v", err)
	}
	return dir
}

func NewGitBoard() *board.SnapshotBuilder {
	manager := git.NewManager()
	return &board.SnapshotBuilder{Git: manager, StatusCache: git.NewStatusCache(manager)}
}

func NewGitServer(t *testing.T, sessions *store.Repositories, reg project.Registry, opts ...TestDeps) *hostapi.Server {
	t.Helper()
	deps := hostapi.Dependencies{Core: hostapi.CoreDependencies{
		Database: sessions.DB(), Store: sessions, Projects: reg}, Workflow: hostapi.WorkflowDependencies{
		Board: NewGitBoard(), RepoSetCache: git.NewRepoSetCache(git.DefaultStatusCacheTTL)}}
	for _, opt := range opts {
		opt(&deps)
	}
	srv := hostapi.NewServer(RequiredTestDeps(t, deps), nil, hostapi.TestAPIToken)
	StopBackgroundOnCleanup(t, srv)
	return srv
}

func NewGitTestServer(t *testing.T, opts ...TestDeps) (*hostapi.Server, string) {
	t.Helper()
	dir := InitDirtyRepo(t)
	sessions := storetest.New(t)
	reg := project.NewSQLRegistry(sessions.DB())
	p, err := projecttest.CreateWithRoot(t.Context(), reg, dir)
	testutil.FailErr(t, "reg.Open", err)

	drafter := func(d *hostapi.Dependencies) {
		d.Providers.CommitDrafter = llmtest.Summarizer{Structured: compaction.SummaryFormatRequested, Text: "feat: drafted subject"}
	}
	srv := NewGitServer(t, sessions, reg, append([]TestDeps{drafter}, opts...)...)
	return srv, p.ID
}

func PostGitJSON(t *testing.T, srv *hostapi.Server, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := NewAuthedRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	return w
}

// ReviewGitDiscardViaAPI reads what a discard would take away. The query names
// a worktree or is empty.
func ReviewGitDiscardViaAPI(t *testing.T, srv *hostapi.Server, projectID, repoID, query string) wire.GitDiscardReview {
	t.Helper()
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, NewAuthedRequest(http.MethodGet, GitRepoURL(projectID, repoID, "discard")+"?"+query, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("git discard review = %d body = %s", w.Code, w.Body.String())
	}
	var review wire.GitDiscardReview
	testutil.FailErr(t, "decode discard review", json.Unmarshal(w.Body.Bytes(), &review))
	return review
}

// DiscardGitViaAPI discards the work as it is now, as a person who confirms at once.
func DiscardGitViaAPI(t *testing.T, srv *hostapi.Server, projectID, repoID, query string) *httptest.ResponseRecorder {
	t.Helper()
	review := ReviewGitDiscardViaAPI(t, srv, projectID, repoID, query)
	return PostGitJSON(t, srv, GitRepoURL(projectID, repoID, "discard")+"?"+query+"&expected_version="+review.Version, `{}`)
}
