package hostcontracts

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	hostapi "github.com/lycaon/lycaon/internal/api"
	"github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestDetachRootRemovesDetachedWatcherAndKeepsSurvivorLive(t *testing.T) {
	sessionFixture := storetest.New(t)
	reg := project.NewSQLRegistry(sessionFixture.DB())
	srv := hostapi.NewServer(contractfixture.RequiredTestDeps(t, hostapi.Dependencies{
		Core:    hostapi.CoreDependencies{Database: sessionFixture.DB(), Store: sessionFixture, Projects: reg},
		Storage: hostapi.StorageDependencies{DataDir: t.TempDir()},
	}), nil, hostapi.TestAPIToken)

	surviving, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve surviving", err)
	detached, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve detached", err)
	detachedSub := filepath.Join(detached, "nested")
	testutil.FailErr(t, "mkdir detached nested", os.MkdirAll(detachedSub, 0o755))

	p, err := reg.Create(t.Context(), project.CreateParams{
		Name: "detach-watch",
		Roots: []project.AttachRootParams{
			{Path: surviving},
			{Path: detached},
		},
	})
	testutil.FailErr(t, "create project", err)
	t.Cleanup(func() {
		_ = sourcefeed.StopProjectWatch(context.Background(), p.ID)
		repochange.CloseRoot(surviving)
		repochange.CloseRoot(detached)
	})
	contractfixture.StopBackgroundOnCleanup(t, srv)

	var survivingID, detachedID string
	for _, r := range p.Roots {
		switch r.Path {
		case surviving:
			survivingID = r.ID
		case detached:
			detachedID = r.ID
		}
	}
	if survivingID == "" || detachedID == "" {
		t.Fatal("project root IDs not found")
	}

	// Simulate watchers bound via both sourcefeed and direct root seeding (e.g. credential index).
	srv.Sources.Watch.EnsureSourceWatch(t.Context(), p.ID)
	repochange.EnsureRoot(t.Context(), detached)
	repochange.SeedExistingWatch(t.Context(), detached, []repochange.WatchDirectory{
		{Path: detached, EntryCount: 1},
		{Path: detachedSub, EntryCount: 0},
	})
	testutil.WaitFor(t, "both roots complete coverage", func() bool {
		return repochange.Coverage(surviving).Complete && repochange.Coverage(detached).Complete && repochange.DirWatched(detached, "nested")
	})

	if got := contractfixture.RemoveRoot(t, srv, p.ID, detachedID, false); got.RootState != "removed" {
		t.Fatalf("detach = %+v", got)
	}
	contractfixture.DrainBackground(t, srv)

	if cov := repochange.Coverage(detached); cov.Watching {
		t.Fatalf("detached root still watched after the removal: %+v", cov)
	}
	if repochange.DirWatched(detached, "nested") {
		t.Fatal("detached child directory still watched after the removal")
	}
	if cov := repochange.Coverage(surviving); !cov.Watching || !cov.Complete {
		t.Fatalf("surviving root coverage disrupted after peer detach: %+v", cov)
	}

	// Work scheduled before the detach reaches the host with the departed root.
	for name, open := range staleWatchOpeners(t, srv, p.ID, detachedID, detached) {
		open(t.Context())
		if cov := repochange.Coverage(detached); cov.Watching {
			t.Errorf("%s holding the detached root reopened its watch: %+v", name, cov)
			repochange.CloseRoot(detached)
		}
	}
	// Control: a valid feed binding for the still-attached surviving root succeeds.
	if ok := sourcefeed.EnsureProjectWatch(t.Context(), nil, p.ID, "live-survivor-scope", []sourcefeed.RootSpec{{
		ID:          survivingID,
		WorkspaceID: p.ID,
		Path:        surviving,
	}}, nil); !ok {
		t.Fatal("sourcefeed.EnsureProjectWatch rejected valid surviving root binding")
	}
	testutil.FailErr(t, "stale inventory ensure", srv.Sources.Watch.SourceInventory.EnsureInventory(t.Context(), sourceledger.InventoryRequest{
		ProjectID:       p.ID,
		RootsGeneration: p.RootsGeneration,
		Roots:           []sourceledger.RootSpec{{ID: detachedID, Path: detached}},
	}))
	if cov := repochange.Coverage(detached); cov.Watching {
		t.Fatalf("stale inventory call holding the detached root reopened its watch: %+v", cov)
	}

	wsReq := contractfixture.NewAuthedRequest(http.MethodGet, "/v1/projects/"+p.ID+"/source/workspace", nil)
	wsRec := httptest.NewRecorder()
	srv.ServeHTTP(wsRec, wsReq)
	if wsRec.Code != http.StatusOK {
		t.Fatalf("workspace status = %d body = %s", wsRec.Code, wsRec.Body.String())
	}
	var ws wire.SourceWorkspace
	testutil.FailErr(t, "decode workspace", json.NewDecoder(wsRec.Body).Decode(&ws))
	if len(ws.Roots) != 1 || ws.Roots[0].Path != surviving || ws.Roots[0].Watch.State != wire.SourceWatchLive {
		t.Fatalf("workspace roots after detach = %+v, want single live surviving root", ws.Roots)
	}

	// A linked worktree is never in the project registry. The catalog watches
	// attached roots only; a direct caller may still watch the worktree.
	linked, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve linked worktree", err)
	t.Cleanup(func() { repochange.CloseRoot(linked) })
	testutil.FailErr(t, "catalog linked worktree", sourcecatalog.Process().Directories.WarmNavigation(t.Context(), p.ID, sourcecatalog.Root{ID: "linked", Path: linked}))
	if cov := repochange.Coverage(linked); cov.Watching {
		t.Fatalf("catalog watched a root that no project attaches: %+v", cov)
	}
	repochange.EnsureRoot(t.Context(), linked)
	if cov := repochange.Coverage(linked); !cov.Watching {
		t.Fatalf("linked worktree was refused a watch: %+v", cov)
	}

	// Re-attaching the detached root makes it watchable again.
	_, err = reg.AttachRoot(t.Context(), p.ID, project.AttachRootParams{Path: detached})
	testutil.FailErr(t, "reattach root", err)
	repochange.EnsureRoot(t.Context(), detached)
	if cov := repochange.Coverage(detached); !cov.Watching {
		t.Fatalf("reattached root could not be watched again: %+v", cov)
	}
}

