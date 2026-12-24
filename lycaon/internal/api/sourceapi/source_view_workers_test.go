package sourceapi

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/workersource"
	"github.com/lycaon/lycaon/internal/branchgen"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourcetree"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/worker/workertest"
	"github.com/lycaon/lycaon/internal/workerworkspace"
	"github.com/lycaon/lycaon/internal/workspace"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestWorkerWorkspaceHelpersAndDescriptorMapping(t *testing.T) {
	// workersource.Descriptor with nil, ready, and unavailable marks
	desc := workerworkspace.Descriptor{
		WorkspaceKey:   "k1",
		WorkerRecordID: "rec-1",
		BindingJobID:   "job-1",
		WorkerName:     "alpha",
		AgentType:      "implementer",
		Brief:          "do work",
		State:          workerworkspace.StateReady,
		Incarnation:    "inc-1",
		Roots: []workerworkspace.Root{
			{CapturedRootID: "r1", Label: "primary", IsPrimary: true, DisplayPrefix: ""},
			{CapturedRootID: "r2", Label: "docs", IsPrimary: false, DisplayPrefix: "@docs/"},
		},
	}
	plain := workersource.Descriptor(desc, nil)
	if len(plain.Roots) != 2 || plain.Roots[1].DisplayPrefix != "@docs/" || plain.ChangeSummary != nil || plain.ChangesUnavailable {
		t.Fatalf("plain descriptor = %+v", plain)
	}
	marks := workerworkspace.BuildChangeMarks(workspace.WorkerTreeChangeSet{
		Files:           []workspace.WorkerFileChange{{RootID: "r1", Path: "a.go", Kind: workspace.WorkerChangeAdded}},
		Deleted:         2,
		UnmappedChanges: 1,
	})
	withMarks := workersource.Descriptor(desc, marks)
	if withMarks.ChangesUnavailable || withMarks.ChangeSummary == nil || withMarks.ChangeSummary.Changed != 1 || withMarks.ChangeSummary.Deleted != 2 || withMarks.ChangeSummary.UnmappedChanges != 1 {
		t.Fatalf("withMarks descriptor = %+v", withMarks)
	}
	withUnavail := workersource.Descriptor(desc, workerworkspace.UnavailableChangeMarks())
	if !withUnavail.ChangesUnavailable || withUnavail.ChangeSummary != nil {
		t.Fatalf("withUnavail descriptor = %+v", withUnavail)
	}

	// isRoundFinishedStatus
	for _, st := range []wire.WorkerStatus{wire.WorkerStatusComplete, wire.WorkerStatusFailed, wire.WorkerStatusCanceled, wire.WorkerStatusHeld} {
		if !isRoundFinishedStatus(st) {
			t.Errorf("isRoundFinishedStatus(%q) = false, want true", st)
		}
	}
	for _, st := range []wire.WorkerStatus{wire.WorkerStatusPending, wire.WorkerStatusRunning, wire.WorkerStatusWaiting} {
		if isRoundFinishedStatus(st) {
			t.Errorf("isRoundFinishedStatus(%q) = true, want false", st)
		}
	}

	// wireTreeSections
	secs := wireTreeSections([]sourcetree.Section{
		{Kind: sourcetree.SectionProject, Start: 0},
		{Kind: sourcetree.SectionOutside, Start: 3},
		{Kind: sourcetree.SectionWorkers, Start: 5},
	})
	if len(secs) != 3 || secs[0].Kind != wire.SourceTreeSectionKindProject || secs[1].Start != 3 || secs[2].Kind != wire.SourceTreeSectionKindWorkers {
		t.Fatalf("wireTreeSections = %+v", secs)
	}

	// treeWorkerResolver nil guard
	var nilResolver *treeWorkerResolver
	if _, err := nilResolver.ResolveLive(t.Context(), "k1", ""); err == nil {
		t.Fatal("expected error from nil treeWorkerResolver")
	}
	var fault *workerworkspace.Fault
	_, err := (&treeWorkerResolver{}).ResolveLive(t.Context(), "k1", "")
	if !errors.As(err, &fault) || fault.Kind != workerworkspace.FaultNotFound {
		t.Fatalf("ResolveLive(empty) err = %v, want FaultNotFound", err)
	}
}

