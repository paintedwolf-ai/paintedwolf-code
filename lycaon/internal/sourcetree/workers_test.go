package sourcetree

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workerworkspace"
	"github.com/lycaon/lycaon/internal/workspace"
)

type stubWorkerResolver struct {
	mu           sync.Mutex
	resolveCalls atomic.Int64
	activeLeases atomic.Int64
	computeCalls atomic.Int64
	byKey        map[string]struct {
		branchRoot  string
		incarnation string
		roots       []projectroot.RootRef
		marks       *workerworkspace.ChangeMarks
		computeErr  error
	}
}

func (r *stubWorkerResolver) ResolveLive(_ context.Context, _ pagedview.Scope, _ string, ws WorkerWorkspace) (*MountedWorkerWorkspace, error) {
	r.resolveCalls.Add(1)
	r.mu.Lock()
	entry, ok := r.byKey[ws.WorkspaceKey]
	r.mu.Unlock()
	if !ok {
		return nil, ErrUnknownRoot
	}
	r.activeLeases.Add(1)
	var releaseOnce sync.Once
	return &MountedWorkerWorkspace{
		BranchRoot:  entry.branchRoot,
		Incarnation: entry.incarnation,
		Roots:       append([]projectroot.RootRef(nil), entry.roots...),
		Release: func() {
			releaseOnce.Do(func() { r.activeLeases.Add(-1) })
		},
		Compute: func(context.Context) (*workerworkspace.ChangeMarks, error) {
			r.computeCalls.Add(1)
			if entry.computeErr != nil {
				return workerworkspace.UnavailableChangeMarks(), entry.computeErr
			}
			if entry.marks != nil {
				return entry.marks, nil
			}
			return workerworkspace.BuildChangeMarks(workspace.WorkerTreeChangeSet{}), nil
		},
	}, nil
}

func TestWorkerWorkspaces100CollapsedTakeZeroLeasesAndExpandReleasesCleanly(t *testing.T) {
	view, _ := viewFixture(t)
	resolver := &stubWorkerResolver{byKey: make(map[string]struct {
		branchRoot  string
		incarnation string
		roots       []projectroot.RootRef
		marks       *workerworkspace.ChangeMarks
		computeErr  error
	})}
	view.SetWorkerWorkspaceResolver(resolver)

	workspaces := make([]WorkerWorkspace, 0, 100)
	for i := range 100 {
		key := uuid.NewString()
		dir := t.TempDir()
		rootID := uuid.NewString()
		if i < 2 {
			testutil.FailErr(t, "write worker file", os.WriteFile(filepath.Join(dir, "config.ts"), []byte("worker"), 0o600))
		}
		inc := "inc_" + key[:8]
		resolver.byKey[key] = struct {
			branchRoot  string
			incarnation string
			roots       []projectroot.RootRef
			marks       *workerworkspace.ChangeMarks
			computeErr  error
		}{
			branchRoot:  dir,
			incarnation: inc,
			roots:       []projectroot.RootRef{{ID: rootID, Label: "repo", Path: dir, IsPrimary: true}},
		}
		workspaces = append(workspaces, WorkerWorkspace{
			WorkspaceKey: key,
			Label:        "worker-" + key[:6],
			State:        workerworkspace.StateReady,
			Incarnation:  inc,
			Roots:        []workerworkspace.Root{{CapturedRootID: rootID, Label: "repo", IsPrimary: true}},
		})
	}

	changed, err := view.ReplaceWorkerWorkspaces(t.Context(), "chat", workspaces)
	testutil.FailErr(t, "install 100 collapsed workspaces", err)
	if !changed {
		t.Fatal("expected worker workspaces to change")
	}

	frame, err := frameForTest(t, view, t.Context(), FrameRequest{Limit: 200})
	testutil.FailErr(t, "read frame with 100 collapsed workspaces", err)
	if resolver.resolveCalls.Load() != 0 || resolver.activeLeases.Load() != 0 || resolver.computeCalls.Load() != 0 {
		t.Fatalf("collapsed workspaces must take 0 leases/computes, got resolve=%d active=%d compute=%d",
			resolver.resolveCalls.Load(), resolver.activeLeases.Load(), resolver.computeCalls.Load())
	}
	if len(frame.Sections) != 2 || frame.Sections[0].Kind != SectionProject || frame.Sections[1].Kind != SectionWorkers {
		t.Fatalf("sections = %+v, want project + workers", frame.Sections)
	}

	// Expand two workspaces.
	for i := range 2 {
		addr := Address{WorkspaceKey: workspaces[i].WorkspaceKey, Root: workspaces[i].WorkspaceKey, Path: "."}
		testutil.FailErr(t, "expand workspace", view.Toggle(t.Context(), nil, addr, false))
	}
	if resolver.resolveCalls.Load() != 2 || resolver.activeLeases.Load() != 2 {
		t.Fatalf("after expanding 2 workspaces: resolve=%d active=%d, want 2/2",
			resolver.resolveCalls.Load(), resolver.activeLeases.Load())
	}

	// Collapse both workspaces -> leases return to baseline (0).
	for i := range 2 {
		addr := Address{WorkspaceKey: workspaces[i].WorkspaceKey, Root: workspaces[i].WorkspaceKey, Path: "."}
		testutil.FailErr(t, "collapse workspace", view.Toggle(t.Context(), nil, addr, false))
	}
	if resolver.activeLeases.Load() != 0 {
		t.Fatalf("after collapsing both workspaces: activeLeases = %d, want 0", resolver.activeLeases.Load())
	}
}

