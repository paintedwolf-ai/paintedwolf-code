package hostcontracts

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	hostapi "github.com/lycaon/lycaon/internal/api"
	"github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/checkpointrefs"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

// movedFolder is a folder with saved checkpoints that moves and leaves a link at
// its old path. A path is stored resolved, so the old one is attached before.
type movedFolder struct {
	sessions          *store.Repositories
	registry          project.Registry
	server            *hostapi.Server
	old, moved, other string
	files             string
}

func newMovedFolder(t *testing.T) *movedFolder {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve base", err)
	f := &movedFolder{old: filepath.Join(base, "old"), moved: filepath.Join(base, "moved"), other: filepath.Join(base, "other")}
	for _, dir := range []string{f.old, f.other} {
		testutil.FailErr(t, "create "+filepath.Base(dir), os.Mkdir(dir, 0o700))
	}
	dataDir := t.TempDir()
	f.files = filepath.Join(enginepaths.ProjectCheckpointDir(enginepaths.SessionCheckpointsRootUnder(dataDir), f.moved), "saved")
	testutil.FailErr(t, "create checkpoint folder", os.MkdirAll(filepath.Dir(f.files), 0o700))
	testutil.FailErr(t, "save checkpoint", os.WriteFile(f.files, []byte("before"), 0o600))

	f.sessions = storetest.New(t)
	f.registry = project.NewSQLRegistry(f.sessions.DB())
	srv := hostapi.NewServer(contractfixture.RequiredTestDeps(t, hostapi.Dependencies{
		Core:    hostapi.CoreDependencies{Database: f.sessions.DB(), Store: f.sessions, Projects: f.registry},
		Storage: hostapi.StorageDependencies{DataDir: dataDir},
	}), nil, hostapi.TestAPIToken)
	contractfixture.StopBackgroundOnCleanup(t, srv)
	f.server = srv
	return f
}

func (f *movedFolder) move(t *testing.T) {
	t.Helper()
	testutil.FailErr(t, "move the folder", os.Rename(f.old, f.moved))
	testutil.FailErr(t, "link the old path", os.Symlink(f.moved, f.old))
}

// project attaches path beside a root of its own.
func (f *movedFolder) project(t *testing.T, name, path string) *project.Project {
	t.Helper()
	p, err := f.registry.Create(t.Context(), project.CreateParams{Name: name, Roots: []project.AttachRootParams{{Path: f.other}, {Path: path}}})
	testutil.FailErr(t, "create "+name, err)
	return p
}

func (f *movedFolder) detach(t *testing.T, p *project.Project, path string) {
	t.Helper()
	for _, root := range p.Roots {
		if root.Path != path {
			continue
		}
		rec := httptest.NewRecorder()
		f.server.ServeHTTP(rec, contractfixture.NewAuthedRequest(http.MethodDelete, "/v1/projects/"+p.ID+"/roots/"+root.ID, nil))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("detach = %d body = %s", rec.Code, rec.Body.String())
		}
		contractfixture.DrainBackground(t, f.server)
		return
	}
	t.Fatalf("project %s has no root %s", p.Name, path)
}

func (f *movedFolder) hasFiles() bool {
	_, err := os.Stat(f.files)
	return err == nil
}

// Two projects may reach one folder by two paths once it has moved behind a
// link. What it saved goes with the last project, what a path kept goes with
// the path.
func TestCheckpointsOfASharedFolderOutliveTheFirstDetach(t *testing.T) {
	f := newMovedFolder(t)
	first := f.project(t, "first", f.old)
	f.move(t)
	second := f.project(t, "second", f.moved)
	snapshots := func(path string) (count int) {
		t.Helper()
		key := fmt.Sprintf("%x", sha256.Sum256([]byte(path)))
		testutil.FailErr(t, "count snapshots", f.sessions.DB().QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM source_snapshot_heads WHERE roots_key = ?`, key).Scan(&count))
		return count
	}
	for _, path := range []string{f.old, f.moved} {
		key := fmt.Sprintf("%x", sha256.Sum256([]byte(path)))
		_, err := f.sessions.DB().ExecContext(t.Context(), `INSERT INTO source_snapshots(id, roots_key, merkle_sha256, file_count, total_bytes, created_ts)
			VALUES (?1, ?1, '', 0, 0, '2020-01-01T00:00:00Z')`, key)
		testutil.FailErr(t, "seed snapshot", err)
		_, err = f.sessions.DB().ExecContext(t.Context(), `INSERT INTO source_snapshot_heads(roots_key, snapshot_id, published_ts) VALUES (?1, ?1, '2020-01-01T00:00:00Z')`, key)
		testutil.FailErr(t, "seed snapshot head", err)
	}

	f.detach(t, second, f.moved)
	if !f.hasFiles() {
		t.Fatal("a folder that another project still has lost its checkpoints")
	}
	if gone, kept := snapshots(f.moved), snapshots(f.old); gone != 0 || kept != 1 {
		t.Fatalf("snapshots after the first detach: %d by the path nobody has, %d by the other", gone, kept)
	}
	f.detach(t, first, f.old)
	if f.hasFiles() {
		t.Fatal("checkpoints of a folder that no project has are still there")
	}
}

// Someone who follows a moved folder has it twice until they detach the old
// path. The new one keeps everything saved before.
func TestDetachingTheOldPathKeepsTheProjectsCheckpoints(t *testing.T) {
	f := newMovedFolder(t)
	p := f.project(t, "moved", f.old)
	f.move(t)
	change, err := f.registry.AttachRoot(t.Context(), p.ID, project.AttachRootParams{Path: f.moved})
	testutil.FailErr(t, "attach the new path", err)
	p = change.After
	testdbseed.InsertSession(t, f.sessions.DB(), "chat", p.ID)
	key := enginepaths.ProjectKey(f.moved)
	testutil.FailErr(t, "publish checkpoint", f.sessions.Checkpoints.PutCheckpoint(t.Context(), key, "chat", "message", "2020-01-01T00:00:00Z", "{}", nil))

	f.detach(t, p, f.old)
	_, err = f.sessions.Checkpoints.ReadCheckpoint(t.Context(), key, "chat", "message")
	testutil.FailErr(t, "read checkpoint after detaching the old path", err)
	if !f.hasFiles() {
		t.Fatal("the attached folder lost its checkpoint files")
	}
	f.detach(t, p, f.moved)
	if _, err = f.sessions.Checkpoints.ReadCheckpoint(t.Context(), key, "chat", "message"); !errors.Is(err, checkpointrefs.ErrMissing) || f.hasFiles() {
		t.Fatalf("a detached folder kept its checkpoints: %v", err)
	}
}
