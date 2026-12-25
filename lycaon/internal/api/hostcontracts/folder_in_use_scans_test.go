package hostcontracts

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	hostapi "github.com/lycaon/lycaon/internal/api"
	"github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/scan"
	scancadence "github.com/lycaon/lycaon/internal/scan/cadence"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	scanmock "github.com/lycaon/lycaon/internal/scan/scantest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/scantest"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// Whatever a folder is to the host, it is scanned only while somebody is known
// to work in it, and it loses its demand only once nobody does.
func TestScansFollowWhoWorksInAFolder(t *testing.T) {
	ctx := t.Context()
	base, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve base", err)
	folder := func(path string) string {
		t.Helper()
		testutil.FailErr(t, "create folder", os.MkdirAll(path, 0o700))
		testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(path, "main.go"), []byte("package main\n"), 0o600))
		return path
	}
	at := func(name string) string { return filepath.Join(base, name) }

	_, database, withLedger := contractfixture.TestSourceLedger(t)
	store, registry := scan.NewSQLStore(database), project.NewSQLRegistry(database)
	now := time.Now().UTC()
	cadence := func() *scancadence.Service {
		scanners := &scanmock.MockRegistry{Scanners: []scan.CodeScanner{
			&scanmock.MockScanner{IDVal: "sast", CategoryList: []wire.ScanCategory{wire.ScanCategorySAST, wire.ScanCategorySecurity}},
		}}
		gates := scancfg.DefaultGatesConfig()
		coordinator := scantest.Coordinator(t, store, nil)
		c := scancadence.New(store, coordinator, scanners, nil, gates, &scan.TriggerService{Coordinator: coordinator, Registry: scanners, Gates: gates})
		c.Now = func() time.Time { return now }
		c.InUse = project.FolderInUse(database, registry)
		return c
	}
	host := cadence()
	srv := contractfixture.NewTestServer(t, withLedger, func(d *hostapi.Dependencies) {
		d.Core.Projects, d.Scans.ScanCadence = registry, host
	})
	attach := func(path string) wire.Project { return contractfixture.CreateProjectForTest(t, srv, path) }
	detach := func(p wire.Project) {
		t.Helper()
		response := httptest.NewRecorder()
		srv.ServeHTTP(response, contractfixture.NewAuthedRequest(http.MethodDelete, "/v1/projects/"+p.ID+"/roots/"+p.Roots[0].ID, nil))
		if response.Code != http.StatusNoContent {
			t.Fatalf("detach status=%d body=%s", response.Code, response.Body.String())
		}
	}

	root := attach(folder(at("root")))
	attach(folder(at("moved")))
	detachedDue, detachedQuiet := attach(folder(at("detached-due"))), attach(folder(at("detached-quiet")))
	attach(folder(at("blocked/root")))
	contractfixture.DrainBackground(t, srv)
	folder(at("worktree"))
	stamp := now.Format(time.RFC3339)
	testutil.FailErr(t, "record worktree", db.New(database).InsertSourceWorktree(ctx, db.InsertSourceWorktreeParams{
		ID: "worktree", ProjectID: root.ID, RepoID: "repo", Toplevel: at("root"), WorktreePath: at("worktree"),
		CreatedAt: stamp, UpdatedAt: stamp, State: "active", Kind: "linked", Available: 1,
	}))
	worker := folder(enginepaths.JobBranchDir(enginepaths.WorkerBranchesRootUnder(base), at("root"), "job"))
	endedWorker := enginepaths.JobBranchDir(enginepaths.WorkerBranchesRootUnder(base), at("root"), "ended")
	testutil.FailErr(t, "move folder", os.Rename(at("moved"), at("moved-away")))
	testutil.FailErr(t, "leave a link", os.Symlink(at("moved-away"), at("moved")))

	want := func(path string, due time.Time) {
		t.Helper()
		testutil.FailErr(t, "want a scan", store.Series.UpsertSeries(ctx, scan.SeriesRow{
			CanonicalPath: path, ScannerID: "sast", DesiredPaths: []string{"main.go"},
			DesiredTrigger: wire.ScanTriggerWriteBurst, DueAt: due, UpdatedAt: now,
		}))
	}
	check := func(when, path string, demand, scanned bool) {
		t.Helper()
		rows, err := store.Series.ListSeriesForPath(ctx, path)
		testutil.FailErr(t, "read demand", err)
		scans, err := store.Reads.ListByCanonicalPath(ctx, path)
		testutil.FailErr(t, "read scans", err)
		if (len(rows) > 0) != demand || (len(scans) > 0) != scanned {
			t.Errorf("%s, %s: demand=%v scanned=%v, want %v and %v", when, path, len(rows) > 0, len(scans) > 0, demand, scanned)
		}
	}
	used := []string{at("root"), at("worktree"), worker, at("moved-away")}
	for _, path := range used {
		testutil.FailErr(t, "baseline", host.BaselineRoot(ctx, path))
	}
	host.Tick(ctx)
	for _, path := range used {
		testutil.FailErr(t, "edit source", os.WriteFile(filepath.Join(path, "main.go"), []byte("package changed\n"), 0o600))
		testutil.FailErr(t, "note write", host.NoteWrites(ctx, path, []string{"main.go"}))
	}
	now = now.Add(time.Minute)
	due := []string{at("moved"), at("detached-due"), endedWorker}
	for _, path := range due {
		want(path, now)
	}
	want(at("detached-quiet"), time.Time{})

	// Below a file nothing resolves, so this root may be any folder.
	testutil.FailErr(t, "remove root", os.RemoveAll(at("blocked")))
	testutil.FailErr(t, "replace its parent with a file", os.WriteFile(at("blocked"), nil, 0o600))
	detach(detachedDue)
	detach(detachedQuiet)
	testutil.FailErr(t, "reconcile", host.ReconcileRoots(ctx))
	host.Tick(ctx)
	for _, path := range used {
		check("one root unresolved", path, true, true)
	}
	check("one root unresolved", at("moved"), false, false)
	for _, path := range []string{at("detached-due"), at("detached-quiet"), endedWorker} {
		check("one root unresolved", path, true, false)
	}

	testutil.FailErr(t, "remove the file", os.Remove(at("blocked")))
	now = now.Add(time.Hour)
	host.Tick(ctx)
	check("dispatch after every root resolves", at("detached-due"), false, false)
	check("dispatch after every root resolves", endedWorker, false, false)
	testutil.FailErr(t, "reconcile after a restart", cadence().ReconcileRoots(ctx))
	check("reconcile after every root resolves", at("detached-quiet"), false, false)
	for _, path := range used {
		check("reconcile after every root resolves", path, true, true)
	}

	// Work that goes on after the pass is still noticed.
	testutil.FailErr(t, "end the worktree", db.New(database).RetireSourceWorktree(ctx, db.RetireSourceWorktreeParams{ID: "worktree", ProjectID: root.ID, RetiredAt: stamp, UpdatedAt: stamp}))
	testutil.FailErr(t, "reconcile without the worktree", host.ReconcileRoots(ctx))
	check("worktree ended", at("worktree"), false, true)
	folder(endedWorker)
	testutil.FailErr(t, "note a write of a worker that came back", host.NoteWrites(ctx, endedWorker, []string{"main.go"}))
	check("worker came back", endedWorker, true, false)
}