func TestWorkerWorkspacesMarksAncestorsAndLocate(t *testing.T) {
	view, _ := viewFixture(t)
	outsideDir := t.TempDir()
	testutil.FailErr(t, "write outside file", os.WriteFile(filepath.Join(outsideDir, "config-outside.ts"), []byte("out"), 0o600))
	outside := Root{Root: sourcecatalog.Root{ID: uuid.NewString(), Path: outsideDir, OnDemand: true}, Label: "Outside"}
	_, err := view.ReplaceOnDemandRoots(t.Context(), []Root{outside})
	testutil.FailErr(t, "set outside root", err)

	wsADir := t.TempDir()
	testutil.FailErr(t, "mkdir src", os.MkdirAll(filepath.Join(wsADir, "src"), 0o755))
	testutil.FailErr(t, "write added", os.WriteFile(filepath.Join(wsADir, "src", "added.ts"), []byte("a"), 0o600))
	testutil.FailErr(t, "write config", os.WriteFile(filepath.Join(wsADir, "src", "config.ts"), []byte("c"), 0o600))
	testutil.FailErr(t, "write moved", os.WriteFile(filepath.Join(wsADir, "src", "renamed.ts"), []byte("r"), 0o600))
	testutil.FailErr(t, "write clean", os.WriteFile(filepath.Join(wsADir, "clean.ts"), []byte("u"), 0o600))

	keyA := uuid.NewString()
	rootA := uuid.NewString()
	keyB := uuid.NewString()
	rootB := uuid.NewString()
	keyFailing := uuid.NewString()
	rootFailing := uuid.NewString()
	keyGone := uuid.NewString()

	failingDir := t.TempDir()
	testutil.FailErr(t, "write failing file", os.WriteFile(filepath.Join(failingDir, "f.ts"), []byte("f"), 0o600))

	resolver := &stubWorkerResolver{byKey: map[string]struct {
		branchRoot  string
		incarnation string
		roots       []projectroot.RootRef
		marks       *workerworkspace.ChangeMarks
		computeErr  error
	}{
		keyA: {
			branchRoot:  wsADir,
			incarnation: "inc_a_1",
			roots:       []projectroot.RootRef{{ID: rootA, Label: "repo", Path: wsADir, IsPrimary: true}},
			marks: workerworkspace.BuildChangeMarks(workspace.WorkerTreeChangeSet{
				Files: []workspace.WorkerFileChange{
					{RootID: rootA, Path: "src/added.ts", Kind: workspace.WorkerChangeAdded},
					{RootID: rootA, Path: "src/config.ts", Kind: workspace.WorkerChangeChanged},
					{RootID: rootA, Path: "src/renamed.ts", Kind: workspace.WorkerChangeRenamed, RenamedFrom: "src/old.ts"},
				},
				Deleted:         1,
				UnmappedChanges: 1,
			}),
		},
		keyB: {
			branchRoot:  t.TempDir(),
			incarnation: "inc_b_1",
			roots:       []projectroot.RootRef{{ID: rootB, Label: "repo", Path: t.TempDir(), IsPrimary: true}},
		},
		keyFailing: {
			branchRoot:  failingDir,
			incarnation: "inc_f_1",
			roots:       []projectroot.RootRef{{ID: rootFailing, Label: "repo", Path: failingDir, IsPrimary: true}},
			computeErr:  errors.New("producer failed"),
		},
	}}
	view.SetWorkerWorkspaceResolver(resolver)

	_, err = view.ReplaceWorkerWorkspaces(t.Context(), "chat", []WorkerWorkspace{
		{WorkspaceKey: keyA, Label: "worker-alpha", State: workerworkspace.StateReady, Incarnation: "inc_a_1",
			Roots: []workerworkspace.Root{{CapturedRootID: rootA, Label: "repo", IsPrimary: true}}},
		{WorkspaceKey: keyB, Label: "worker-beta-config", State: workerworkspace.StateReady, Incarnation: "inc_b_1",
			Roots: []workerworkspace.Root{{CapturedRootID: rootB, Label: "repo", IsPrimary: true}}},
		{WorkspaceKey: keyFailing, Label: "worker-fail", State: workerworkspace.StateReady, Incarnation: "inc_f_1",
			Roots: []workerworkspace.Root{{CapturedRootID: rootFailing, Label: "repo", IsPrimary: true}}},
		{WorkspaceKey: keyGone, Label: "worker-gone", State: workerworkspace.StateGone},
	})
	testutil.FailErr(t, "install workspaces", err)

	// Expand A and src inside A, and expand failing workspace. Leave B collapsed!
	testutil.FailErr(t, "expand A", view.Disclose(t.Context(), nil,
		IntentEntry{Address: Address{WorkspaceKey: keyA, Root: keyA, Path: "."}, Disclosure: Disclosure{Open: true}},
		IntentEntry{Address: Address{WorkspaceKey: keyA, Root: rootA, Path: "src"}, Disclosure: Disclosure{Open: true}},
		IntentEntry{Address: Address{WorkspaceKey: keyFailing, Root: keyFailing, Path: "."}, Disclosure: Disclosure{Open: true}},
	))

	var frame Frame
	testutil.WaitFor(t, "worker A and failing workspace settle with marks", func() bool {
		f, fErr := frameForTest(t, view, t.Context(), FrameRequest{Limit: 100})
		if fErr != nil {
			return false
		}
		frame = f
		var sawAdded, sawFail bool
		for _, row := range f.Rows {
			if row.Address == (Address{WorkspaceKey: keyA, Root: rootA, Path: "src/added.ts"}) && row.WorkerChange == workspace.WorkerChangeAdded {
				sawAdded = true
			}
			if row.Address == (Address{WorkspaceKey: keyFailing, Root: keyFailing, Path: "."}) && row.ChangesUnavailable {
				sawFail = true
			}
		}
		return sawAdded && sawFail
	})

	// Gone workspace must be absent.
	for _, row := range frame.Rows {
		if row.WorkspaceKey == keyGone {
			t.Fatalf("gone workspace should not appear in tree: %+v", row)
		}
	}

	// Verify 3 sections: project, outside, workers.
	if len(frame.Sections) != 3 ||
		frame.Sections[0].Kind != SectionProject ||
		frame.Sections[1].Kind != SectionOutside ||
		frame.Sections[2].Kind != SectionWorkers {
		t.Fatalf("sections = %+v, want project, outside, workers", frame.Sections)
	}

	// Verify marks on A's rows.
	byAddr := make(map[Address]Row, len(frame.Rows))
	for _, r := range frame.Rows {
		byAddr[r.Address] = r
	}
	wsARow := byAddr[Address{WorkspaceKey: keyA, Root: keyA, Path: "."}]
	if wsARow.Kind != "workspace" || wsARow.ChangeSummary == nil || wsARow.ChangeSummary.Changed != 3 || wsARow.ChangeSummary.Deleted != 1 || wsARow.ChangeSummary.UnmappedChanges != 1 {
		t.Fatalf("wsA row = %+v, want summary changed=3 deleted=1 unmapped=1", wsARow)
	}
	srcRow := byAddr[Address{WorkspaceKey: keyA, Root: rootA, Path: "src"}]
	if !srcRow.ContainsChanges || srcRow.WorkerChange != "" {
		t.Fatalf("src dir row = %+v, want contains_changes=true and empty worker_change", srcRow)
	}
	renRow := byAddr[Address{WorkspaceKey: keyA, Root: rootA, Path: "src/renamed.ts"}]
	if renRow.WorkerChange != workspace.WorkerChangeRenamed || renRow.RenamedFrom != "src/old.ts" {
		t.Fatalf("renamed.ts row = %+v, want renamed from src/old.ts", renRow)
	}
	cleanRow := byAddr[Address{WorkspaceKey: keyA, Root: rootA, Path: "clean.ts"}]
	if cleanRow.WorkerChange != "" {
		t.Fatalf("clean.ts row = %+v, want empty worker_change", cleanRow)
	}

	assertWorkerLocateAndIncarnationRefresh(t, view, resolver, frame, keyA, rootA, keyB, rootB)
}

