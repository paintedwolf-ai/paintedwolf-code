package hostcontracts

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/testutil/scantest"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	hostapi "github.com/lycaon/lycaon/internal/api"
	contractfixture "github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/scan"
	scancadence "github.com/lycaon/lycaon/internal/scan/cadence"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestProjectRemovalRetiresScansOnlyAfterLastAttachment(t *testing.T) {
	for _, mutation := range []string{"delete", "detach"} {
		t.Run(mutation, func(t *testing.T) {
			_, database, withLedger := contractfixture.TestSourceLedger(t)
			store := scan.NewSQLStore(database)
			srv := contractfixture.NewTestServer(t, withLedger, func(d *hostapi.Dependencies) {
				d.Core.Projects = project.NewSQLRegistry(database)
				d.Scans.ScanCadence = scancadence.New(store, nil, nil, nil, scancfg.DefaultGatesConfig(), nil)
			})
			root := t.TempDir()
			first := contractfixture.CreateProjectForTest(t, srv, root)
			second := contractfixture.CreateProjectForTest(t, srv, root)
			contractfixture.DrainBackground(t, srv)
			canonical := first.Roots[0].Path
			testutil.FailErr(t, "seed queued scan demand", store.Series.UpsertSeries(t.Context(), scan.SeriesRow{
				CanonicalPath: canonical, ScannerID: "test-scanner", DesiredPaths: []string{"main.go"},
				DesiredTrigger: wire.ScanTriggerWriteBurst, DueAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
			}))
			remove := func(p wire.Project) {
				t.Helper()
				if mutation == "detach" {
					url := "/v1/projects/" + p.ID + "/roots/" + p.Roots[0].ID
					response := httptest.NewRecorder()
					srv.ServeHTTP(response, contractfixture.NewAuthedRequest(http.MethodDelete, url, nil))
					if response.Code != http.StatusNoContent {
						t.Fatalf("detach status=%d body=%s", response.Code, response.Body.String())
					}
					return
				}
				reqBody, err := json.Marshal(wire.ProjectRemovalRequest{OperationID: uuid.NewString()})
				testutil.FailErr(t, "encode removal request", err)
				response := httptest.NewRecorder()
				srv.ServeHTTP(response, contractfixture.NewAuthedRequest(http.MethodPost, "/v1/projects/"+p.ID+"/removals", bytes.NewReader(reqBody)))
				if response.Code != http.StatusAccepted {
					t.Fatalf("removal status=%d body=%s", response.Code, response.Body.String())
				}
				contractfixture.DrainBackground(t, srv)
			}
			remove(first)
			rows, err := store.Series.ListSeriesForPath(t.Context(), canonical)
			testutil.FailErr(t, "shared scan demand", err)
			if len(rows) != 1 {
				t.Fatalf("shared folder lost scan demand: %d series", len(rows))
			}
			remove(second)
			rows, err = store.Series.ListSeriesForPath(t.Context(), canonical)
			testutil.FailErr(t, "unattached scan demand", err)
			if len(rows) != 0 {
				t.Fatalf("unattached folder retained %d scan series", len(rows))
			}
		})
	}
}

