package native

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sensitivepath"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/sourceworkspace"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/pkg/api"
)

func installBundledProtectedPaths(t *testing.T) {
	t.Helper()
	cat, err := sensitivepath.Load(sensitivepath.Bundled())
	testutil.FailErr(t, "load bundled sensitivepath", err)
	prev := confine.SetProtectedObservationPathsSource(cat.ProtectedPaths)
	t.Cleanup(func() { confine.SetProtectedObservationPathsSource(prev) })
}

func TestOutsideWritesRecordInTheOutsideNamespace(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the outside namespace covers host paths with a single root")
	}
	installBundledProtectedPaths(t)
	root := t.TempDir()
	tctx := nativefixture.Context(root)
	tctx.Identity.ProjectID = "proj-outside"
	tctx.Identity.WorkerJobID = "job-1"
	tctx.Source.SourceWorkspaceKind = api.SourceWorkspaceKindWorker
	tctx.Source.OutsideRoot = projectroot.OutsideRef("outside-root")
	wantWorkspaceID := sourceworkspace.ID(tctx.Identity.ProjectID, tctx.Source.Roots)

	in, change, ok := agentCommitInputs(tctx, agentMutation{
		Op: api.SourceChangeOpWrite, AbsPath: "/opt/pw-fixture/app.conf", FromAbsPath: "/opt/pw-fixture/app.conf.bak",
	})
	if !ok {
		t.Fatal("an outside write was not recorded")
	}
	if in.RootID != "outside-root" || in.Path != "opt/pw-fixture/app.conf" || in.FromPath != "opt/pw-fixture/app.conf.bak" {
		t.Fatalf("outside location = %q %q from %q", in.RootID, in.Path, in.FromPath)
	}
	if in.BranchID != sourcebranch.Trunk {
		t.Fatalf("a worker's outside write recorded on branch %q", in.BranchID)
	}
	if change.RootID != "outside-root" || change.AbsPath != "/opt/pw-fixture/app.conf" {
		t.Fatalf("outside change = %+v", change)
	}
	if change.WorkspaceKind != api.SourceWorkspaceKindProject {
		t.Fatalf("a worker's outside write emitted workspace kind %q, want %q", change.WorkspaceKind, api.SourceWorkspaceKindProject)
	}
	if change.WorkspaceID != wantWorkspaceID || change.JobID != "job-1" {
		t.Fatalf("outside change workspace=%q job=%q, want workspace=%q job=job-1", change.WorkspaceID, change.JobID, wantWorkspaceID)
	}

	// Worker writes to attached project roots keep worker workspace kind and branch isolation.
	projIn, projChange, projOK := agentCommitInputs(tctx, agentMutation{
		Op: api.SourceChangeOpWrite, AbsPath: filepath.Join(root, "inside.go"),
	})
	if !projOK {
		t.Fatal("a worker project write was not recorded")
	}
	wantWorkerBranch, err := sourcebranch.ForWorker("job-1")
	if err != nil {
		t.Fatalf("ForWorker: %v", err)
	}
	if projIn.BranchID != wantWorkerBranch {
		t.Fatalf("worker project branch = %q, want %q", projIn.BranchID, wantWorkerBranch)
	}
	if projChange.WorkspaceKind != api.SourceWorkspaceKindWorker || projChange.JobID != "job-1" {
		t.Fatalf("worker project change = %+v, want worker workspace kind with job-1", projChange)
	}
}

func TestProjectPathsAndProgramTempStayOutOfTheOutsideNamespace(t *testing.T) {
	installBundledProtectedPaths(t)
	root := t.TempDir()
	tctx := nativefixture.Context(root)
	tctx.Identity.ProjectID = "proj-outside"
	tctx.Source.OutsideRoot = projectroot.OutsideRef("outside-root")

	if in, _, ok := agentCommitInputs(tctx, agentMutation{Op: api.SourceChangeOpWrite, AbsPath: filepath.Join(root, "main.go")}); !ok || in.RootID == "outside-root" {
		t.Fatalf("a project write recorded as %q (ok=%v)", in.RootID, ok)
	}
	tctx.Host.SessionScratchDir = t.TempDir()
	if in, _, ok := agentCommitInputs(tctx, agentMutation{Op: api.SourceChangeOpWrite, AbsPath: filepath.Join(tctx.Host.SessionScratchDir, "notes.md")}); !ok || in.RootID != "outside-root" {
		t.Fatalf("a scratch write recorded as %q (ok=%v)", in.RootID, ok)
	}
	if _, _, ok := agentCommitInputs(tctx, agentMutation{Op: api.SourceChangeOpWrite, AbsPath: filepath.Join(enginepaths.ProgramTempUnder(tctx.Host.SessionScratchDir), "a.o")}); ok {
		t.Fatal("a program temp write entered source history")
	}
	tctx.Source.OutsideRoot = projectroot.RootRef{}
	if _, _, ok := agentCommitInputs(tctx, agentMutation{Op: api.SourceChangeOpWrite, AbsPath: "/opt/pw-fixture/app.conf"}); ok {
		t.Fatal("an outside write recorded without an outside namespace")
	}
}