func assertWorkerLocateAndIncarnationRefresh(
	t *testing.T,
	view *View,
	resolver *stubWorkerResolver,
	frame Frame,
	keyA, rootA, keyB, rootB string,
) {
	t.Helper()

	// Sticky ancestors for src/config.ts inside A must start at workspace row and never cross sections.
	pres, err := view.Capture(t.Context())
	testutil.FailErr(t, "capture presentation", err)
	defer pres.Close()
	loc, _, err := pres.Locate(t.Context(), Address{WorkspaceKey: keyA, Root: rootA, Path: "src/config.ts"})
	testutil.FailErr(t, "locate worker file", err)
	if !loc.Visible {
		t.Fatalf("expected src/config.ts visible, got %+v", loc)
	}
	deepFrame, err := pres.Frame(t.Context(), FrameRequest{Offset: loc.Index, Limit: 5})
	testutil.FailErr(t, "frame at worker file", err)
	if len(deepFrame.Ancestors) != 2 ||
		deepFrame.Ancestors[0].Kind != "workspace" ||
		deepFrame.Ancestors[0].Address != (Address{WorkspaceKey: keyA, Root: keyA, Path: "."}) ||
		deepFrame.Ancestors[1].Address != (Address{WorkspaceKey: keyA, Root: rootA, Path: "src"}) {
		t.Fatalf("ancestors = %+v, want [workspace A, src]", deepFrame.Ancestors)
	}

	// Locate inside collapsed B resolves to workspace B row, not visible, with 0 leases for B.
	locB, _, err := pres.Locate(t.Context(), Address{WorkspaceKey: keyB, Root: rootB, Path: "anything.ts"})
	testutil.FailErr(t, "locate inside collapsed B", err)
	if locB.Visible || locB.Address != (Address{WorkspaceKey: keyB, Root: keyB, Path: "."}) {
		t.Fatalf("collapsed B locate = %+v, want workspace B row visible=false", locB)
	}

	// Verify lane refresh / incarnation change keeps one row and updates prefix proof.
	prefixBefore := frame.Prefix
	resolver.mu.Lock()
	entryA := resolver.byKey[keyA]
	entryA.incarnation = "inc_a_2"
	resolver.byKey[keyA] = entryA
	resolver.mu.Unlock()
	_, err = view.ReplaceWorkerWorkspaces(t.Context(), "chat", []WorkerWorkspace{
		{WorkspaceKey: keyA, Label: "worker-alpha", State: workerworkspace.StateReady, Incarnation: "inc_a_2",
			Roots: []workerworkspace.Root{{CapturedRootID: rootA, Label: "repo", IsPrimary: true}}},
	})
	testutil.FailErr(t, "lane refresh incarnation change", err)
	testutil.WaitFor(t, "incarnation update settles", func() bool {
		f, fErr := frameForTest(t, view, t.Context(), FrameRequest{Limit: 100, Retain: []FramePrefix{*prefixBefore}})
		if fErr != nil {
			return false
		}
		for _, r := range f.Rows {
			if r.Kind == "workspace" && r.WorkspaceKey == keyA && r.Incarnation == "inc_a_2" {
				if f.RetainedPrefix != nil {
					t.Errorf("prefix proof should not be retained across incarnation change")
				}
				return true
			}
		}
		return false
	})
}

