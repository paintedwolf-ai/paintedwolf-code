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
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/scan"
	scancadence "github.com/lycaon/lycaon/internal/scan/cadence"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/checkpointrefs"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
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
	f.srv = hostapi.NewServer(contractfixture.RequiredTestDeps(t, hostapi.Dependencies{
		Core:    hostapi.CoreDependencies{Database: f.sessions.DB(), Store: f.sessions, Projects: f.registry},
		Storage: hostapi.StorageDependencies{DataDir: f.dataDir},
		Scans:   hostapi.ScansDependencies{ScanCadence: scancadence.New(f.scans, nil, nil, nil, scancfg.DefaultGatesConfig(), nil)},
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

// saveState stores what the host keeps by folder, with p as the project that
// can rewind.
func (f *movedFolder) saveState(t *testing.T, p *project.Project) (checkpoint func() (files, rewind bool), scans func() int) {
	t.Helper()
	files := enginepaths.ProjectCheckpointDir(enginepaths.SessionCheckpointsRootUnder(f.dataDir), f.path)
	testutil.FailErr(t, "save checkpoint files", os.MkdirAll(files, 0o700))
	session, err := f.sessions.Sessions.Create(t.Context(), wire.CreateSessionRequest{ProjectID: p.ID}, p.ID)
	testutil.FailErr(t, "create session", err)
	key := enginepaths.ProjectKey(f.path)
	testutil.FailErr(t, "save checkpoint", f.sessions.Checkpoints.PutCheckpoint(t.Context(), key, session.ID, "anchor", "2026-01-01T00:00:00Z", "{}", nil))
	f.demandScan(t, f.path)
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
		rows, err := f.scans.Series.ListSeriesForPath(t.Context(), f.path)
		testutil.FailErr(t, "read scan demand", err)
		return len(rows)
	}
}

func (f *movedFolder) demandScan(t *testing.T, folder string) {
	t.Helper()
	now := time.Now().UTC()
	testutil.FailErr(t, "save scan demand", f.scans.Series.UpsertSeries(t.Context(), scan.SeriesRow{
		CanonicalPath: folder, ScannerID: "test-scanner", DesiredPaths: []string{"main.go"},
		DesiredTrigger: wire.ScanTriggerWriteBurst, DueAt: now, UpdatedAt: now,
	}))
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
			checkpoint, scans := f.saveState(t, second)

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

// While a root cannot be read nobody knows which folder it names, so the folder
// keeps its state. The catalog still opens folders that no project attaches, and
// the host still starts while the scans of a saved draft are left over.
func TestUnreadableRootKeepsTheFolderItNames(t *testing.T) {
	f := newMovedFolder(t)
	second := f.create(t, "second", f.path)
	checkpoint, scans := f.saveState(t, f.first)
	parent := filepath.Dir(f.oldPath)
	readable := func() { testutil.FailErr(t, "allow reading", os.Chmod(parent, 0o700)) } //nolint:gosec // A folder needs its search bit.
	t.Cleanup(readable)

	testutil.FailErr(t, "deny reading", os.Chmod(parent, 0))
	f.detach(t, second, f.path)
	linked := t.TempDir()
	testutil.FailErr(t, "catalog linked worktree", sourcecatalog.Process().Directories.WarmNavigation(t.Context(), f.first.ID, sourcecatalog.Root{ID: "linked", Path: linked}))
	drafts, err := filepath.EvalSymlinks(f.dataDir)
	testutil.FailErr(t, "resolve data folder", err)
	f.demandScan(t, filepath.Join(enginepaths.DraftsRootUnder(drafts), "saved"))
	testutil.FailErr(t, "recover at startup", f.srv.Admin.Project.Promotion.RecoverPromotions(t.Context()))
	readable()
	if files, rewind := checkpoint(); !files || !rewind || scans() != 1 {
		t.Fatalf("the folder of an unreadable root lost its state: files %v, rewind %v, scans %d", files, rewind, scans())
	}
	f.detach(t, f.first, f.oldPath)
	if files, rewind := checkpoint(); files || rewind || scans() != 0 {
		t.Fatalf("a folder that nobody has kept its state: files %v, rewind %v, scans %d", files, rewind, scans())
	}
}

// Watches and snapshots are kept by path. A path that no project stores any more
// gives them up, even though its folder is attached by another path.
func TestDetachedPathGivesUpItsOwnWatchAndSnapshots(t *testing.T) {
	f := newMovedFolder(t)
	second := f.create(t, "second", f.path)
	heads := map[string]string{}
	for _, path := range []string{f.oldPath, f.path} {
		repochange.EnsureRoot(t.Context(), path)
		snapshot, err := f.srv.Sources.Workspace.SourceLedger.Snapshots.EnsurePath(t.Context(), path, sourcesnapshot.VerifyStat)
		testutil.FailErr(t, "publish snapshot", err)
		heads[path] = snapshot.ID
	}
	kept := func(path string) (watched, snapshot bool) {
		t.Helper()
		repochange.EnsureRoot(t.Context(), path)
		var count int
		testutil.FailErr(t, "count snapshots", f.sessions.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM source_snapshot_heads WHERE snapshot_id = ?`, heads[path]).Scan(&count))
		return repochange.Coverage(path).Watching, count > 0
	}

	f.detach(t, f.first, f.oldPath)
	if watched, snapshot := kept(f.oldPath); watched || snapshot {
		t.Fatalf("detached path kept its state: watched %v, snapshot %v", watched, snapshot)
	}
	if watched, snapshot := kept(f.path); !watched || !snapshot {
		t.Fatalf("attached path lost its state: watched %v, snapshot %v", watched, snapshot)
	}
	f.detach(t, second, f.path)
	if watched, snapshot := kept(f.path); watched || snapshot {
		t.Fatalf("last path kept its state: watched %v, snapshot %v", watched, snapshot)
	}
}
