package hostcontracts

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	hostapi "github.com/lycaon/lycaon/internal/api"
	"github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/scan"
	scancadence "github.com/lycaon/lycaon/internal/scan/cadence"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/checkpointrefs"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// movedFolder is a folder that moved behind a link, so that two paths name it.
type movedFolder struct {
	srv           *hostapi.Server
	sessions      *store.Repositories
	registry      *project.SQLRegistry
	scans         *scan.SQLStore
	oldPath, path string
	keep, dataDir string
	first         *project.Project
}

// newMovedFolder attaches the folder to a first project and then moves it.
func newMovedFolder(t *testing.T) *movedFolder {
	t.Helper()
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve base", err)
	f := &movedFolder{
		sessions: storetest.New(t), dataDir: t.TempDir(), keep: filepath.Join(base, "keep"),
		oldPath: filepath.Join(base, "work", "folder"), path: filepath.Join(base, "moved"),
	}
	for _, dir := range []string{f.oldPath, f.keep} {
		testutil.FailErr(t, "create folder", os.MkdirAll(dir, 0o700))
	}
	f.registry, f.scans = project.NewSQLRegistry(f.sessions.DB()), scan.NewSQLStore(f.sessions.DB())
	cadence := scancadence.New(f.scans, nil, nil, nil, scancfg.DefaultGatesConfig(), nil)
	cadence.InUse = project.FolderInUse(f.sessions.DB(), f.registry)
	f.srv = hostapi.NewServer(contractfixture.RequiredTestDeps(t, hostapi.Dependencies{
		Core:    hostapi.CoreDependencies{Database: f.sessions.DB(), Store: f.sessions, Projects: f.registry},
		Storage: hostapi.StorageDependencies{DataDir: f.dataDir},
		Scans:   hostapi.ScansDependencies{ScanCadence: cadence},
	}), nil, hostapi.TestAPIToken)
	contractfixture.StopBackgroundOnCleanup(t, f.srv)
	f.first = f.create(t, "first", f.oldPath)
	testutil.FailErr(t, "move folder", os.Rename(f.oldPath, f.path))
	testutil.FailErr(t, "link its old path", os.Symlink(f.path, f.oldPath))
	t.Cleanup(func() { repochange.CloseRoot(f.oldPath); repochange.CloseRoot(f.path); repochange.CloseRoot(f.keep) })
	return f
}

func (f *movedFolder) create(t *testing.T, name, path string) *project.Project {
	t.Helper()
	p, err := f.registry.Create(t.Context(), project.CreateParams{Name: name, Roots: []project.AttachRootParams{{Path: f.keep}, {Path: path}}})
	testutil.FailErr(t, "create "+name, err)
	return p
}

// saveState stores what the host keeps for the root at path, with p as the
// project that can rewind.
func (f *movedFolder) saveState(t *testing.T, p *project.Project, path string) (checkpoint func() (files, rewind bool), scans func() int) {
	t.Helper()
	files := enginepaths.ProjectCheckpointDir(enginepaths.SessionCheckpointsRootUnder(f.dataDir), path)
	testutil.FailErr(t, "save checkpoint files", os.MkdirAll(files, 0o700))
	session, err := f.sessions.Sessions.Create(t.Context(), wire.CreateSessionRequest{ProjectID: p.ID}, p.ID)
	testutil.FailErr(t, "create session", err)
	key := enginepaths.SavedRootKey(path)
	testutil.FailErr(t, "save checkpoint", f.sessions.Checkpoints.PutCheckpoint(t.Context(), key, session.ID, "anchor", "2026-01-01T00:00:00Z", "{}", nil))
	folder, now := fspath.CanonicalPath(path), time.Now().UTC()
	testutil.FailErr(t, "save scan demand", f.scans.Series.UpsertSeries(t.Context(), scan.SeriesRow{
		CanonicalPath: folder, ScannerID: "test-scanner", DesiredPaths: []string{"main.go"},
		DesiredTrigger: wire.ScanTriggerWriteBurst, DueAt: now, UpdatedAt: now,
	}))
	checkpoint = func() (bool, bool) {
		_, statErr := os.Stat(files)
		if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("read checkpoint files: %v", statErr)
		}
		_, readErr := f.sessions.Checkpoints.ReadCheckpoint(t.Context(), key, session.ID, "anchor")
		if readErr != nil && !errors.Is(readErr, checkpointrefs.ErrMissing) {
			t.Fatalf("read checkpoint: %v", readErr)
		}
		return statErr == nil, readErr == nil
	}
	return checkpoint, func() int {
		rows, err := f.scans.Series.ListSeriesForPath(t.Context(), folder)
		testutil.FailErr(t, "read scan demand", err)
		return len(rows)
	}
}

func (f *movedFolder) detach(t *testing.T, p *project.Project, path string) {
	t.Helper()
	current, err := f.registry.Get(t.Context(), p.ID)
	testutil.FailErr(t, "read project", err)
	for _, root := range current.Roots {
		if root.Path != path {
			continue
		}
		rec := httptest.NewRecorder()
		f.srv.ServeHTTP(rec, contractfixture.NewAuthedRequest(http.MethodDelete, "/v1/projects/"+p.ID+"/roots/"+root.ID, nil))
		if rec.Code != http.StatusNoContent {
			t.Fatalf("detach = %d body = %s", rec.Code, rec.Body.String())
		}
		contractfixture.DrainBackground(t, f.srv)
		return
	}
	t.Fatalf("project has no root at %s", path)
}