func TestWorkerWorkspacesConcurrentViewsAndExpiredPresentationReleaseLeases(t *testing.T) {
	t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
	root := sourcecatalog.Root{ID: "root", Path: t.TempDir()}
	testutil.FailErr(t, "write project file", os.WriteFile(filepath.Join(root.Path, "main.go"), []byte("package main\n"), 0o600))
	catalog := sourcecatalog.New()
	t.Cleanup(func() { testutil.FailErr(t, "drain catalog", catalog.Drain(context.Background())) })

	wsDir := t.TempDir()
	testutil.FailErr(t, "write worker file", os.WriteFile(filepath.Join(wsDir, "app.ts"), []byte("worker\n"), 0o600))
	key := uuid.NewString()
	rootID := uuid.NewString()

	resolver := &stubWorkerResolver{byKey: map[string]struct {
		branchRoot  string
		incarnation string
		roots       []projectroot.RootRef
		marks       *workerworkspace.ChangeMarks
		computeErr  error
	}{
		key: {
			branchRoot:  wsDir,
			incarnation: "inc_shared_1",
			roots:       []projectroot.RootRef{{ID: rootID, Label: "repo", Path: wsDir, IsPrimary: true}},
		},
	}}

	scope := pagedview.Scope{Person: "person", Project: "project", Workspace: "workspace"}
	view1 := New(t.Context(), scope, []Root{{Root: root, Label: "Source"}}, catalog, nil)
	view2 := New(t.Context(), scope, []Root{{Root: root, Label: "Source"}}, catalog, nil)
	defer view2.Close()

	wsList := []WorkerWorkspace{{
		WorkspaceKey: key,
		Label:        "worker-shared",
		State:        workerworkspace.StateReady,
		Incarnation:  "inc_shared_1",
		Roots:        []workerworkspace.Root{{CapturedRootID: rootID, Label: "repo", IsPrimary: true}},
	}}
	view1.SetWorkerWorkspaceResolver(resolver)
	view2.SetWorkerWorkspaceResolver(resolver)
	_, err := view1.ReplaceWorkerWorkspaces(t.Context(), "chat", wsList)
	testutil.FailErr(t, "install view1 workers", err)
	_, err = view2.ReplaceWorkerWorkspaces(t.Context(), "chat", wsList)
	testutil.FailErr(t, "install view2 workers", err)

	addr := Address{WorkspaceKey: key, Root: key, Path: "."}
	testutil.FailErr(t, "expand in view1", view1.Toggle(t.Context(), nil, addr, false))
	if resolver.activeLeases.Load() != 1 {
		t.Fatalf("after view1 expand: activeLeases=%d, want 1", resolver.activeLeases.Load())
	}
	testutil.FailErr(t, "expand in view2", view2.Toggle(t.Context(), nil, addr, false))
	if resolver.activeLeases.Load() != 2 {
		t.Fatalf("after view2 expand: activeLeases=%d, want 2", resolver.activeLeases.Load())
	}

	// Capture a presentation from view1, then expire/close view1 and the presentation.
	var pres1 *Presentation
	testutil.WaitFor(t, "view1 presentation ready", func() bool {
		p, pErr := view1.Capture(t.Context())
		if pErr != nil {
			return false
		}
		pres1 = p
		return true
	})
	view1.Close()
	if resolver.activeLeases.Load() != 1 {
		t.Fatalf("after view1 close: activeLeases=%d, want 1 (view2 still open)", resolver.activeLeases.Load())
	}
	pres1.Close()

	// View2 must still be able to serve frames for its own surrogate root.
	var frame2 Frame
	testutil.WaitFor(t, "view2 still serves worker rows", func() bool {
		f, fErr := frameForTest(t, view2, t.Context(), FrameRequest{Limit: 20})
		if fErr != nil {
			return false
		}
		frame2 = f
		for _, r := range f.Rows {
			if r.Address == (Address{WorkspaceKey: key, Root: rootID, Path: "app.ts"}) {
				return true
			}
		}
		return false
	})
	_ = frame2

	view2.Close()
	if resolver.activeLeases.Load() != 0 {
		t.Fatalf("after both views and presentation close: activeLeases=%d, want 0", resolver.activeLeases.Load())
	}
}