func TestDetachRootPreservesWatchSharedWithAnotherProject(t *testing.T) {
	sessionFixture := storetest.New(t)
	reg := project.NewSQLRegistry(sessionFixture.DB())
	srv := hostapi.NewServer(contractfixture.RequiredTestDeps(t, hostapi.Dependencies{
		Core:    hostapi.CoreDependencies{Database: sessionFixture.DB(), Store: sessionFixture, Projects: reg},
		Storage: hostapi.StorageDependencies{DataDir: t.TempDir()},
	}), nil, hostapi.TestAPIToken)

	shared, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve shared", err)
	keepA, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve keepA", err)

	pA, err := reg.Create(t.Context(), project.CreateParams{
		Name:  "proj-a",
		Roots: []project.AttachRootParams{{Path: keepA}, {Path: shared}},
	})
	testutil.FailErr(t, "create projA", err)
	pB, err := reg.Create(t.Context(), project.CreateParams{
		Name:  "proj-b",
		Roots: []project.AttachRootParams{{Path: shared}},
	})
	testutil.FailErr(t, "create projB", err)
	t.Cleanup(func() {
		_ = sourcefeed.StopProjectWatch(context.Background(), pA.ID)
		_ = sourcefeed.StopProjectWatch(context.Background(), pB.ID)
		repochange.CloseRoot(shared)
		repochange.CloseRoot(keepA)
	})
	contractfixture.StopBackgroundOnCleanup(t, srv)

	srv.Sources.Watch.EnsureSourceWatch(t.Context(), pA.ID)
	srv.Sources.Watch.EnsureSourceWatch(t.Context(), pB.ID)

	var sharedRootID string
	for _, r := range pA.Roots {
		if r.Path == shared {
			sharedRootID = r.ID
		}
	}
	if got := contractfixture.RemoveRoot(t, srv, pA.ID, sharedRootID, false); got.RootState != "removed" {
		t.Fatalf("detach shared folder = %+v", got)
	}
	contractfixture.DrainBackground(t, srv)

	if !repochange.Coverage(shared).Watching {
		t.Fatal("shared root watcher closed while another project still attached it")
	}
}