func TestChatWorkerWorkspacesGuardsAndSelectTreeChat(t *testing.T) {
	server := newSourceHandlerFixture(t)
	p := sourceViewFixtureProject(t, server)
	scope := pagedview.Scope{Person: testutil.HostOwner().ID, Project: p.ID}

	// 1. chatWorkerWorkspaces guard paths: includeWorkers=false, empty chatID, nil service, bad UUID.
	proj, err := server.Trees.chatWorkerWorkspaces(t.Context(), scope, uuid.NewString(), false)
	if err != nil || len(proj.details) != 0 || len(proj.tree) != 0 {
		t.Fatalf("includeWorkers=false got (%+v, %v)", proj, err)
	}
	proj, err = server.Trees.chatWorkerWorkspaces(t.Context(), scope, "", true)
	if err != nil || len(proj.details) != 0 {
		t.Fatalf("empty chatID got (%+v, %v)", proj, err)
	}
	// With nil WorkerWorkspaces service, returns empty without error.
	proj, err = server.Trees.chatWorkerWorkspaces(t.Context(), scope, uuid.NewString(), true)
	if err != nil || len(proj.details) != 0 {
		t.Fatalf("nil WorkerWorkspaces got (%+v, %v)", proj, err)
	}
	// With non-nil WorkerWorkspaces service, rejects non-UUID chatID.
	server.Workspace.WorkerWorkspaces = workerworkspace.New(workerworkspace.Dependencies{})
	if _, err := server.Trees.chatWorkerWorkspaces(t.Context(), scope, "not-a-uuid", true); err == nil {
		t.Fatal("expected error for non-UUID chatID")
	}

	// 2. selectTreeChat: identical outside & workers skips replacement; changed workers replaces cleanly.
	req := wire.SourceTreeViewCreate{
		Kind:        "tree",
		OperationID: uuid.NewString(),
		ClientID:    "window:test",
		WorkspaceID: p.WorkspaceID(),
		Intent:      wire.SourceTreeIntent{IncludeWorkers: true},
	}
	view := server.Trees.newTreeView(scope, p, req, chatLocationProjection{}, workerWorkspaceProjection{})
	t.Cleanup(view.close)

	// Identical (empty outside, empty workers) -> returns nil and updates ChatID.
	err = server.Trees.selectTreeChat(t.Context(), view, "")
	testutil.FailErr(t, "selectTreeChat identical", err)

	// Seed a worker on the view, then switch to empty chat -> hits !workersSame and clears workers.
	key1 := uuid.NewString()
	view.mu.Lock()
	view.navigation.workers = []wire.WorkerWorkspaceDescriptor{
		{WorkspaceKey: key1, BindingJobID: "job-1", State: wire.WorkerWorkspaceStateReady, Incarnation: "inc-1"},
	}
	view.mu.Unlock()
	_, err = view.navigation.tree.ReplaceWorkerWorkspaces(t.Context(), []sourcetree.WorkerWorkspace{
		{WorkspaceKey: key1, BindingJobID: "job-1", Label: "alpha", State: workerworkspace.StateReady, Incarnation: "inc-1"},
	})
	testutil.FailErr(t, "seed worker on tree", err)

	// Exercise worker notice & lifecycle handlers directly while worker is present.
	server.Trees.handleWorkerSourceNotice(view, sourcefeed.Notice{
		WorkspaceKind: wire.SourceWorkspaceKindWorker,
		WorkerIDs:     []string{"job-1"},
		Changed:       []sourcefeed.Address{{RootID: p.Roots[0].ID, Path: "src/a.go"}},
	})
	server.Trees.handleWorkerSourceNotice(view, sourcefeed.Notice{
		WorkspaceKind: wire.SourceWorkspaceKindWorker,
		WorkerIDs:     []string{"job-1"},
	})
	server.Trees.handleWorkerLifecycleEvent(t.Context(), view, wire.WorkerEvent{
		WorkerID: "job-1",
		Status:   wire.WorkerStatusRunning,
	})
	server.Trees.handleWorkerLifecycleEvent(t.Context(), view, wire.WorkerEvent{
		WorkerID: "job-1",
		Status:   wire.WorkerStatusComplete,
	})

	err = server.Trees.selectTreeChat(t.Context(), view, "")
	testutil.FailErr(t, "selectTreeChat clear workers", err)
	view.mu.Lock()
	remaining := len(view.navigation.workers)
	view.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected workers cleared after selectTreeChat, got %d", remaining)
	}
}

