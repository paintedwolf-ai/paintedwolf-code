package promptsource

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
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
			"worker": {ID: "worker", ParentSessionID: "chat", RootSessionID: "chat"},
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

	if err := m.shareCustodyWithChat(t.Context(), "worker", dir, "http_request", args, evidence.ToolOutput{Body: result}, evidence.Origin{}); err != nil {
		testutil.FailErr(t, "m.shareCustodyWithChat failed", err)
	}
	got := repo.committed["chat"]
	want := evidence.ProgramHTTPProvenance{Origins: []evidence.FileOrigin{{Path: "out/data.json", External: true, URLs: []string{"https://api.example.test/data"}}}}
	if len(got) != 1 || !reflect.DeepEqual(got[0], want) {
		t.Fatalf("chat custody = %+v", got)
	}

	if err := m.shareCustodyWithChat(t.Context(), "chat", dir, "http_request", args, evidence.ToolOutput{Body: result}, evidence.Origin{}); err != nil {
		testutil.FailErr(t, "m.shareCustodyWithChat failed", err)
	}
	if err := m.shareCustodyWithChat(t.Context(), "worker", dir, "read", map[string]any{"path": "a.go"}, evidence.ToolOutput{Body: "package a"}, evidence.Origin{}); err != nil {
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
	m := &Tools{SessionStore: repo, EvidenceStore: repo}
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "out"), 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "out", "anon.json"), []byte("{}"), 0o600); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	args := map[string]any{"dest": "out/anon.json"}
	result := `{"saved":true}`

	if err := m.shareCustodyWithChat(t.Context(), "worker", dir, "fetch_url", args, evidence.ToolOutput{Body: result}, evidence.Origin{}); err != nil {
		testutil.FailErr(t, "m.shareCustodyWithChat failed", err)
	}
	got := repo.committed["chat"]
	want := evidence.ProgramHTTPProvenance{Origins: []evidence.FileOrigin{{Path: "out/anon.json", External: true, URLs: []string{}}}}
	if len(got) != 1 || !reflect.DeepEqual(got[0], want) {
		t.Fatalf("chat custody without URL = %+v, want %+v", got, want)
	}
}