// The state of a folder goes with the last root that names it, whether the
// other root is in the same project or in another one.
func TestFolderStateOutlivesTheFirstOfTwoPaths(t *testing.T) {
	for name, attachSecond := range map[string]func(*testing.T, *movedFolder) *project.Project{
		"another project": func(t *testing.T, f *movedFolder) *project.Project { return f.create(t, "second", f.path) },
		"the same project": func(t *testing.T, f *movedFolder) *project.Project {
			_, err := f.registry.AttachRoot(t.Context(), f.first.ID, project.AttachRootParams{Path: f.path})
			testutil.FailErr(t, "attach new path", err)
			return f.first
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMovedFolder(t)
			second := attachSecond(t, f)
			checkpoint, scans := f.saveState(t, second, f.path)

			f.detach(t, f.first, f.oldPath)
			if files, rewind := checkpoint(); !files || !rewind || scans() != 1 {
				t.Fatalf("a folder that is still attached lost its state: files %v, rewind %v, scans %d", files, rewind, scans())
			}
			f.detach(t, second, f.path)
			if files, rewind := checkpoint(); files || rewind || scans() != 0 {
				t.Fatalf("a folder that nobody has kept its state: files %v, rewind %v, scans %d", files, rewind, scans())
			}
		})
	}
}

// A project that gives up one of two paths to a folder keeps what it saved under
// that path, also when another project puts a new folder there and leaves again.
func TestGivenUpPathKeepsWhatItsProjectSaved(t *testing.T) {
	f := newMovedFolder(t)
	_, err := f.registry.AttachRoot(t.Context(), f.first.ID, project.AttachRootParams{Path: f.path})
	testutil.FailErr(t, "attach new path", err)
	checkpoint, _ := f.saveState(t, f.first, f.oldPath)
	kept := func(when string) {
		t.Helper()
		if _, rewind := checkpoint(); !rewind {
			t.Fatalf("%s: the checkpoint is gone", when)
		}
	}
	f.detach(t, f.first, f.oldPath)
	kept("old path given up")
	testutil.FailErr(t, "remove link", os.Remove(f.oldPath))
	testutil.FailErr(t, "put a new folder there", os.Mkdir(f.oldPath, 0o700))
	other := f.create(t, "other", f.oldPath)
	other, err = f.registry.Get(t.Context(), other.ID)
	testutil.FailErr(t, "read project", err)
	f.detach(t, other, f.oldPath)
	kept("a new folder at the old path came and went")
}

// While a root cannot be read nobody knows which folder it names, so the folder
// keeps its state.
func TestUnreadableRootKeepsTheFolderItNames(t *testing.T) {
	f := newMovedFolder(t)
	second := f.create(t, "second", f.path)
	checkpoint, scans := f.saveState(t, f.first, f.path)
	parent := filepath.Dir(f.oldPath)
	readable := func() { testutil.FailErr(t, "allow reading", os.Chmod(parent, 0o700)) }
	t.Cleanup(readable)

	testutil.FailErr(t, "deny reading", os.Chmod(parent, 0))
	f.detach(t, second, f.path)
	readable()
	if files, rewind := checkpoint(); !files || !rewind || scans() != 1 {
		t.Fatalf("the folder of an unreadable root lost its state: files %v, rewind %v, scans %d", files, rewind, scans())
	}
	f.detach(t, f.first, f.oldPath)
	if files, rewind := checkpoint(); files || rewind || scans() != 0 {
		t.Fatalf("a folder that nobody has kept its state: files %v, rewind %v, scans %d", files, rewind, scans())
	}
}

// A root is stored with the letters somebody typed, and what it saved is found
// by them. Its folder may have another name on a disk that ignores case.
func TestRootTypedInOtherLettersGivesUpWhatItSaved(t *testing.T) {
	f := newMovedFolder(t)
	typed := testutil.FolderTypedInOtherLetters(t, filepath.Dir(f.path))
	p := f.create(t, "typed", typed)
	checkpoint, scans := f.saveState(t, p, typed)
	f.detach(t, p, typed)
	if files, rewind := checkpoint(); files || rewind || scans() != 0 {
		t.Fatalf("a detached root left its state: files %v, rewind %v, scans %d", files, rewind, scans())
	}
}

// Snapshots are kept by path. A path that no project stores any more gives them
// up, even though its folder is attached by another path.
func TestDetachedPathGivesUpItsOwnSnapshots(t *testing.T) {
	f := newMovedFolder(t)
	second := f.create(t, "second", f.path)
	heads := map[string]string{}
	for _, path := range []string{f.oldPath, f.path} {
		snapshot, err := f.srv.Sources.Workspace.SourceLedger.Snapshots.EnsurePath(t.Context(), path, sourcesnapshot.VerifyStat)
		testutil.FailErr(t, "publish snapshot", err)
		heads[path] = snapshot.ID
	}
	kept := func(path string) bool {
		t.Helper()
		var count int
		testutil.FailErr(t, "count snapshots", f.sessions.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM source_snapshot_heads WHERE snapshot_id = ?`, heads[path]).Scan(&count))
		return count > 0
	}
	f.detach(t, f.first, f.oldPath)
	if kept(f.oldPath) || !kept(f.path) {
		t.Fatalf("snapshots after the first detach: detached path %v, attached path %v", kept(f.oldPath), kept(f.path))
	}
	f.detach(t, second, f.path)
	if kept(f.path) {
		t.Fatal("the last path kept its snapshots")
	}
}