type stubWorkerSessionReader struct {
	fail     atomic.Bool
	sessions map[string]*wire.Session
}

func (r *stubWorkerSessionReader) Get(_ context.Context, id string) (*wire.Session, error) {
	if r.fail.Load() {
		return nil, errors.New("session store unavailable")
	}
	return r.sessions[id], nil
}

type testStaticWorkerResolver struct {
	branchRoot  string
	incarnation string
	rootID      string
	resolves    atomic.Int64
}

func (r *testStaticWorkerResolver) ResolveLive(_ context.Context, _, _ string) (*sourcetree.MountedWorkerWorkspace, error) {
	r.resolves.Add(1)
	return &sourcetree.MountedWorkerWorkspace{
		BranchRoot:  r.branchRoot,
		Incarnation: r.incarnation,
		Roots:       []projectroot.RootRef{{ID: r.rootID, Label: "repo", Path: r.branchRoot, IsPrimary: true}},
		Release:     func() {},
		Compute: func(context.Context) (*workerworkspace.ChangeMarks, error) {
			return workerworkspace.BuildChangeMarks(workspace.WorkerTreeChangeSet{}), nil
		},
	}, nil
}

func TestSecondChatEventsDoZeroDescriptorReadsAndZeroEnumerations(t *testing.T) {
	server := newSourceHandlerFixture(t)
	p := sourceViewFixtureProject(t, server)
	owner := testutil.HostOwner()
	scope := pagedview.Scope{Person: owner.ID, Project: p.ID}

	chat1ID := uuid.NewString()
	chat2ID := uuid.NewString()
	incReg := branchgen.New()
	sessions := &stubWorkerSessionReader{
		sessions: map[string]*wire.Session{
			chat1ID: {ID: chat1ID, ProjectID: p.ID, OwnerPersonID: owner.ID},
			chat2ID: {ID: chat2ID, ProjectID: p.ID, OwnerPersonID: owner.ID},
		},
	}
	wsSvc := workerworkspace.New(workerworkspace.Dependencies{
		Sessions:     sessions,
		Workers:      server.Workspace.Workers,
		Incarnations: incReg,
	})
	server.Workspace.WorkerWorkspaces = wsSvc

	key1 := uuid.NewString()
	branch1 := filepath.Clean(t.TempDir())
	branch2 := filepath.Clean(t.TempDir())
	req := wire.SourceTreeViewCreate{
		Kind:        "tree",
		OperationID: uuid.NewString(),
		ClientID:    "window:chat-scope",
		WorkspaceID: p.WorkspaceID(),
		Intent:      wire.SourceTreeIntent{ChatID: chat1ID, IncludeWorkers: true},
	}
	view := server.Trees.newTreeView(scope, p, req, chatLocationProjection{}, workerWorkspaceProjection{
		details: []wire.WorkerWorkspaceDescriptor{
			{WorkspaceKey: key1, BindingJobID: "job-chat1", State: wire.WorkerWorkspaceStateReady, Incarnation: "inc-1"},
		},
		tree: []sourcetree.WorkerWorkspace{
			{WorkspaceKey: key1, BindingJobID: "job-chat1", Label: "alpha", State: workerworkspace.StateReady, Incarnation: "inc-1"},
		},
		branchRoots:    map[string]struct{}{branch1: {}},
		familySessions: map[string]struct{}{chat1ID: {}},
	})
	t.Cleanup(view.close)

	beforeLookups := wsSvc.Stats().FamilyLookups

	// 1. Second chat's incarnation advance must not trigger descriptor reads.
	incReg.Advance(branch2)
	if view.ownsWorkerBranchRoot(branch2) {
		t.Fatal("chat1 view should not own chat2 branch root")
	}

	// 2. Second chat's worker lifecycle event must do zero descriptor reads.
	server.Trees.handleWorkerLifecycleEvent(t.Context(), view, wire.WorkerEvent{
		WorkerID:        "job-chat2",
		ParentSessionID: chat2ID,
		Status:          wire.WorkerStatusComplete,
	})

	// 3. Second chat's worker-kind source notice must do zero descriptor reads or refreshes.
	server.Trees.handleWorkerSourceNotice(view, sourcefeed.Notice{
		WorkspaceKind: wire.SourceWorkspaceKindWorker,
		WorkerIDs:     []string{"job-chat2"},
		Changed:       []sourcefeed.Address{{RootID: p.Roots[0].ID, Path: "other.go"}},
	})

	if got := wsSvc.Stats().FamilyLookups - beforeLookups; got != 0 {
		t.Fatalf("second chat events caused %d descriptor reads in chat1 view, want 0", got)
	}
}