func TestDetachSubfolderReleasesParentRepoWatchWhenLastOwnerLeaves(t *testing.T) {
	sessionFixture := storetest.New(t)
	reg := project.NewSQLRegistry(sessionFixture.DB())
	srv := hostapi.NewServer(contractfixture.RequiredTestDeps(t, hostapi.Dependencies{
		Core:    hostapi.CoreDependencies{Database: sessionFixture.DB(), Store: sessionFixture, Projects: reg},
		Storage: hostapi.StorageDependencies{DataDir: t.TempDir()},
	}), nil, hostapi.TestAPIToken)

	repoDir, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve repo", err)
	mgr := git.NewManagerAt(t.TempDir())
	testutil.FailErr(t, "git init", mgr.Init(t.Context(), repoDir))
	sub1 := filepath.Join(repoDir, "sub1")
	sub2 := filepath.Join(repoDir, "sub2")
	testutil.FailErr(t, "mkdir sub1", os.MkdirAll(sub1, 0o755))
	testutil.FailErr(t, "mkdir sub2", os.MkdirAll(sub2, 0o755))
	testutil.FailErr(t, "write sub1 file", os.WriteFile(filepath.Join(sub1, "a.txt"), []byte("one\n"), 0o644))
	testutil.FailErr(t, "write sub2 file", os.WriteFile(filepath.Join(sub2, "b.txt"), []byte("two\n"), 0o644))
	_, err = mgr.Commit(t.Context(), repoDir, git.GitCommitOpts{Message: "init", Paths: []string{"sub1/a.txt", "sub2/b.txt"}})
	testutil.FailErr(t, "git commit", err)

	keepA, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve keepA", err)
	keepB, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve keepB", err)

	pA, err := reg.Create(t.Context(), project.CreateParams{
		Name:  "sub-a",
		Roots: []project.AttachRootParams{{Path: keepA}, {Path: sub1}},
	})
	testutil.FailErr(t, "create projA", err)
	pB, err := reg.Create(t.Context(), project.CreateParams{
		Name:  "sub-b",
		Roots: []project.AttachRootParams{{Path: keepB}, {Path: sub2}},
	})
	testutil.FailErr(t, "create projB", err)
	t.Cleanup(func() {
		_ = sourcefeed.StopProjectWatch(context.Background(), pA.ID)
		_ = sourcefeed.StopProjectWatch(context.Background(), pB.ID)
		repochange.CloseRoot(repoDir)
		repochange.CloseRoot(sub1)
		repochange.CloseRoot(sub2)
		repochange.CloseRoot(keepA)
		repochange.CloseRoot(keepB)
	})
	contractfixture.StopBackgroundOnCleanup(t, srv)

	statuses := git.NewStatusCache(git.NewManager())
	_, err = statuses.GetOrLoad(t.Context(), sub1)
	testutil.FailErr(t, "load git status for sub1", err)
	if cov := repochange.Coverage(repoDir); !cov.Watching {
		t.Fatalf("parent repository watch did not open for attached subfolder: %+v", cov)
	}

	var sub1ID, sub2ID string
	for _, r := range pA.Roots {
		if r.Path == sub1 {
			sub1ID = r.ID
		}
	}
	for _, r := range pB.Roots {
		if r.Path == sub2 {
			sub2ID = r.ID
		}
	}

	// Detaching the first subfolder keeps the parent repository watch alive for sub2.
	if got := contractfixture.RemoveRoot(t, srv, pA.ID, sub1ID, false); got.RootState != "removed" {
		t.Fatalf("detach sub1 = %+v", got)
	}
	contractfixture.DrainBackground(t, srv)
	if cov := repochange.Coverage(repoDir); !cov.Watching {
		t.Fatalf("parent repository watch closed while sibling subfolder remained attached: %+v", cov)
	}

	// Detaching the last subfolder in the repository closes the parent repository watch.
	if got := contractfixture.RemoveRoot(t, srv, pB.ID, sub2ID, false); got.RootState != "removed" {
		t.Fatalf("detach sub2 = %+v", got)
	}
	contractfixture.DrainBackground(t, srv)
	if cov := repochange.Coverage(repoDir); cov.Watching {
		t.Fatalf("parent repository watch stayed open after last subfolder detached: %+v", cov)
	}

	// A stale status read after detach must not reopen the parent repository watch.
	_, _ = statuses.GetOrLoad(t.Context(), sub2)
	if cov := repochange.Coverage(repoDir); cov.Watching {
		t.Fatalf("stale git.StatusCache.GetOrLoad reopened released parent repository watch: %+v", cov)
	}

	// Re-attaching a subfolder makes the parent repository watchable again.
	_, err = reg.AttachRoot(t.Context(), pA.ID, project.AttachRootParams{Path: sub1})
	testutil.FailErr(t, "reattach sub1", err)
	_, err = statuses.GetOrLoad(t.Context(), sub1)
	testutil.FailErr(t, "reload git status after reattach", err)
	if cov := repochange.Coverage(repoDir); !cov.Watching {
		t.Fatalf("parent repository watch did not reopen after subfolder reattach: %+v", cov)
	}
}

