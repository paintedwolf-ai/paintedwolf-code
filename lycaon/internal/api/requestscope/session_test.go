package requestscope

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type fakeRequestSessions struct {
	sessions map[string]*wire.Session
	bindings map[string]*store.WorktreeBinding
}

func (f fakeRequestSessions) Get(_ context.Context, id string) (*wire.Session, error) {
	s, ok := f.sessions[id]
	if !ok {
		return nil, store.ErrSessionNotFound
	}
	return s, nil
}

func (f fakeRequestSessions) GetWorktreeBinding(_ context.Context, id string) (*store.WorktreeBinding, bool, error) {
	b, ok := f.bindings[id]
	return b, ok, nil
}

func (f fakeRequestSessions) ResolveEffectiveMode(_ context.Context, _ string) (store.RootAuthority, error) {
	return store.RootAuthority{}, nil
}

func gitRun(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Test",
		"GIT_AUTHOR_EMAIL=test@example.com",
		"GIT_COMMITTER_NAME=Test",
		"GIT_COMMITTER_EMAIL=test@example.com",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func TestSessionProjectForRequestHonorsCheckoutTargetProject(t *testing.T) {
	t.Parallel()
	mainDir := filepath.Join(t.TempDir(), "main")
	if err := os.MkdirAll(mainDir, 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	gitRun(t, mainDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(mainDir, "a.txt"), []byte("main\n"), 0o600); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	gitRun(t, mainDir, "add", "a.txt")
	gitRun(t, mainDir, "commit", "-m", "init")

	wtDir := filepath.Join(t.TempDir(), "linked")
	gitRun(t, mainDir, "worktree", "add", "-b", "feature", wtDir)

	p := &project.Project{
		ID:    "proj-1",
		Roots: []project.Root{{ID: "root-1", ProjectID: "proj-1", Path: mainDir, IsPrimary: true, Kind: project.RootKindAttached}},
	}
	sessions := fakeRequestSessions{
		sessions: map[string]*wire.Session{"sess-1": {ID: "sess-1", ProjectID: "proj-1"}},
		bindings: map[string]*store.WorktreeBinding{
			"sess-1": {
				WorktreeID:   "11111111-1111-4111-8111-111111111111",
				SessionID:    "sess-1",
				ProjectID:    "proj-1",
				Toplevel:     mainDir,
				WorktreePath: wtDir,
				Branch:       "feature",
			},
		},
	}

	req := httptest.NewRequest(http.MethodGet, "/v1/projects/proj-1/source?session_id=sess-1&checkout_target=project", nil)
	rec := httptest.NewRecorder()
	scoped, ok := SessionProjectForRequest(sessions, &httpio.Responder{}, rec, req, p)
	if !ok {
		t.Fatalf("SessionProjectForRequest failed: status=%d body=%s", rec.Code, rec.Body.String())
	}
	if scoped.Project.Roots[0].Path != mainDir {
		t.Fatalf("checkout_target=project resolved root path %q, want main checkout %q", scoped.Project.Roots[0].Path, mainDir)
	}
}

func TestMutationProjectForRequestRequiresExplicitTargetAndIgnoresChatBinding(t *testing.T) {
	t.Parallel()
	mainDir := filepath.Join(t.TempDir(), "main")
	if err := os.MkdirAll(mainDir, 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	gitRun(t, mainDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(mainDir, "a.txt"), []byte("main\n"), 0o600); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	gitRun(t, mainDir, "add", "a.txt")
	gitRun(t, mainDir, "commit", "-m", "init")

	wtDir := filepath.Join(t.TempDir(), "linked")
	gitRun(t, mainDir, "worktree", "add", "-b", "feature", wtDir)

	p := &project.Project{
		ID:    "proj-1",
		Roots: []project.Root{{ID: "root-1", ProjectID: "proj-1", Path: mainDir, IsPrimary: true, Kind: project.RootKindAttached}},
	}
	sessions := fakeRequestSessions{
		sessions: map[string]*wire.Session{"sess-1": {ID: "sess-1", ProjectID: "proj-1"}},
		bindings: map[string]*store.WorktreeBinding{
			"sess-1": {
				WorktreeID:   "11111111-1111-4111-8111-111111111111",
				SessionID:    "sess-1",
				ProjectID:    "proj-1",
				Toplevel:     mainDir,
				WorktreePath: wtDir,
				Branch:       "feature",
			},
		},
	}

	// 1. Silence (neither worktree_id nor checkout_target=project) is refused.
	reqMissing := httptest.NewRequest(http.MethodPut, "/v1/projects/proj-1/source?session_id=sess-1", nil)
	recMissing := httptest.NewRecorder()
	if _, ok := MutationProjectForRequest(sessions, &httpio.Responder{}, recMissing, reqMissing, p); ok {
		t.Fatalf("MutationProjectForRequest accepted write without checkout target")
	}
	if recMissing.Code != http.StatusBadRequest {
		t.Fatalf("missing checkout target status = %d, want 400; body=%s", recMissing.Code, recMissing.Body.String())
	}

	// 2. checkout_target=session is refused as invalid query param.
	reqInvalid := httptest.NewRequest(http.MethodPut, "/v1/projects/proj-1/source?session_id=sess-1&checkout_target=session", nil)
	recInvalid := httptest.NewRecorder()
	if _, ok := MutationProjectForRequest(sessions, &httpio.Responder{}, recInvalid, reqInvalid, p); ok {
		t.Fatalf("MutationProjectForRequest accepted checkout_target=session")
	}
	if recInvalid.Code != http.StatusBadRequest {
		t.Fatalf("invalid checkout_target status = %d, want 400; body=%s", recInvalid.Code, recInvalid.Body.String())
	}

	// 3. checkout_target=project succeeds and targets main checkout despite bound chat.
	reqProject := httptest.NewRequest(http.MethodPut, "/v1/projects/proj-1/source?session_id=sess-1&checkout_target=project", nil)
	recProject := httptest.NewRecorder()
	resolved, ok := MutationProjectForRequest(sessions, &httpio.Responder{}, recProject, reqProject, p)
	if !ok {
		t.Fatalf("MutationProjectForRequest(checkout_target=project) failed: status=%d body=%s", recProject.Code, recProject.Body.String())
	}
	if resolved.Roots[0].Path != mainDir {
		t.Fatalf("MutationProjectForRequest(checkout_target=project) path = %q, want %q", resolved.Roots[0].Path, mainDir)
	}
}

func TestConflictingWorktreeAndCheckoutTargetRejectedForReadAndWrite(t *testing.T) {
	t.Parallel()
	p := &project.Project{
		ID:    "proj-1",
		Roots: []project.Root{{ID: "root-1", ProjectID: "proj-1", Path: t.TempDir(), IsPrimary: true, Kind: project.RootKindAttached}},
	}
	sessions := fakeRequestSessions{sessions: map[string]*wire.Session{}, bindings: map[string]*store.WorktreeBinding{}}
	url := "/v1/projects/proj-1/source?worktree_id=11111111-1111-4111-8111-111111111111&checkout_target=project"

	recRead := httptest.NewRecorder()
	if _, ok := SessionProjectForRequest(sessions, &httpio.Responder{}, recRead, httptest.NewRequest(http.MethodGet, url, nil), p); ok {
		t.Fatalf("SessionProjectForRequest accepted both worktree_id and checkout_target=project")
	}
	if recRead.Code != http.StatusBadRequest {
		t.Fatalf("read conflict status = %d, want 400; body=%s", recRead.Code, recRead.Body.String())
	}

	recWrite := httptest.NewRecorder()
	if _, ok := MutationProjectForRequest(sessions, &httpio.Responder{}, recWrite, httptest.NewRequest(http.MethodPut, url, nil), p); ok {
		t.Fatalf("MutationProjectForRequest accepted both worktree_id and checkout_target=project")
	}
	if recWrite.Code != http.StatusBadRequest {
		t.Fatalf("write conflict status = %d, want 400; body=%s", recWrite.Code, recWrite.Body.String())
	}
}