type outsideFeedEventCap struct {
	mu     sync.Mutex
	events []api.SourceChangesEvent
}

func (c *outsideFeedEventCap) SourceChanged(_ context.Context, ev api.SourceChangesEvent) error {
	c.mu.Lock()
	c.events = append(c.events, ev)
	c.mu.Unlock()
	return nil
}

func (c *outsideFeedEventCap) SourceChangedTx(ctx context.Context, _ *sql.Tx, ev api.SourceChangesEvent) error {
	return c.SourceChanged(ctx, ev)
}

func (c *outsideFeedEventCap) Deliver() {}

func (c *outsideFeedEventCap) take() []api.SourceChangesEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := append([]api.SourceChangesEvent(nil), c.events...)
	c.events = nil
	return out
}

func TestWorkerOutsideWriteEmitsProjectWorkspaceAndPersistsChatLocations(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the outside namespace covers host paths with a single root")
	}
	installBundledProtectedPaths(t)
	ctx := t.Context()
	home, err := os.UserHomeDir()
	testutil.FailErr(t, "find home directory", err)
	if hostHome := os.Getenv("PW_TEST_HOST_HOME"); hostHome != "" {
		home = hostHome
	}
	base, err := os.MkdirTemp(home, "painted-wolf-ofx02-") //nolint:usetesting // Outside history excludes fixture scratch roots.
	testutil.FailErr(t, "create outside fixture", err)
	t.Cleanup(func() { testutil.FailErr(t, "remove outside fixture", os.RemoveAll(base)) })
	base, err = filepath.EvalSymlinks(base)
	testutil.FailErr(t, "canonicalize fixture", err)

	inside := filepath.Join(base, "project")
	outside := filepath.Join(base, "external")
	controlPlane := filepath.Join(base, "control-plane")
	for _, dir := range []string{inside, outside, controlPlane} {
		testutil.FailErr(t, "create fixture folder", os.Mkdir(dir, 0o700))
	}
	t.Setenv(configdir.EnvConfigDir, controlPlane)

	dbPath := filepath.Join(t.TempDir(), "store.db")
	blobDir := t.TempDir()
	sqlDB := testdbfixture.OpenPath(t, dbPath)
	testdbseed.InsertProject(t, sqlDB, "p1")
	_, err = sqlDB.ExecContext(ctx, `
		INSERT INTO project_roots (id, project_id, path, label, is_primary, added_at)
		VALUES ('r1', 'p1', ?, 'root', 1, ?)
	`, inside, timelayout.Format(time.Now().UTC()))
	testutil.FailErr(t, "insert root", err)
	testdbseed.InsertSession(t, sqlDB, "chat-1", "p1")
	testdbseed.InsertChildSession(t, sqlDB, "worker-1", "chat-1")
	testdbseed.InsertSession(t, sqlDB, "chat-2", "p1")

	outsideID, err := db.New(sqlDB).GetProjectOutsideRootID(ctx, "p1")
	testutil.FailErr(t, "read outside root id", err)
	st := sourceledger.New(sqlDB, blobDir, sourceledger.Timing{})

	capHub := &outsideFeedEventCap{}
	t.Cleanup(sourcefeed.Bind(capHub))

	tc := nativefixture.Context(inside)
	tc.Identity.ProjectID, tc.Identity.SessionID, tc.Identity.UserTurn = "p1", "chat-1", 1
	tc.Source.OutsideRoot = projectroot.OutsideRef(outsideID)
	tc.Source.SourceLedger = st
	tc.Source.SourceMutations = projectsource.NewSourceMutationService(sqlDB, st)
	projectWorkspaceID := sourceworkspace.ID(tc.Identity.ProjectID, tc.Source.Roots)

	var notices []sourcefeed.Notice
	var noticeMu sync.Mutex
	unsub := sourcefeed.Subscribe("p1", projectWorkspaceID, func(n sourcefeed.Notice) {
		noticeMu.Lock()
		notices = append(notices, n)
		noticeMu.Unlock()
	})
	t.Cleanup(unsub)

	// 1. Native outside create + edit + retry in root chat.
	notePath := filepath.Join(outside, "note.txt")
	target := testMutationTarget(notePath)
	v1, v2, v3 := []byte("v1\n"), []byte("v2\n"), []byte("v3\n")
	testutil.FailErr(t, "native outside create", applyAgentFile(ctx, tc, target, v1, nil, ""))
	testutil.FailErr(t, "native outside edit", applyAgentFile(ctx, tc, target, v2, v1, hashExistingBytes(v1)))
	testutil.FailErr(t, "native outside rewrite", applyAgentFile(ctx, tc, target, v3, v2, hashExistingBytes(v2)))
	_ = capHub.take()
	noticeMu.Lock()
	notices = nil
	noticeMu.Unlock()

	// 2. Worker native outside write must emit project WorkspaceID + project WorkspaceKind while preserving JobID.
	workerTC := tc
	workerTC.Identity.SessionID = "worker-1"
	workerTC.Identity.WorkerJobID = "job-1"
	workerTC.Source.SourceWorkspaceKind = api.SourceWorkspaceKindWorker
	workerOut := filepath.Join(outside, "worker.txt")
	testutil.FailErr(t, "worker outside create", applyAgentFile(ctx, workerTC, testMutationTarget(workerOut), []byte("from worker\n"), nil, ""))

	events := capHub.take()
	if len(events) != 1 {
		t.Fatalf("worker outside write emitted %d events, want 1: %+v", len(events), events)
	}
	ev := events[0]
	if ev.WorkspaceID != projectWorkspaceID || ev.WorkspaceKind != api.SourceWorkspaceKindProject {
		t.Fatalf("worker outside event workspace=(%q, %q), want (%q, %q)", ev.WorkspaceID, ev.WorkspaceKind, projectWorkspaceID, api.SourceWorkspaceKindProject)
	}
	if len(ev.Changes) != 1 || ev.Changes[0].RootID != outsideID || ev.Changes[0].WorkerID != "job-1" {
		t.Fatalf("worker outside event changes = %+v, want outside root %q with worker_id=job-1", ev.Changes, outsideID)
	}
	noticeMu.Lock()
	gotNotices := append([]sourcefeed.Notice(nil), notices...)
	noticeMu.Unlock()
	if len(gotNotices) == 0 || gotNotices[len(gotNotices)-1].WorkspaceKind != api.SourceWorkspaceKindProject {
		t.Fatalf("project workspace subscriber notices = %+v, want project workspace kind", gotNotices)
	}

	// 3. Worker write inside attached project root stays on worker workspace kind and branch.
	testutil.FailErr(t, "worker project write", commitAgentMutation(ctx, workerTC, agentMutation{
		Op: api.SourceChangeOpCreate, AbsPath: filepath.Join(inside, "branch.go"), After: []byte("package b\n"),
	}))
	workerEvents := capHub.take()
	if len(workerEvents) != 1 || workerEvents[0].WorkspaceKind != api.SourceWorkspaceKindWorker || workerEvents[0].Changes[0].WorkerID != "job-1" {
		t.Fatalf("worker project write events = %+v, want worker workspace kind with worker_id=job-1", workerEvents)
	}

	// 4. Control-plane and program-temp stay excluded from outside history.
	if _, _, ok := agentCommitInputs(tc, agentMutation{Op: api.SourceChangeOpWrite, AbsPath: filepath.Join(controlPlane, "state.db")}); ok {
		t.Fatal("control-plane write entered outside source history")
	}
	tc.Host.SessionScratchDir = filepath.Join(controlPlane, "scratch", "chat-1")
	if _, _, ok := agentCommitInputs(tc, agentMutation{Op: api.SourceChangeOpWrite, AbsPath: filepath.Join(enginepaths.ProgramTempUnder(tc.Host.SessionScratchDir), "tmp.o")}); ok {
		t.Fatal("program-temp write entered outside source history")
	}

	// 5. Owning root chat sees one deduplicated location covering both files; independent chat-2 sees none.
	locs, err := st.ChatLocations(ctx, "chat-1")
	testutil.FailErr(t, "list chat-1 locations", err)
	if len(locs) != 1 || !locs[0].Available() {
		t.Fatalf("chat-1 locations = %+v, want 1 available deduplicated location", locs)
	}
	otherLocs, err := st.ChatLocations(ctx, "chat-2")
	testutil.FailErr(t, "list chat-2 locations", err)
	if len(otherLocs) != 0 {
		t.Fatalf("independent chat-2 saw locations = %+v, want none", otherLocs)
	}
	var chat1Files, chat2Files int
	testutil.FailErr(t, "count chat-1 files", sqlDB.QueryRowContext(ctx, `SELECT count(*) FROM source_chat_files WHERE session_id = 'chat-1'`).Scan(&chat1Files))
	testutil.FailErr(t, "count chat-2 files", sqlDB.QueryRowContext(ctx, `SELECT count(*) FROM source_chat_files WHERE session_id = 'chat-2'`).Scan(&chat2Files))
	if chat1Files != 2 || chat2Files != 0 {
		t.Fatalf("source_chat_files counts: chat-1=%d chat-2=%d, want 2 and 0", chat1Files, chat2Files)
	}

	// 6. Restart/reopen preserves location and availability.
	reopenedDB := testdbfixture.OpenPath(t, dbPath)
	reopenedStore := sourceledger.New(reopenedDB, blobDir, sourceledger.Timing{})
	persisted, err := reopenedStore.ChatLocations(ctx, "chat-1")
	testutil.FailErr(t, "list reopened chat-1 locations", err)
	if len(persisted) != 1 || persisted[0].ID != locs[0].ID || !persisted[0].Available() {
		t.Fatalf("reopened chat-1 locations = %+v, want %+v available", persisted, locs[0])
	}
}