func TestWorkerWorkspacesCollapsedZeroDivergenceAndReplaceOnDemandRoots(t *testing.T) {
	view, projectRoot := viewFixture(t)
	testutil.FailErr(t, "write project file", os.WriteFile(filepath.Join(projectRoot.Path, "main.go"), []byte("package main\n"), 0o600))

	resolver, _, _, _ := installTestWorker(t, view)

	// ReplaceOnDemandRoots (add, replace, remove) must never hold a collapsed workspace's surrogate root.
	outside1 := Root{Root: sourcecatalog.Root{ID: uuid.NewString(), Path: t.TempDir(), OnDemand: true}, Label: "Outside1"}
	outside2 := Root{Root: sourcecatalog.Root{ID: uuid.NewString(), Path: t.TempDir(), OnDemand: true}, Label: "Outside2"}
	_, err := view.ReplaceOnDemandRoots(t.Context(), []Root{outside1})
	testutil.FailErr(t, "add outside1", err)
	_, err = view.ReplaceOnDemandRoots(t.Context(), []Root{outside2})
	testutil.FailErr(t, "replace with outside2", err)
	_, err = view.ReplaceOnDemandRoots(t.Context(), nil)
	testutil.FailErr(t, "clear outside", err)

	_, err = frameForTest(t, view, t.Context(), FrameRequest{Limit: 50})
	testutil.FailErr(t, "read frame", err)

	if resolver.resolveCalls.Load() != 0 || resolver.activeLeases.Load() != 0 || resolver.computeCalls.Load() != 0 {
		t.Fatalf("collapsed workspace acquired lease/compute: resolve=%d active=%d compute=%d",
			resolver.resolveCalls.Load(), resolver.activeLeases.Load(), resolver.computeCalls.Load())
	}
	view.mu.Lock()
	mounts := len(view.workerMounts)
	view.mu.Unlock()
	if mounts != 0 {
		t.Fatalf("ReplaceOnDemandRoots held %d collapsed workspace mounts, want 0", mounts)
	}
}

