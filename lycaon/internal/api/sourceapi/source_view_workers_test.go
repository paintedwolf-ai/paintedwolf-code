package sourceapi

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/api/workersource"
	"github.com/lycaon/lycaon/internal/branchgen"
	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourcetree"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerworkspace"
	"github.com/lycaon/lycaon/internal/workspace"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestWorkerNoticeUsesOnlyTheNamedFolderOrItsActualJob(t *testing.T) {
	workers := []wire.WorkerWorkspaceDescriptor{
		{WorkspaceKey: "first"},
		{WorkspaceKey: "job-folder", BindingJobID: "job"},
		{WorkspaceKey: "second"},
	}
	if keys := noticeWorkspaces(workers, "", []string{""}); len(keys) != 0 {
		t.Fatalf("an empty job reached %v", keys)
	}
	for _, key := range []string{"first", "second"} {
		if got := noticeWorkspaces(workers, key, []string{"job"}); len(got) != 1 || got[0] != key {
			t.Fatalf("notice for %s reached %v", key, got)
		}
	}
	if got := noticeWorkspaces(workers, "project", []string{"", "job", "job"}); len(got) != 1 || got[0] != "job-folder" {
		t.Fatalf("job notice reached %v", got)
	}
	next := workers[0]
	next.BindingJobID = "bound"
	if workerDescriptorsEqual(workers[:1], []wire.WorkerWorkspaceDescriptor{next}) {
		t.Fatal("a new job binding did not update the folder")
	}
}