func TestWorkspaceReportsFaultedOnRootOutageAndRecoversOnRebind(t *testing.T) {
	sessionFixture := storetest.New(t)
	reg := project.NewSQLRegistry(sessionFixture.DB())
	srv := hostapi.NewServer(contractfixture.RequiredTestDeps(t, hostapi.Dependencies{
		Core:    hostapi.CoreDependencies{Database: sessionFixture.DB(), Store: sessionFixture, Projects: reg},
		Storage: hostapi.StorageDependencies{DataDir: t.TempDir()},
	}), nil, hostapi.TestAPIToken)

	parent, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve parent", err)
	mounted := filepath.Join(parent, "vol-root")
	testutil.FailErr(t, "mkdir mounted", os.MkdirAll(mounted, 0o755))

	p, err := reg.Create(t.Context(), project.CreateParams{
		Name:  "outage-watch",
		Roots: []project.AttachRootParams{{Path: mounted}},
	})
	testutil.FailErr(t, "create project", err)
	t.Cleanup(func() {
		_ = sourcefeed.StopProjectWatch(context.Background(), p.ID)
		repochange.CloseRoot(mounted)
	})
	contractfixture.StopBackgroundOnCleanup(t, srv)

	var mu sync.Mutex
	var observed []string
	unbind := repochange.RegisterObserver(func(_ context.Context, event repochange.Event) {
		if event.ProjectDir == mounted && event.Kind == repochange.WorktreeChanged && slices.Contains(event.Sources(), repochange.SourceWatcher) {
			mu.Lock()
			observed = append(observed, event.Paths...)
			mu.Unlock()
		}
	})
	t.Cleanup(unbind)

	srv.Sources.Watch.EnsureSourceWatch(t.Context(), p.ID)
	testutil.WaitFor(t, "initial watch live", func() bool {
		return repochange.Coverage(mounted).Complete
	})

	getWorkspaceState := func() wire.SourceWatchState {
		req := contractfixture.NewAuthedRequest(http.MethodGet, "/v1/projects/"+p.ID+"/source/workspace", strings.NewReader(""))
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("workspace status = %d body = %s", rec.Code, rec.Body.String())
		}
		var ws wire.SourceWorkspace
		testutil.FailErr(t, "decode workspace", json.NewDecoder(rec.Body).Decode(&ws))
		if len(ws.Roots) != 1 {
			t.Fatalf("workspace roots len = %d, want 1", len(ws.Roots))
		}
		return ws.Roots[0].Watch.State
	}

	if state := getWorkspaceState(); state != wire.SourceWatchLive {
		t.Fatalf("initial watch.state = %q, want live", state)
	}

	// Keep the old directory alive so the replacement cannot reuse its inode.
	testutil.FailErr(t, "move mounted root", os.Rename(mounted, filepath.Join(parent, "removed")))
	if state := getWorkspaceState(); state != wire.SourceWatchFaulted {
		t.Fatalf("outage watch.state = %q, want faulted", state)
	}

	// Simulate remount and SSE/watch rebind boundary.
	testutil.FailErr(t, "recreate mounted root", os.MkdirAll(mounted, 0o755))
	srv.Sources.Watch.EnsureSourceWatch(t.Context(), p.ID)
	if state := getWorkspaceState(); state == wire.SourceWatchFaulted {
		t.Fatalf("replacement directory remained faulted after rebind")
	}
	testutil.WaitFor(t, "recovered watch live", func() bool {
		return getWorkspaceState() == wire.SourceWatchLive && repochange.Coverage(mounted).Complete
	})

	mu.Lock()
	observed = nil
	mu.Unlock()
	testutil.FailErr(t, "write after remount", os.WriteFile(filepath.Join(mounted, "remounted.txt"), []byte("ok"), 0o644))
	testutil.WaitFor(t, "post-remount write delivered", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return slices.Contains(observed, "remounted.txt")
	})
}

func staleWatchOpeners(t *testing.T, srv *hostapi.Server, projectID, detachedID, detached string) map[string]func(context.Context) {
	t.Helper()
	statuses := git.NewStatusCache(git.NewManager())
	t.Cleanup(func() { _ = sourcefeed.StopProjectWatch(context.Background(), projectID) })
	return map[string]func(context.Context){
		"sourcecatalog.WarmNavigation": func(ctx context.Context) {
			_ = sourcecatalog.Process().Directories.WarmNavigation(ctx, projectID, sourcecatalog.Root{ID: detachedID, Path: detached})
		},
		"sourcesnapshot.EnsurePath": func(ctx context.Context) {
			_, _ = srv.Sources.Workspace.SourceLedger.Snapshots.EnsurePath(ctx, detached, sourcesnapshot.VerifyStat)
		},
		"git.StatusCache.GetOrLoad": func(ctx context.Context) {
			_, _ = statuses.GetOrLoad(ctx, detached)
		},
		"sourcefeed.EnsureProjectWatch": func(ctx context.Context) {
			sourcefeed.EnsureProjectWatch(ctx, nil, projectID, "stale-detach-scope", []sourcefeed.RootSpec{{
				ID:          detachedID,
				WorkspaceID: projectID,
				Path:        detached,
			}}, nil)
		},
	}
}