func TestNativeWriteToOutsideTargetsRecordsWhileProtectedStaysExcluded(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the outside namespace covers host paths with a single root")
	}
	home := fspath.CanonicalPath(t.TempDir())
	t.Setenv("HOME", home)
	xdgData := filepath.Join(home, "cfg-data")
	t.Setenv("XDG_DATA_HOME", xdgData)

	protectedVault := filepath.Join(home, "vault-root", "secrets")
	overlayDir := t.TempDir()
	overlayYAML := "version: 1\nlocations:\n  - id: synthetic-vault\n    title: Synthetic vault\n    mode: any\n    protected: true\n    paths: [" + protectedVault + "]\n"
	testutil.FailErr(t, "write overlay", os.WriteFile(filepath.Join(overlayDir, "paths.yaml"), []byte(overlayYAML), 0o600))
	cat, err := sensitivepath.Load(sensitivepath.Bundled(), sensitivepath.Dir(overlayDir))
	testutil.FailErr(t, "load sensitivepath", err)
	prevProtected := confine.SetProtectedObservationPathsSource(cat.ProtectedPaths)
	t.Cleanup(func() { confine.SetProtectedObservationPathsSource(prevProtected) })

	root := t.TempDir()
	tctx := nativefixture.Context(root)
	tctx.Identity.ProjectID = "proj-outside"
	tctx.Source.OutsideRoot = projectroot.OutsideRef("outside-root")

	for _, note := range []string{
		filepath.Join(home, "work-ordinary", "target-a", "note.txt"),
		filepath.Join(xdgData, "target-b", "note.txt"),
	} {
		testutil.FailErr(t, "mkdir user dir", os.MkdirAll(filepath.Dir(note), 0o700))
		in, _, ok := agentCommitInputs(tctx, agentMutation{Op: api.SourceChangeOpWrite, AbsPath: note})
		if !ok || in.RootID != "outside-root" {
			t.Fatalf("outside native write %s = (%q, %v), want outside-root", note, in.RootID, ok)
		}
	}

	protectedFile := filepath.Join(protectedVault, "token.dat")
	if _, _, ok := agentCommitInputs(tctx, agentMutation{Op: api.SourceChangeOpWrite, AbsPath: protectedFile}); ok {
		t.Fatal("protected catalog native write must not enter source history")
	}
	protectedStore := filepath.Join(xdgData, "pnpm", "store", "pkg")
	if _, _, ok := agentCommitInputs(tctx, agentMutation{Op: api.SourceChangeOpWrite, AbsPath: protectedStore}); ok {
		t.Fatal("protected pnpm/store native write must not enter source history")
	}

	// Missing policy source fails closed uniformly for every outside path.
	confine.SetProtectedObservationPathsSource(nil)
	if _, _, ok := agentCommitInputs(tctx, agentMutation{Op: api.SourceChangeOpWrite, AbsPath: filepath.Join(home, "work-ordinary", "target-a", "note.txt")}); ok {
		t.Fatal("outside native write must fail closed when policy source is unavailable")
	}
}