func TestSectionCoordinatesForZeroOneAndTwoExtraSections(t *testing.T) {
	view, projectRoot := viewFixture(t)
	testutil.FailErr(t, "write project file", os.WriteFile(filepath.Join(projectRoot.Path, "match-project.txt"), []byte("p"), 0o600))

	outsideDir := t.TempDir()
	testutil.FailErr(t, "write outside file", os.WriteFile(filepath.Join(outsideDir, "match-outside.txt"), []byte("o"), 0o600))
	outside := Root{Root: sourcecatalog.Root{ID: uuid.NewString(), Path: outsideDir, OnDemand: true}, Label: "match-outside-root"}

	wsKey := uuid.NewString()
	wsRoot := uuid.NewString()
	ws := WorkerWorkspace{
		WorkspaceKey: wsKey,
		Label:        "match-worker",
		State:        workerworkspace.StateReady,
		Incarnation:  "inc_sec_1",
		Roots:        []workerworkspace.Root{{CapturedRootID: wsRoot, Label: "repo", IsPrimary: true}},
	}

	assertSections := func(label string, got []Section, want []SectionKind) {
		t.Helper()
		if len(got) != len(want) {
			t.Fatalf("%s: sections = %+v, want kinds %v", label, got, want)
		}
		for i := range want {
			if got[i].Kind != want[i] {
				t.Fatalf("%s: sections[%d].Kind = %q, want %q (all=%+v)", label, i, got[i].Kind, want[i], got)
			}
			if i > 0 && got[i].Start <= got[i-1].Start {
				t.Fatalf("%s: non-monotonic section starts: %+v", label, got)
			}
		}
	}

	// 0 extra sections: [project]
	f0, err := frameForTest(t, view, t.Context(), FrameRequest{Limit: 50})
	testutil.FailErr(t, "0 extra", err)
	assertSections("0 extra", f0.Sections, []SectionKind{SectionProject})

	// 1 extra section (outside only): [project, outside]
	_, err = view.ReplaceOnDemandRoots(t.Context(), []Root{outside})
	testutil.FailErr(t, "add outside", err)
	f1o, err := frameForTest(t, view, t.Context(), FrameRequest{Limit: 50})
	testutil.FailErr(t, "1 extra outside", err)
	assertSections("1 extra outside", f1o.Sections, []SectionKind{SectionProject, SectionOutside})

	// 1 extra section (workers only): [project, workers]
	_, err = view.ReplaceOnDemandRoots(t.Context(), nil)
	testutil.FailErr(t, "clear outside", err)
	_, err = view.ReplaceWorkerWorkspaces(t.Context(), "chat", []WorkerWorkspace{ws})
	testutil.FailErr(t, "add worker", err)
	f1w, err := frameForTest(t, view, t.Context(), FrameRequest{Limit: 50})
	testutil.FailErr(t, "1 extra workers", err)
	assertSections("1 extra workers", f1w.Sections, []SectionKind{SectionProject, SectionWorkers})

	// 2 extra sections: [project, outside, workers]
	_, err = view.ReplaceOnDemandRoots(t.Context(), []Root{outside})
	testutil.FailErr(t, "re-add outside", err)
	f2, err := frameForTest(t, view, t.Context(), FrameRequest{Limit: 50})
	testutil.FailErr(t, "2 extra", err)
	assertSections("2 extra", f2.Sections, []SectionKind{SectionProject, SectionOutside, SectionWorkers})
}