func TestRefreshTreeWorkersFailureMarksUnavailableAndNextSuccessClearsIt(t *testing.T) {
	server := newSourceHandlerFixture(t)
	p := sourceViewFixtureProject(t, server)
	owner := testutil.HostOwner()
	scope := pagedview.Scope{Person: owner.ID, Project: p.ID}

	chatID := uuid.NewString()
	sessions := &stubWorkerSessionReader{
		sessions: map[string]*wire.Session{
			chatID: {ID: chatID, ProjectID: p.ID, OwnerPersonID: owner.ID},
		},
	}
	server.Workspace.WorkerWorkspaces = workerworkspace.New(workerworkspace.Dependencies{
		Sessions: sessions,
		Workers:  server.Workspace.Workers,
	})

	req := wire.SourceTreeViewCreate{
		Kind:        "tree",
		OperationID: uuid.NewString(),
		ClientID:    "window:unavail",
		WorkspaceID: p.WorkspaceID(),
		Intent:      wire.SourceTreeIntent{ChatID: chatID, IncludeWorkers: true},
	}
	view := server.Trees.newTreeView(scope, p, req, chatLocationProjection{}, workerWorkspaceProjection{
		familySessions: map[string]struct{}{chatID: {}},
	})
	t.Cleanup(view.close)

	// Failure sets typed workers_unavailable state on view and snapshot.
	sessions.fail.Store(true)
	server.Trees.refreshTreeWorkers(t.Context(), view)
	snap, err := view.snapshot(t.Context())
	testutil.FailErr(t, "snapshot while unavailable", err)
	if snap.Tree == nil || !snap.Tree.WorkersUnavailable {
		t.Fatalf("expected workers_unavailable=true after failed refresh, got %+v", snap.Tree)
	}

	// Next successful refresh clears workers_unavailable.
	sessions.fail.Store(false)
	server.Trees.refreshTreeWorkers(t.Context(), view)
	snap, err = view.snapshot(t.Context())
	testutil.FailErr(t, "snapshot after recovery", err)
	if snap.Tree == nil || snap.Tree.WorkersUnavailable {
		t.Fatalf("expected workers_unavailable=false after successful refresh, got %+v", snap.Tree)
	}
}

// unreadWorkers lists the jobs of a chat but cannot read their records while fail is set.
type unreadWorkers struct {
	worker.WorkerQueue
	fail *atomic.Bool
}

func (q unreadWorkers) ReadTask(ctx context.Context, id string) (*wire.WorkerTask, bool, error) {
	if q.fail.Load() {
		return nil, false, errors.New("worker record unread")
	}
	return q.WorkerQueue.ReadTask(ctx, id)
}