func TestPromotionRetiresScanDemandAndRecoversOrphans(t *testing.T) {
	ctx := t.Context()
	state := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", state)
	_, database, _ := contractfixture.TestSourceLedger(t)
	store := scan.NewSQLStore(database)
	now := time.Now().UTC()
	var owner *scancadence.Service
	var stopped []string
	deps := func(d *hostapi.Dependencies) {
		d.Storage.DataDir = state
		gates := scancfg.DefaultGatesConfig()
		coord := scantest.Coordinator(t, store, nil)
		registry := contractfixture.MultiScannerRegistry{}
		c := scancadence.New(store, coord, registry, nil, gates, &scan.TriggerService{Coordinator: coord, Registry: registry, Gates: gates})
		c.Now = func() time.Time { return now }
		owner = c
		c.Preempt = func(_ context.Context, id, reason string) { stopped = append(stopped, id) }
		d.Scans.ScanCadence = c
	}
	srv, registry := contractfixture.NewProjectOverlayTestServer(t, deps)
	draft, err := registry.Create(ctx, project.CreateParams{Draft: true})
	testutil.FailErr(t, "create draft", err)
	old := draft.Roots[0].Path
	seed := func(path, id string) {
		t.Helper()
		now := time.Now().UTC()
		testutil.FailErr(t, "seed active scan with pending writes", store.Series.UpsertSeries(ctx, scan.SeriesRow{CanonicalPath: path, ScannerID: "sast", ActiveScanID: id, DesiredTrigger: wire.ScanTriggerWriteBurst, DueAt: now, UpdatedAt: now}))
	}
	count := func(path string, want int) {
		t.Helper()
		rows, err := store.Series.ListSeriesForPath(ctx, path)
		testutil.FailErr(t, "read scan series", err)
		if len(rows) != want {
			t.Fatalf("%s: got %d series, want %d", path, len(rows), want)
		}
	}
	seed(old, "active")
	dest := t.TempDir()
	req := contractfixture.NewAuthedRequest(http.MethodPost, "/v1/projects/"+draft.ID+"/promotion", strings.NewReader(`{"root_path":"`+dest+`"}`))
	req.Header.Set("Content-Type", "application/json")
	response := httptest.NewRecorder()
	srv.ServeHTTP(response, req)
	if response.Code != http.StatusCreated {
		t.Fatalf("promotion status %d: %s", response.Code, response.Body.String())
	}
	contractfixture.DrainBackground(t, srv)
	count(old, 0)
	if len(stopped) != 1 || stopped[0] != "active" {
		t.Fatalf("stopped scans %v", stopped)
	}
	held, err := registry.Create(ctx, project.CreateParams{Draft: true})
	testutil.FailErr(t, "create retained draft", err)
	offline := held.Roots[0].Path
	testutil.FailErr(t, "simulate offline attached root", os.Remove(offline))
	saved, err := registry.Get(ctx, draft.ID)
	testutil.FailErr(t, "read promoted root", err)
	dest = saved.Roots[0].Path
	// A delayed write may reach the scheduler even if the path has been recreated.
	testutil.FailErr(t, "recreate old path", os.MkdirAll(old, 0700))
	for _, path := range []string{old, dest} {
		testutil.FailErr(t, "edit source", os.WriteFile(filepath.Join(path, "main.go"), []byte("package main\n"), 0600))
		repochange.Notify(ctx, repochange.Event{ProjectDir: path, Kind: repochange.WorktreeChanged, Paths: []string{"main.go"}, Source: repochange.SourceMutation})
		testutil.FailErr(t, "deliver write", owner.NoteWrites(ctx, path, []string{"main.go"}))
	}
	now = now.Add(time.Hour)
	owner.Tick(ctx)
	dispatched := func(path string) int {
		t.Helper()
		rows, err := store.Reads.ListByCanonicalPath(ctx, path)
		testutil.FailErr(t, "read actual dispatches", err)
		return len(rows)
	}
	if oldCount, destCount := dispatched(old), dispatched(dest); oldCount != 0 || destCount == 0 {
		t.Fatalf("scan dispatches: old=%d destination=%d", oldCount, destCount)
	}
	destinationRows, err := store.Series.ListSeriesForPath(ctx, dest)
	testutil.FailErr(t, "destination demand", err)
	seed(offline, "offline")
	seed(old, "orphan")
	// Rebuild the cadence owner. The promotion intent was already removed.
	srv.Admin.Project.Roots.ScanCadence = scancadence.New(store, nil, nil, nil, scancfg.DefaultGatesConfig(), nil)
	testutil.FailErr(t, "recover with completed promotion", srv.Admin.Project.Promotion.RecoverPromotions(ctx))
	count(old, 0)
	count(offline, 1)
	count(dest, len(destinationRows))

	// Below a file no path resolves, so this root may name any folder.
	parent := filepath.Join(t.TempDir(), "parent")
	testutil.FailErr(t, "create root", os.MkdirAll(filepath.Join(parent, "root"), 0o700))
	_, err = registry.Create(ctx, project.CreateParams{Name: "unreadable", Roots: []project.AttachRootParams{{Path: filepath.Join(parent, "root")}}})
	testutil.FailErr(t, "create project", err)
	testutil.FailErr(t, "remove root", os.RemoveAll(parent))
	testutil.FailErr(t, "replace its parent with a file", os.WriteFile(parent, nil, 0o600))
	seed(old, "undecided")
	testutil.FailErr(t, "recover beside a root that cannot be resolved", srv.Admin.Project.Promotion.RecoverPromotions(ctx))
	count(old, 1)
	testutil.FailErr(t, "remove the file", os.Remove(parent))
	testutil.FailErr(t, "recover once the root resolves", srv.Admin.Project.Promotion.RecoverPromotions(ctx))
	count(old, 0)
}