func TestOpenWorkerFolderRemountsAfterRecovery(t *testing.T) {
	view, _ := viewFixture(t)
	resolver, key, rootID, _ := installTestWorker(t, view)

	testutil.FailErr(t, "open worker", view.Toggle(t.Context(), nil, Address{WorkspaceKey: key, Root: key, Path: "."}, false))
	if resolver.activeLeases.Load() != 1 {
		t.Fatalf("active leases after open = %d, want 1", resolver.activeLeases.Load())
	}

	_, err := view.ReplaceWorkerWorkspaces(t.Context(), "chat", []WorkerWorkspace{{
		WorkspaceKey: key, Label: "worker", State: workerworkspace.StateRecovering, Incarnation: "inc_1",
		Roots: []workerworkspace.Root{{CapturedRootID: rootID, Label: "repo", IsPrimary: true}},
	}})
	testutil.FailErr(t, "transition to recovering", err)
	if resolver.activeLeases.Load() != 0 {
		t.Fatalf("active leases while recovering = %d, want 0", resolver.activeLeases.Load())
	}

	_, err = view.ReplaceWorkerWorkspaces(t.Context(), "chat", []WorkerWorkspace{{
		WorkspaceKey: key, Label: "worker", State: workerworkspace.StateReady, Incarnation: "inc_1",
		Roots: []workerworkspace.Root{{CapturedRootID: rootID, Label: "repo", IsPrimary: true}},
	}})
	testutil.FailErr(t, "transition back to ready", err)
	if resolver.activeLeases.Load() != 1 {
		t.Fatalf("active leases after recovery = %d, want 1 (open worker folder must remount)", resolver.activeLeases.Load())
	}
}

type gatedWorkerResolver struct {
	mu           sync.Mutex
	activeLeases atomic.Int64
	resolveHook  func(ctx context.Context, ws WorkerWorkspace) error
	byInc        map[string]struct {
		branchRoot string
		roots      []projectroot.RootRef
	}
}

func (r *gatedWorkerResolver) ResolveLive(ctx context.Context, _ pagedview.Scope, _ string, ws WorkerWorkspace) (*MountedWorkerWorkspace, error) {
	if r.resolveHook != nil {
		if err := r.resolveHook(ctx, ws); err != nil {
			return nil, err
		}
	}
	r.mu.Lock()
	entry, ok := r.byInc[ws.Incarnation]
	r.mu.Unlock()
	if !ok {
		return nil, ErrUnknownRoot
	}
	r.activeLeases.Add(1)
	var once sync.Once
	return &MountedWorkerWorkspace{
		BranchRoot:  entry.branchRoot,
		Incarnation: ws.Incarnation,
		Roots:       append([]projectroot.RootRef(nil), entry.roots...),
		Release:     func() { once.Do(func() { r.activeLeases.Add(-1) }) },
		Compute: func(context.Context) (*workerworkspace.ChangeMarks, error) {
			return workerworkspace.BuildChangeMarks(workspace.WorkerTreeChangeSet{}), nil
		},
	}, nil
}

func TestCanceledWorkerToggleDoesNotMutateDisclosureRules(t *testing.T) {
	view, _ := viewFixture(t)
	key, rootID := uuid.NewString(), uuid.NewString()
	wsDir := t.TempDir()
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(wsDir, "file.go"), []byte("x\n"), 0o600))

	entered := make(chan struct{})
	var blockFirst atomic.Bool
	blockFirst.Store(true)
	resolver := &gatedWorkerResolver{
		byInc: map[string]struct {
			branchRoot string
			roots      []projectroot.RootRef
		}{
			"inc_1": {branchRoot: wsDir, roots: []projectroot.RootRef{{ID: rootID, Label: "repo", Path: wsDir, IsPrimary: true}}},
		},
		resolveHook: func(ctx context.Context, _ WorkerWorkspace) error {
			if blockFirst.CompareAndSwap(true, false) {
				close(entered)
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		},
	}
	view.SetWorkerWorkspaceResolver(resolver)
	_, err := view.ReplaceWorkerWorkspaces(t.Context(), "chat", []WorkerWorkspace{{
		WorkspaceKey: key, Label: "worker", State: workerworkspace.StateReady, Incarnation: "inc_1",
		Roots: []workerworkspace.Root{{CapturedRootID: rootID, Label: "repo", IsPrimary: true}},
	}})
	testutil.FailErr(t, "install worker", err)

	view.mu.Lock()
	revBefore := view.revision
	view.mu.Unlock()

	cancelCtx, cancel := context.WithCancel(t.Context())
	toggleDone := make(chan error, 1)
	go func() {
		toggleDone <- view.Toggle(cancelCtx, nil, Address{WorkspaceKey: key, Root: key, Path: "."}, false)
	}()
	testutil.AwaitClosed(t, "ResolveLive entered", entered)
	cancel()
	if err := <-toggleDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Toggle err = %v, want context.Canceled", err)
	}

	view.mu.Lock()
	revAfter := view.revision
	isOpen := view.rules.At(Address{WorkspaceKey: key, Root: key, Path: "."}).Open
	view.mu.Unlock()
	if revAfter != revBefore || isOpen {
		t.Fatalf("canceled toggle mutated state: revChanged=%v isOpen=%v, want false/false", revAfter != revBefore, isOpen)
	}

	// Retrying Toggle must open and mount the worker (not invert to closed).
	testutil.FailErr(t, "retry Toggle", view.Toggle(t.Context(), nil, Address{WorkspaceKey: key, Root: key, Path: "."}, false))
	if resolver.activeLeases.Load() != 1 {
		t.Fatalf("active leases after retry = %d, want 1", resolver.activeLeases.Load())
	}
}

