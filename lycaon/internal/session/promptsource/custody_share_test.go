package promptsource

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/projectroot"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type attachedFolders evidence.CitationRoots

func (f attachedFolders) CitationRoots(_ context.Context, sess *api.Session) (evidence.CitationRoots, error) {
	roots := evidence.CitationRoots(f)
	for _, root := range f.Roots {
		if root.ID == sess.WorkspaceRootID {
			roots.ActiveRootID, roots.ProjectDir = root.ID, root.Path
		}
	}
	return roots, nil
}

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
			"worker": {ID: "worker", ParentSessionID: "chat", RootSessionID: "chat"},
		},
		committed: map[string][]evidence.ProgramHTTPProvenance{},
	}
	dir := t.TempDir()
	m := &Tools{SessionStore: repo, EvidenceStore: repo, Folders: attachedFolders{ProjectDir: dir}}
	if err := os.MkdirAll(filepath.Join(dir, "out"), 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "out", "data.json"), []byte("{}"), 0o600); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	args := map[string]any{"url": "https://api.example.test/data", "response_path": "out/data.json"}
	result := `{"status":200,"response_path":"out/data.json","written":true}`

	if err := m.shareCustodyWithChat(t.Context(), "worker", evidence.CitationRoots{ProjectDir: dir}, projectroot.SessionAreas{}, "http_request", args, evidence.ToolOutput{Body: result}, evidence.Origin{}); err != nil {
		testutil.FailErr(t, "m.shareCustodyWithChat failed", err)
	}
	got := repo.committed["chat"]
	want := evidence.ProgramHTTPProvenance{Origins: []evidence.FileOrigin{{File: evidence.FileInRoot("", "out/data.json"), External: true, URLs: []string{"https://api.example.test/data"}}}}
	if len(got) != 1 || !reflect.DeepEqual(got[0], want) {
		t.Fatalf("chat custody = %+v", got)
	}

	if err := m.shareCustodyWithChat(t.Context(), "chat", evidence.CitationRoots{ProjectDir: dir}, projectroot.SessionAreas{}, "http_request", args, evidence.ToolOutput{Body: result}, evidence.Origin{}); err != nil {
		testutil.FailErr(t, "m.shareCustodyWithChat failed", err)
	}
	if err := m.shareCustodyWithChat(t.Context(), "worker", evidence.CitationRoots{ProjectDir: dir}, projectroot.SessionAreas{}, "read", map[string]any{"path": "a.go"}, evidence.ToolOutput{Body: "package a"}, evidence.Origin{}); err != nil {
		testutil.FailErr(t, "m.shareCustodyWithChat failed", err)
	}
	if len(repo.committed["chat"]) != 1 {
		t.Fatalf("shared custody that was not a worker's external write: %+v", repo.committed["chat"])
	}
}

func TestWorkerCustodyWithoutAddressIsSharedAsExternal(t *testing.T) {
	repo := &custodyRepo{
		sessions: map[string]*api.Session{
			"chat":   {ID: "chat"},
			"worker": {ID: "worker", ParentSessionID: "chat", RootSessionID: "chat"},
		},
		committed: map[string][]evidence.ProgramHTTPProvenance{},
	}
	dir := t.TempDir()
	m := &Tools{SessionStore: repo, EvidenceStore: repo, Folders: attachedFolders{ProjectDir: dir}}
	if err := os.MkdirAll(filepath.Join(dir, "out"), 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "out", "anon.json"), []byte("{}"), 0o600); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	args := map[string]any{"dest": "out/anon.json"}
	result := `{"saved":true}`

	if err := m.shareCustodyWithChat(t.Context(), "worker", evidence.CitationRoots{ProjectDir: dir}, projectroot.SessionAreas{}, "fetch_url", args, evidence.ToolOutput{Body: result}, evidence.Origin{}); err != nil {
		testutil.FailErr(t, "m.shareCustodyWithChat failed", err)
	}
	got := repo.committed["chat"]
	want := evidence.ProgramHTTPProvenance{Origins: []evidence.FileOrigin{{File: evidence.FileInRoot("", "out/anon.json"), External: true, URLs: []string{}}}}
	if len(got) != 1 || !reflect.DeepEqual(got[0], want) {
		t.Fatalf("chat custody without URL = %+v, want %+v", got, want)
	}
}

// A worker's download is external for the chat in whichever attached folder it was
// saved and however its path was written, also in a linked checkout. The file of
// the same name in the other folder is not.
func TestWorkerDownloadIsExternalInEveryAttachedFolder(t *testing.T) {
	for _, checkout := range []string{"project", "linked"} {
		t.Run(checkout, func(t *testing.T) {
			base := t.TempDir()
			database := testdbfixture.OpenPath(t, filepath.Join(base, "downloads.db"))
			var folders attachedFolders
			dirs := map[string]string{}
			for _, name := range []string{"app", "vendor"} {
				attached := filepath.Join(base, "project", name)
				dirs[name] = filepath.Join(base, checkout, name)
				testutil.FailErr(t, "create attached folder", os.MkdirAll(attached, 0o755))
				testutil.FailErr(t, "create working folder", os.MkdirAll(dirs[name], 0o755))
				id := testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, name, attached)
				folders.Roots = append(folders.Roots, projectroot.RootRef{ID: id, Label: name, Path: dirs[name], IsPrimary: name == "app"})
			}
			sessions := sessionstore.NewSQL(database)
			sessions.SetDataDir(base)
			m := &Tools{SessionStore: sessions.Sessions, EvidenceStore: sessions.Evidence, Folders: folders}
			for _, tc := range []struct{ worksIn, name, written, savedIn string }{
				{"app", "bare", "bare", "app"},
				{"app", "labeled", "@vendor/labeled", "vendor"},
				{"app", "absolute", filepath.Join(dirs["vendor"], "absolute"), "vendor"},
				{"vendor", "bare-there", "bare-there", "vendor"},
				{"vendor", "labeled-back", "@app/labeled-back", "app"},
				{"vendor", "absolute-back", filepath.Join(dirs["app"], "absolute-back"), "app"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					chat, err := sessions.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
					testutil.FailErr(t, "create chat", err)
					worker, err := sessions.Sessions.CreateChild(t.Context(), chat, api.SpawnChildRequest{AgentType: "implementer"})
					testutil.FailErr(t, "create worker", err)
					worker.WorkspaceRootID = tc.worksIn
					roots, err := folders.CitationRoots(t.Context(), worker)
					testutil.FailErr(t, "worker folders", err)
					testutil.FailErr(t, "share the download", m.shareCustodyWithChat(t.Context(), worker.ID, roots, projectroot.SessionAreas{}, "fetch_url",
						map[string]any{"url": "https://downloads.example/data", "dest": tc.written}, evidence.ToolOutput{Body: `{"saved":true}`}, evidence.Origin{}))
					for folder := range dirs {
						held, err := sessions.Evidence.ExternalCustody(t.Context(), chat.ID, "")
						testutil.FailErr(t, "look up the file", err)
						got := held.Of(evidence.FileInRoot(folder, tc.name), nil)
						if got.Held != (folder == tc.savedIn) {
							t.Errorf("%s written by a worker in %s: external in %s = %v", tc.written, tc.worksIn, folder, got.Held)
						}
					}
				})
			}
		})
	}
}
