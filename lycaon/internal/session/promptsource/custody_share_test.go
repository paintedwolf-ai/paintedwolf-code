package promptsource

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/project"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type custodyRepo struct {
	Sessions
	Evidence
	sessions  map[string]*api.Session
	committed map[string][]evidence.ProgramHTTPProvenance
}

func (r *custodyRepo) Get(_ context.Context, id string) (*api.Session, error) {
	return r.sessions[id], nil
}

func (r *custodyRepo) CommitProgramHTTPProvenance(_ context.Context, target evidence.ProgramProvenanceTarget, prov evidence.ProgramHTTPProvenance) (string, error) {
	r.committed[target.SessionID] = append(r.committed[target.SessionID], prov)
	return "http_response#1", nil
}

// A worker's response saved to a workspace file is custody the chat holds
// too, so the chat reading that file later knows its origin. The chat's own
// results and results without external custody share nothing.
func TestWorkerCustodyIsSharedWithTheChat(t *testing.T) {
	repo := &custodyRepo{
		sessions: map[string]*api.Session{
			"chat":   {ID: "chat"},
			"worker": {ID: "worker", ParentSessionID: "chat"},
		},
		committed: map[string][]evidence.ProgramHTTPProvenance{},
	}
	m := &Tools{SessionStore: repo, EvidenceStore: repo}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "out"), 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "out", "data.json"), []byte("{}"), 0o600); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	args := map[string]any{"url": "https://api.example.test/data", "response_path": "out/data.json"}
	result := `{"status":200,"response_path":"out/data.json","written":true}`

	if err := m.shareCustodyWithChat(t.Context(), "worker", dir, "http_request", args, result); err != nil {
		testutil.FailErr(t, "m.shareCustodyWithChat failed", err)
	}
	got := repo.committed["chat"]
	if len(got) != 1 || got[0].UntrustedContent || !slices.Contains(got[0].CustodyPaths, "out/data.json") || !slices.Contains(got[0].ObservedURLs, "https://api.example.test/data") {
		t.Fatalf("chat custody = %+v", got)
	}

	if err := m.shareCustodyWithChat(t.Context(), "chat", dir, "http_request", args, result); err != nil {
		testutil.FailErr(t, "m.shareCustodyWithChat failed", err)
	}
	if err := m.shareCustodyWithChat(t.Context(), "worker", dir, "read", map[string]any{"path": "a.go"}, "package a"); err != nil {
		testutil.FailErr(t, "m.shareCustodyWithChat failed", err)
	}
	if len(repo.committed["chat"]) != 1 {
		t.Fatalf("shared custody that was not a worker's external write: %+v", repo.committed["chat"])
	}
}

// A worker in another folder of the project than its chat saves pages with a tool
// and with a command, and so does the chat. Each finds the other's pages where they
// are, and does not take its own files of the same names for them.
func TestSavedPagesStayInTheirFolder(t *testing.T) {
	base := t.TempDir()
	database := testdbfixture.OpenPath(t, filepath.Join(base, "folders.db"))
	dirs := map[string]string{}
	for _, folder := range []string{"app", "vendor"} {
		dirs[folder] = filepath.Join(base, folder)
		testutil.FailErr(t, "create folder", os.MkdirAll(dirs[folder], 0o755))
		testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, folder, dirs[folder])
	}
	sessions := sessionstore.NewSQL(database)
	sessions.SetDataDir(base)
	chat, err := sessions.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create chat", err)
	worker, err := sessions.Sessions.CreateChild(t.Context(), chat, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create worker", err)
	_, err = database.ExecContext(t.Context(), `UPDATE sessions SET workspace_root_id = 'vendor' WHERE id = ?`, worker.ID)
	testutil.FailErr(t, "move the worker to its folder", err)

	scope := sessionscope.New(sessions.Sessions)
	scope.SetProjects(project.NewSQLRegistry(database))
	m := &Tools{SessionStore: sessions.Sessions, EvidenceStore: sessions.Evidence, Workspace: scope}
	const url = "https://downloads.example/page"
	outside := filepath.Join(dirs["app"], "absolute.txt")
	for _, path := range []string{"tool.txt", outside} {
		testutil.FailErr(t, "save a page with a tool", m.shareCustodyWithChat(t.Context(), worker.ID, dirs["vendor"], "http_request",
			map[string]any{"url": url, "response_path": path}, `{"status":200,"written":true}`))
	}
	save := func(target evidence.ProgramProvenanceTarget, path string) {
		t.Helper()
		_, err := sessions.Evidence.CommitProgramHTTPProvenance(t.Context(), target,
			evidence.ProgramHTTPProvenance{ProgramID: "program-" + path, ObservedURLs: []string{url}, CustodyPaths: []string{path}})
		testutil.FailErr(t, "save a page with a command", err)
	}
	fromChat := evidence.ProgramProvenanceTarget{SessionID: chat.ID, ProjectDir: dirs["app"]}
	fromWorker := evidence.ProgramProvenanceTarget{SessionID: worker.ID, ChatSessionID: chat.ID, ProjectDir: dirs["vendor"]}
	save(fromWorker, "command.txt")
	save(fromChat, "chat.txt")

	for name, lookup := range map[string]struct {
		from evidence.ProgramProvenanceTarget
		want map[string]bool
	}{
		"chat": {fromChat, map[string]bool{
			"@vendor/tool.txt": true, "@vendor/command.txt": true, "tool.txt": false, "command.txt": false, "absolute.txt": true, "chat.txt": true,
		}},
		"worker": {fromWorker, map[string]bool{
			"tool.txt": true, "command.txt": true, "@app/chat.txt": true, "chat.txt": false, outside: true, "absolute.txt": false,
		}},
	} {
		for path, want := range lookup.want {
			got, err := sessions.Evidence.ExternalCustodyForPaths(t.Context(), lookup.from, []string{path})
			testutil.FailErr(t, "look up "+path, err)
			if got.Held != want {
				t.Errorf("the %s finds %s external: %v, want %v", name, path, got.Held, want)
			}
		}
	}
}