// A folder detached while a root could not be resolved, and one that moved behind
// a link, keep no scan demand once every root resolves.
func TestReconcileRetiresDemandOfFoldersNobodyHas(t *testing.T) {
	ctx := t.Context()
	_, database, withLedger := contractfixture.TestSourceLedger(t)
	store := scan.NewSQLStore(database)
	registry := project.NewSQLRegistry(database)
	cadence := scancadence.New(store, nil, nil, nil, scancfg.DefaultGatesConfig(), nil)
	srv := contractfixture.NewTestServer(t, withLedger, func(d *hostapi.Dependencies) {
		d.Core.Projects = registry
		d.Scans.ScanCadence = cadence
	})
	base := t.TempDir()
	folder := func(name string) string {
		path := filepath.Join(base, name)
		testutil.FailErr(t, "create folder", os.MkdirAll(path, 0o700))
		return path
	}
	blocked := folder("blocked")
	detached := contractfixture.CreateProjectForTest(t, srv, folder("detached"))
	contractfixture.CreateProjectForTest(t, srv, folder("blocked/root"))
	kept := contractfixture.CreateProjectForTest(t, srv, folder("kept"))
	moved := contractfixture.CreateProjectForTest(t, srv, folder("moved"))
	contractfixture.DrainBackground(t, srv)
	demand := func() map[string]bool {
		t.Helper()
		roots, err := store.Series.ListRoots(ctx)
		testutil.FailErr(t, "read scan demand", err)
		held := map[string]bool{}
		for _, root := range roots {
			held[filepath.Base(root)] = true
		}
		return held
	}
	for _, p := range []wire.Project{detached, kept, moved} {
		testutil.FailErr(t, "seed scan demand", store.Series.UpsertSeries(ctx, scan.SeriesRow{
			CanonicalPath: fspath.CanonicalPath(p.Roots[0].Path), ScannerID: "test-scanner", DesiredPaths: []string{"main.go"},
			DesiredTrigger: wire.ScanTriggerWriteBurst, DueAt: time.Now().UTC(), UpdatedAt: time.Now().UTC(),
		}))
	}
	testutil.FailErr(t, "remove root", os.RemoveAll(blocked))
	testutil.FailErr(t, "replace its parent with a file", os.WriteFile(blocked, nil, 0o600))
	response := httptest.NewRecorder()
	srv.ServeHTTP(response, contractfixture.NewAuthedRequest(http.MethodDelete, "/v1/projects/"+detached.ID+"/roots/"+detached.Roots[0].ID, nil))
	if response.Code != http.StatusNoContent {
		t.Fatalf("detach status=%d body=%s", response.Code, response.Body.String())
	}
	if !demand()["detached"] {
		t.Fatal("demand went although a root could not be resolved")
	}
	testutil.FailErr(t, "remove the file", os.Remove(blocked))
	testutil.FailErr(t, "move folder", os.Rename(filepath.Join(base, "moved"), filepath.Join(base, "moved-away")))
	testutil.FailErr(t, "leave a link", os.Symlink(filepath.Join(base, "moved-away"), filepath.Join(base, "moved")))
	testutil.FailErr(t, "reconcile", cadence.ReconcileRoots(ctx, func(ctx context.Context, root string) (bool, error) {
		return project.RootMayBeAttached(ctx, registry, root)
	}))
	if got := demand(); got["detached"] || got["moved"] || !got["kept"] {
		t.Fatalf("scan demand after reconcile: %v", got)
	}
}