func TestEnsureWorkerMountRejectsStaleIncarnationReplacedDuringResolve(t *testing.T) {
	view, _ := viewFixture(t)
	key := uuid.NewString()
	rootA, rootB := uuid.NewString(), uuid.NewString()
	dirA, dirB := t.TempDir(), t.TempDir()
	testutil.FailErr(t, "write a.go", os.WriteFile(filepath.Join(dirA, "a.go"), []byte("a\n"), 0o600))
	testutil.FailErr(t, "write b.go", os.WriteFile(filepath.Join(dirB, "b.go"), []byte("b\n"), 0o600))

	enteredA, releaseA := make(chan struct{}), make(chan struct{})
	releaseOnce := sync.OnceFunc(func() { close(releaseA) })
	t.Cleanup(releaseOnce)
	resolver := &gatedWorkerResolver{
		byInc: map[string]struct {
			branchRoot string
			roots      []projectroot.RootRef
		}{
			"inc_A": {branchRoot: dirA, roots: []projectroot.RootRef{{ID: rootA, Label: "repo", Path: dirA, IsPrimary: true}}},
			"inc_B": {branchRoot: dirB, roots: []projectroot.RootRef{{ID: rootB, Label: "repo", Path: dirB, IsPrimary: true}}},
		},
		resolveHook: func(_ context.Context, ws WorkerWorkspace) error {
			if ws.Incarnation == "inc_A" {
				close(enteredA)
				<-releaseA
			}
			return nil
		},
	}
	view.SetWorkerWorkspaceResolver(resolver)
	_, err := view.ReplaceWorkerWorkspaces(t.Context(), "chat", []WorkerWorkspace{{
		WorkspaceKey: key, Label: "worker-A", State: workerworkspace.StateReady, Incarnation: "inc_A",
		Roots: []workerworkspace.Root{{CapturedRootID: rootA, Label: "repo", IsPrimary: true}},
	}})
	testutil.FailErr(t, "install worker A", err)

	toggleDone := make(chan error, 1)
	go func() {
		toggleDone <- view.Toggle(t.Context(), nil, Address{WorkspaceKey: key, Root: key, Path: "."}, false)
	}()
	testutil.AwaitClosed(t, "ResolveLive A entered", enteredA)

	// Replace A with B while A is still resolving (no installed mount yet).
	_, err = view.ReplaceWorkerWorkspaces(t.Context(), "chat", []WorkerWorkspace{{
		WorkspaceKey: key, Label: "worker-B", State: workerworkspace.StateReady, Incarnation: "inc_B",
		Roots: []workerworkspace.Root{{CapturedRootID: rootB, Label: "repo", IsPrimary: true}},
	}})
	testutil.FailErr(t, "replace A with B", err)
	releaseOnce()
	testutil.FailErr(t, "toggle completed", <-toggleDone)

	view.mu.Lock()
	mount := view.workerMounts[key]
	view.mu.Unlock()
	if mount == nil || mount.incarnation != "inc_B" {
		inc := "<nil>"
		if mount != nil {
			inc = mount.incarnation
		}
		t.Fatalf("installed mount incarnation = %s, want inc_B", inc)
	}
	if resolver.activeLeases.Load() != 1 {
		t.Fatalf("active leases = %d, want 1 (stale A lease must be released)", resolver.activeLeases.Load())
	}
}