// The project's files do not depend on the chat's workers, so a worker that
// cannot be read costs only the workers section, however the chat was selected.
func TestFilesOpenWithoutWorkersThatCannotBeRead(t *testing.T) {
	db := testdbfixture.Open(t, "store.db")
	sessions := store.NewSQL(db)
	queue := worker.NewSQLServices(db, 1).Queue
	server := newSourceHandlerFixture(t, func(deps *Deps) {
		deps.SessionStore, deps.ProjectRegistry, deps.Workers = sessions, project.NewSQLRegistry(db), queue
	})
	p := sourceViewFixtureProject(t, server)
	ctx := testdbseed.OwnerCaller(t, t.Context(), db)
	fail := &atomic.Bool{}
	workspaces := workerworkspace.New(workerworkspace.Dependencies{
		Database: db, Sessions: sessions.Sessions, Workers: unreadWorkers{WorkerQueue: queue, fail: fail},
		Branches: queue.Branches, Projects: server.Workspace.ProjectRegistry, Incarnations: branchgen.New(),
	})
	t.Cleanup(workspaces.Close)
	server.Workspace.WorkerWorkspaces = workspaces
	chatWithWorker := func() string {
		chat, err := sessions.Sessions.Create(ctx, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, p.ID)
		testutil.FailErr(t, "create chat", err)
		branch := workertest.NewBranch(t, db)
		testutil.FailErr(t, "write branch metadata", workspace.WriteJobMeta(enginepaths.MetaDirForBranchRoot(branch), workspace.JobMeta{
			Roots:            []workspace.JobMetaRoot{{ID: p.Roots[0].ID, Label: p.Roots[0].Label, Path: p.Roots[0].Path, IsPrimary: true}},
			SnapshotComplete: true,
		}))
		job, err := queue.EnqueueWithProjectID(ctx, p.ID, wire.WorkerTask{
			AgentType: "implementer", Prompt: "w", Brief: "w", ProjectID: p.ID, ParentSessionID: chat.ID, WorkspacePath: p.Roots[0].Path,
			Scope: &wire.TaskScope{Mode: wire.TaskScopeModeWrite, Paths: []string{"."}},
		})
		testutil.FailErr(t, "enqueue worker", err)
		workertest.BindBranch(t, db, job, branch)
		return chat.ID
	}
	first, second := chatWithWorker(), chatWithWorker()
	open := func(chat string) *sourceView {
		created := readSourceViewResponse(t, callSourceViewHandlerAs(t, ctx, server.Views.HandleCreateSourceView, p.ID, "", wire.SourceTreeViewCreate{
			Kind: "tree", ClientID: "window:unread", OperationID: uuid.NewString(), WorkspaceID: p.WorkspaceID(),
			Intent: wire.SourceTreeIntent{ChatID: chat, IncludeWorkers: true},
		}), http.StatusCreated)
		view, release, err := server.Views.sourceViewRegistry().registry.Acquire(pagedview.Scope{Person: testdbseed.OwnerID(t, db), Project: p.ID}, created.Tree.ID)
		testutil.FailErr(t, "hold view", err)
		t.Cleanup(func() { release(); view.close() })
		return view
	}
	check := func(view *sourceView, when, chat string, unavailable bool, workers int) {
		t.Helper()
		state, err := view.snapshot(ctx)
		testutil.FailErr(t, when, err)
		if tree := state.Tree; len(tree.Roots) != 1 || tree.Intent.ChatID != chat || tree.WorkersUnavailable != unavailable || len(tree.WorkerWorkspaces) != workers {
			t.Errorf("%s: %d roots, chat %q, workers unavailable=%v with %d shown", when, len(tree.Roots), tree.Intent.ChatID, tree.WorkersUnavailable, len(tree.WorkerWorkspaces))
		}
	}
	selectChat := func(view *sourceView, chat string) {
		t.Helper()
		testutil.FailErr(t, "select chat", server.Trees.selectTreeChat(ctx, view, chat))
	}

	fail.Store(true)
	view := open(first)
	check(view, "opened", first, true, 0)
	fail.Store(false)
	selectChat(view, first)
	check(view, "tried again", first, false, 1)
	fail.Store(true)
	server.Trees.refreshTreeWorkers(ctx, view)
	check(view, "refreshed", first, true, 1)
	selectChat(view, first)
	check(view, "same chat selected", first, true, 1)
	selectChat(view, second)
	check(view, "other chat selected", second, true, 0)
	fail.Store(false)
	server.Trees.refreshTreeWorkers(ctx, view)
	check(view, "refreshed when readable", second, false, 1)
}

