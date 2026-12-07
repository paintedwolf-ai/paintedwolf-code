package sourceapi

import (
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourcetree"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerworkspace"
	"github.com/lycaon/lycaon/internal/workspace"
	wire "github.com/lycaon/lycaon/pkg/api"
)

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

	// workerWorkspaceLabel fallbacks
	if got := workerWorkspaceLabel(workerworkspace.Descriptor{WorkerName: " alpha "}); got != "alpha" {
		t.Fatalf("label(WorkerName) = %q, want alpha", got)
	}
	if got := workerWorkspaceLabel(workerworkspace.Descriptor{AgentType: " reviewer "}); got != "reviewer" {
		t.Fatalf("label(AgentType) = %q, want reviewer", got)
	}
	if got := workerWorkspaceLabel(workerworkspace.Descriptor{WorkspaceKey: "12345678-aaaa"}); got != "worker-12345678" {
		t.Fatalf("label(WorkspaceKey) = %q, want worker-12345678", got)
	}
	if got := workerWorkspaceLabel(workerworkspace.Descriptor{WorkspaceKey: "short"}); got != "worker" {
		t.Fatalf("label(short) = %q, want worker", got)
	}

	// toWireWorkerWorkspaceDescriptor with nil, ready, and unavailable marks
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
	plain := toWireWorkerWorkspaceDescriptor(desc, nil)
	if len(plain.Roots) != 2 || plain.Roots[1].DisplayPrefix != "@docs/" || plain.ChangeSummary != nil || plain.ChangesUnavailable {
		t.Fatalf("plain descriptor = %+v", plain)
	}
	marks := workerworkspace.BuildChangeMarks(workspace.WorkerTreeChangeSet{
		Files:           []workspace.WorkerFileChange{{RootID: "r1", Path: "a.go", Kind: workspace.WorkerChangeAdded}},
		Deleted:         2,
		UnmappedChanges: 1,
	})
	withMarks := toWireWorkerWorkspaceDescriptor(desc, marks)
	if withMarks.ChangesUnavailable || withMarks.ChangeSummary == nil || withMarks.ChangeSummary.Changed != 1 || withMarks.ChangeSummary.Deleted != 2 || withMarks.ChangeSummary.UnmappedChanges != 1 {
		t.Fatalf("withMarks descriptor = %+v", withMarks)
	}
	withUnavail := toWireWorkerWorkspaceDescriptor(desc, workerworkspace.UnavailableChangeMarks())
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

	// Identical (empty outside, empty workers) -> returns (nil, nil) and updates ChatID.
	prev, err := server.Trees.selectTreeChat(t.Context(), view, "")
	testutil.FailErr(t, "selectTreeChat identical", err)
	if prev != nil {
		t.Fatalf("expected nil previous filter on no-op selectTreeChat, got %v", prev)
	}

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

	// Exercise D29 notice & lifecycle handlers directly while worker is present.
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

	prev, err = server.Trees.selectTreeChat(t.Context(), view, "")
	testutil.FailErr(t, "selectTreeChat clear workers", err)
	if prev != nil {
		prev.Close()
	}
	view.mu.Lock()
	remaining := len(view.navigation.workers)
	view.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("expected workers cleared after selectTreeChat, got %d", remaining)
	}
}