func TestWorkerWorkspaceHelpersAndDescriptorMapping(t *testing.T) {
	// workerDescriptorsEqual
	d1 := wire.WorkerWorkspaceDescriptor{WorkspaceKey: "k1", Incarnation: "i1", State: wire.WorkerWorkspaceStateReady}
	d2 := wire.WorkerWorkspaceDescriptor{WorkspaceKey: "k1", Incarnation: "i2", State: wire.WorkerWorkspaceStateReady}
	d3 := wire.WorkerWorkspaceDescriptor{WorkspaceKey: "k1", Incarnation: "i1", State: wire.WorkerWorkspaceStateCleared}
	if !workerDescriptorsEqual([]wire.WorkerWorkspaceDescriptor{d1}, []wire.WorkerWorkspaceDescriptor{d1}) {
		t.Fatal("expected identical descriptor slices to be equal")
	}
	if workerDescriptorsEqual([]wire.WorkerWorkspaceDescriptor{d1}, nil) {
		t.Fatal("expected different lengths to be unequal")
	}
	if workerDescriptorsEqual([]wire.WorkerWorkspaceDescriptor{d1}, []wire.WorkerWorkspaceDescriptor{d2}) {
		t.Fatal("expected different incarnations to be unequal")
	}
	if workerDescriptorsEqual([]wire.WorkerWorkspaceDescriptor{d1}, []wire.WorkerWorkspaceDescriptor{d3}) {
		t.Fatal("expected different states to be unequal")
	}

	cleared := workerworkspace.Descriptor{WorkspaceKey: "k1", Preparation: 2, State: workerworkspace.StateCleared}
	before := workersource.Descriptor(cleared, nil)
	cleared.Preparation++
	after := workersource.Descriptor(cleared, nil)
	if after.Preparation != cleared.Preparation || workerDescriptorsEqual([]wire.WorkerWorkspaceDescriptor{before}, []wire.WorkerWorkspaceDescriptor{after}) {
		t.Fatalf("cleared workspace replacement lost in projection: %+v -> %+v", before, after)
	}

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
	err = server.Trees.selectTreeChat(t.Context(), view, "", nil)
	testutil.FailErr(t, "selectTreeChat identical", err)

	// Seed a worker on the view, then switch to empty chat -> hits !workersSame and clears workers.
	key1 := uuid.NewString()
	view.mu.Lock()
	view.navigation.workers = []wire.WorkerWorkspaceDescriptor{
		{WorkspaceKey: key1, BindingJobID: "job-1", State: wire.WorkerWorkspaceStateReady, Incarnation: "inc-1"},
	}
	view.mu.Unlock()
	_, err = view.navigation.tree.ReplaceWorkerWorkspaces(t.Context(), "", []sourcetree.WorkerWorkspace{
		{WorkspaceKey: key1, BindingJobID: "job-1", Label: "alpha", State: workerworkspace.StateReady, Incarnation: "inc-1"},
	})
	testutil.FailErr(t, "seed worker on tree", err)

	// Exercise worker notice & lifecycle handlers directly while worker is present.
	server.Trees.handleWorkerSourceNotice(view, "", sourcefeed.Notice{
		WorkspaceKind: wire.SourceWorkspaceKindWorker,
		WorkerIDs:     []string{"job-1"},
		Changed:       []sourcefeed.Address{{RootID: p.Roots[0].ID, Path: "src/a.go"}},
	})
	server.Trees.handleWorkerSourceNotice(view, "", sourcefeed.Notice{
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

	err = server.Trees.selectTreeChat(t.Context(), view, "", nil)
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

func (r *testStaticWorkerResolver) ResolveLive(_ context.Context, _ pagedview.Scope, _ string, _ sourcetree.WorkerWorkspace) (*sourcetree.MountedWorkerWorkspace, error) {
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
		Tasks:        server.Workspace.Tasks,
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
	server.Trees.handleWorkerSourceNotice(view, "", sourcefeed.Notice{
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
		Tasks:    server.Workspace.Tasks,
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

func TestSavedChatDisclosuresApplyOnlyForUnsetFoldersAndNeverOverwriteUserClose(t *testing.T) {
	server := newSourceHandlerFixture(t)
	p := sourceViewFixtureProject(t, server)
	owner := testutil.HostOwner()
	scope := pagedview.Scope{Person: owner.ID, Project: p.ID}

	chatID := uuid.NewString()
	wsKey1 := uuid.NewString()
	wsKey2 := uuid.NewString()
	rootID := p.Roots[0].ID

	// Create view with saved disclosures for wsKey1 (already listed) and wsKey2 (not listed yet).
	saved := []wire.SourceTreeDisclosure{
		{Address: wire.SourceTreeAddress{WorkspaceKey: wsKey1, RootID: wsKey1, Path: "."}, Open: true},
		{Address: wire.SourceTreeAddress{WorkspaceKey: wsKey2, RootID: wsKey2, Path: "."}, Open: true},
	}
	workers1 := workerWorkspaceProjection{
		details: []wire.WorkerWorkspaceDescriptor{
			{WorkspaceKey: wsKey1, BindingJobID: "job-1", State: wire.WorkerWorkspaceStateReady, Incarnation: "inc-1"},
		},
		tree: []sourcetree.WorkerWorkspace{
			{
				WorkspaceKey: wsKey1,
				BindingJobID: "job-1",
				Label:        "worker-1",
				State:        workerworkspace.StateReady,
				Incarnation:  "inc-1",
				Roots:        []workerworkspace.Root{{CapturedRootID: rootID, Label: "repo", IsPrimary: true}},
			},
		},
		familySessions: map[string]struct{}{chatID: {}},
	}
	known, pending, err := partitionChatDisclosures(rootIDsOfProject(p), nil, workers1.tree, saved)
	testutil.FailErr(t, "partition saved disclosures", err)
	if len(known) != 1 || known[0].Address.WorkspaceKey != wsKey1 || len(pending) != 1 || pending[0].Address.WorkspaceKey != wsKey2 {
		t.Fatalf("partition = (known=%+v, pending=%+v), want wsKey1 known and wsKey2 pending", known, pending)
	}

	req := wire.SourceTreeViewCreate{
		Kind:        "tree",
		OperationID: uuid.NewString(),
		ClientID:    "window:saved-disclosures",
		WorkspaceID: p.WorkspaceID(),
		Intent:      wire.SourceTreeIntent{ChatID: chatID, IncludeWorkers: true, Disclosures: known},
	}
	view := server.Trees.newTreeView(scope, p, req, chatLocationProjection{}, workers1)
	t.Cleanup(view.close)
	view.navigation.pendingSavedDisclosures = pending
	testutil.FailErr(t, "apply initial disclosures", view.navigation.tree.Disclose(t.Context(), nil, treeDisclosures(known)...))

	// wsKey1 is open from creation.
	if !view.navigation.tree.Rules().At(sourcetree.Address{WorkspaceKey: wsKey1, Root: wsKey1, Path: "."}).Open {
		t.Fatal("expected wsKey1 to be open from initial disclosures")
	}

	// User closes wsKey1.
	testutil.FailErr(t, "user closes wsKey1", view.navigation.tree.Disclose(t.Context(), nil, sourcetree.IntentEntry{
		Address:    sourcetree.Address{WorkspaceKey: wsKey1, Root: wsKey1, Path: "."},
		Disclosure: sourcetree.Disclosure{Open: false},
	}))

	// Now wsKey2 appears on a same-chat refresh. wsKey2 opens (it had no rule), while wsKey1 stays closed.
	workers2 := workerWorkspaceProjection{
		details: append(workers1.details, wire.WorkerWorkspaceDescriptor{
			WorkspaceKey: wsKey2, BindingJobID: "job-2", State: wire.WorkerWorkspaceStateReady, Incarnation: "inc-2",
		}),
		tree: append(workers1.tree, sourcetree.WorkerWorkspace{
			WorkspaceKey: wsKey2,
			BindingJobID: "job-2",
			Label:        "worker-2",
			State:        workerworkspace.StateReady,
			Incarnation:  "inc-2",
			Roots:        []workerworkspace.Root{{CapturedRootID: rootID, Label: "repo", IsPrimary: true}},
		}),
		familySessions: map[string]struct{}{chatID: {}},
	}
	testutil.FailErr(t, "install updated workers", view.installTreeChat(t.Context(), chatID, chatLocationProjection{}, workers2, nil))

	rules := view.navigation.tree.Rules()
	if rules.At(sourcetree.Address{WorkspaceKey: wsKey1, Root: wsKey1, Path: "."}).Open {
		t.Fatal("user-closed wsKey1 was reopened")
	}
	if !rules.At(sourcetree.Address{WorkspaceKey: wsKey2, Root: wsKey2, Path: "."}).Open {
		t.Fatal("newly listed wsKey2 did not receive its pending saved open disclosure")
	}

	// DiscloseIfUnset never overwrites the user's explicit close on wsKey1.
	testutil.FailErr(t, "DiscloseIfUnset on closed wsKey1", view.navigation.tree.DiscloseIfUnset(t.Context(), sourcetree.IntentEntry{
		Address:    sourcetree.Address{WorkspaceKey: wsKey1, Root: wsKey1, Path: "."},
		Disclosure: sourcetree.Disclosure{Open: true},
	}))
	if view.navigation.tree.Rules().At(sourcetree.Address{WorkspaceKey: wsKey1, Root: wsKey1, Path: "."}).Open {
		t.Fatal("DiscloseIfUnset overwrote an explicit user close")
	}
}