func TestShellWriteWithoutSourceNoticeAppearsAfterRoundFinishedEvent(t *testing.T) {
	server := newSourceHandlerFixture(t)
	p := sourceViewFixtureProject(t, server)
	owner := testutil.HostOwner()
	scope := pagedview.Scope{Person: owner.ID, Project: p.ID}

	chatID := uuid.NewString()
	branchDir := t.TempDir()
	testutil.FailErr(t, "seed initial file", os.WriteFile(filepath.Join(branchDir, "initial.txt"), []byte("init\n"), 0o600))

	key := uuid.NewString()
	rootID := p.Roots[0].ID
	jobID := "job-shell-write"
	resolver := &testStaticWorkerResolver{branchRoot: branchDir, incarnation: "inc-shell-1", rootID: rootID}

	req := wire.SourceTreeViewCreate{
		Kind:        "tree",
		OperationID: uuid.NewString(),
		ClientID:    "window:shell-refresh",
		WorkspaceID: p.WorkspaceID(),
		Intent:      wire.SourceTreeIntent{ChatID: chatID, IncludeWorkers: true},
	}
	view := server.Trees.newTreeView(scope, p, req, chatLocationProjection{}, workerWorkspaceProjection{
		details: []wire.WorkerWorkspaceDescriptor{
			{WorkspaceKey: key, BindingJobID: jobID, State: wire.WorkerWorkspaceStateReady, Incarnation: "inc-shell-1"},
		},
		tree: []sourcetree.WorkerWorkspace{
			{
				WorkspaceKey: key,
				BindingJobID: jobID,
				Label:        "shell-worker",
				State:        workerworkspace.StateReady,
				Incarnation:  "inc-shell-1",
				Roots:        []workerworkspace.Root{{CapturedRootID: rootID, Label: "repo", IsPrimary: true}},
			},
		},
		branchRoots:    map[string]struct{}{filepath.Clean(branchDir): {}},
		familySessions: map[string]struct{}{chatID: {}},
	})
	t.Cleanup(view.close)
	view.navigation.tree.SetWorkerWorkspaceResolver(resolver)

	// Disclose the worker workspace so it is mounted and listed.
	testutil.FailErr(t, "expand worker", view.navigation.tree.Toggle(t.Context(), nil, sourcetree.Address{WorkspaceKey: key, Root: key, Path: "."}, false))
	testutil.WaitFor(t, "initial file listed", func() bool {
		pres, err := view.navigation.tree.Capture(t.Context())
		if err != nil {
			return false
		}
		defer pres.Close()
		frame, err := pres.Frame(t.Context(), sourcetree.FrameRequest{Limit: 50})
		if err != nil {
			return false
		}
		for _, r := range frame.Rows {
			if r.Address == (sourcetree.Address{WorkspaceKey: key, Root: rootID, Path: "initial.txt"}) {
				return true
			}
		}
		return false
	})

	// Simulate a shell write directly to disk with NO worker-kind sourcefeed event.
	testutil.FailErr(t, "shell write", os.WriteFile(filepath.Join(branchDir, "shell-output.txt"), []byte("from shell\n"), 0o600))

	// Round-finished lifecycle event triggers refresh of the disclosed binding, surfacing the shell write.
	server.Trees.handleWorkerLifecycleEvent(t.Context(), view, wire.WorkerEvent{
		WorkerID:        jobID,
		ParentSessionID: chatID,
		Status:          wire.WorkerStatusComplete,
	})
	testutil.WaitFor(t, "shell write surfaces after round-finished event", func() bool {
		pres, err := view.navigation.tree.Capture(t.Context())
		if err != nil {
			return false
		}
		defer pres.Close()
		frame, err := pres.Frame(t.Context(), sourcetree.FrameRequest{Limit: 50})
		if err != nil {
			return false
		}
		for _, r := range frame.Rows {
			if r.Address == (sourcetree.Address{WorkspaceKey: key, Root: rootID, Path: "shell-output.txt"}) {
				return true
			}
		}
		return false
	})
}
