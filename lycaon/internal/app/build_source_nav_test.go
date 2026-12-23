package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/backgroundwork"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/repomap"
	_ "github.com/lycaon/lycaon/internal/repomap/gtsqueries"
	"github.com/lycaon/lycaon/internal/session/policyfacts"
	"github.com/lycaon/lycaon/internal/session/policyfeedback"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcecatalog/navcapture"
	"github.com/lycaon/lycaon/internal/sourcenav"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkspaceManifestProviderMultiRootBoundaryAndCancellation(t *testing.T) {
	sess := &api.Session{ID: "sess-1", ProjectID: "proj-1"}
	roots := []projectroot.RootRef{
		{ID: "root-a", Path: t.TempDir()},
		{ID: "root-b", Path: t.TempDir()},
	}
	snap := sourcecatalog.Snapshot{
		State:    sourcecatalog.StateReady,
		Revision: 7,
		Entries: []sourcecatalog.Entry{
			{RootID: "root-a", Path: "pkg/a.go", Size: 64},
			{RootID: "root-b", Path: "pkg/b.go", Size: 64},
		},
	}
	provider := workspaceManifestProvider{
		getSession: func(context.Context, string) (*api.Session, error) { return sess, nil },
		getRoots:   func(context.Context, *api.Session) ([]projectroot.RootRef, error) { return roots, nil },
		currentSnapshot: func(_ context.Context, _ string, reqRoots []sourcecatalog.Root) sourcecatalog.Snapshot {
			if len(reqRoots) != 1 || reqRoots[0].ID != "root-a" {
				t.Errorf("expected snapshot request scoped strictly to root-a, got %+v", reqRoots)
			}
			return snap
		},
	}

	ctx := guidance.WithAdvisoryDeliveryMeta(t.Context(), guidance.AdvisoryDeliveryMeta{
		SessionID: "sess-1",
		ProjectID: "proj-1",
	})

	// 1. Multi-root isolation: requesting root-a returns ONLY root-a entries.
	m, ok := provider.SnapshotManifest(ctx, "root-a", "primary")
	if !ok {
		t.Fatal("expected manifest for root-a/primary")
	}
	if len(m.Files) != 1 || m.Files[0].RootID != "root-a" || m.Files[0].Path != "pkg/a.go" {
		t.Fatalf("multi-root leak: got %+v", m.Files)
	}
	if m.Files[0].ContentDigest != "" || m.Files[0].Version.Known {
		t.Fatalf("expected no foreground stat pin when catalog entry has no pin: %+v", m.Files[0])
	}

	checkReachSummaryGrant(t, ctx, provider, roots, m)

	// 2. Entry.Boundary directory marks manifest incomplete even when RootBoundary is false.
	boundaryProvider := workspaceManifestProvider{
		getSession: func(context.Context, string) (*api.Session, error) { return sess, nil },
		getRoots:   func(context.Context, *api.Session) ([]projectroot.RootRef, error) { return roots, nil },
		currentSnapshot: func(context.Context, string, []sourcecatalog.Root) sourcecatalog.Snapshot {
			return sourcecatalog.Snapshot{
				State:    sourcecatalog.StateReady,
				Revision: 8,
				Entries: []sourcecatalog.Entry{
					{RootID: "root-a", Path: "pkg/a.go", Size: 64},
					{RootID: "root-a", Path: "vendor", IsDir: true, Boundary: true},
				},
			}
		},
	}
	bm, ok := boundaryProvider.SnapshotManifest(ctx, "root-a", "primary")
	if !ok || bm.Enumerated || bm.IncompleteReason != "boundary_truncated" {
		t.Fatalf("Entry.Boundary must mark manifest incomplete, got ok=%v enumerated=%v reason=%q", ok, bm.Enumerated, bm.IncompleteReason)
	}

	// 3. Non-primary/overlay view MUST NOT be represented with unrelated live workspace bytes.
	if _, ok := provider.SnapshotManifest(ctx, "root-a", "overlay-branch-1"); ok {
		t.Fatal("overlay view must not be satisfied with live primary workspace bytes")
	}

	// 4. Unattached root or mismatched project is refused.
	if _, ok := provider.SnapshotManifest(ctx, "root-missing", "primary"); ok {
		t.Fatal("unattached root must be refused")
	}
	wrongProjCtx := guidance.WithAdvisoryDeliveryMeta(t.Context(), guidance.AdvisoryDeliveryMeta{
		SessionID: "sess-1",
		ProjectID: "proj-other",
	})
	if _, ok := provider.SnapshotManifest(wrongProjCtx, "root-a", "primary"); ok {
		t.Fatal("project mismatch must be refused")
	}

	// 5. Pre-canceled context returns immediately without querying snapshot.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, ok := provider.SnapshotManifest(canceledCtx, "root-a", "primary"); ok {
		t.Fatal("canceled context must refuse manifest")
	}

	// One inventory must suffice without opening any source files.
	// These paths deliberately do not exist on disk.
	for _, count := range []int{1, 10000} {
		entries := make([]sourcecatalog.Entry, count)
		for i := range entries {
			entries[i] = sourcecatalog.Entry{RootID: "root-a", Path: fmt.Sprintf("dir%02d/file%04d.go", i%50, i), Size: int64(i + 1)}
		}
		calls := 0
		large := provider
		large.currentSnapshot = func(context.Context, string, []sourcecatalog.Root) sourcecatalog.Snapshot {
			calls++
			return sourcecatalog.Snapshot{State: sourcecatalog.StateReady, Revision: 9, Entries: entries}
		}
		lm, ok := large.SnapshotManifest(ctx, "root-a", "primary")
		if !ok || !lm.Enumerated || len(lm.Files) != count || calls != 1 {
			t.Fatalf("manifest: ok=%v files=%d want=%d snapshots=%d", ok, len(lm.Files), count, calls)
		}
		for i, f := range lm.Files {
			e := entries[i]
			if f.RootID != e.RootID || f.Path != e.Path || f.Size != e.Size || f.Version != e.Version || f.ReadBytes == nil {
				t.Fatalf("lost catalog metadata at %d: %+v", i, f)
			}
		}
		stopCtx, stop := context.WithCancel(ctx)
		snapshot := large.currentSnapshot
		large.currentSnapshot = func(ctx context.Context, project string, roots []sourcecatalog.Root) sourcecatalog.Snapshot {
			stop()
			return snapshot(ctx, project, roots)
		}
		if canceled, ok := large.SnapshotManifest(stopCtx, "root-a", "primary"); ok || len(canceled.Files) != 0 || calls != 2 {
			t.Fatalf("canceled inventory yielded %d files from %d snapshots", len(canceled.Files), calls)
		}
	}
}

func checkReachSummaryGrant(t *testing.T, ctx context.Context, provider workspaceManifestProvider, roots []projectroot.RootRef, m navcapture.CaptureManifest) {
	t.Helper()
	if !provider.AllowReachSummary(ctx, m) {
		t.Fatal("current attachment denied")
	}
	differentView := m
	differentView.ViewID = "worktree:other"
	if provider.AllowReachSummary(ctx, differentView) {
		t.Fatal("unmatched view retained summary authority")
	}
	wrongSession := guidance.WithAdvisoryDeliveryMeta(t.Context(), guidance.AdvisoryDeliveryMeta{SessionID: "other", ProjectID: m.ScopeID})
	if _, ok := provider.SnapshotManifest(wrongSession, m.RootID, m.ViewID); ok {
		t.Fatal("session lookup returned the wrong grant")
	}
	// A second live session can access the very same project and root,
	// but it must acquire its own manifest before rendering any counts.
	originalLookup := provider.getSession
	provider.getSession = func(ctx context.Context, session string) (*api.Session, error) {
		if session == "other" {
			return &api.Session{ID: session, ProjectID: m.ScopeID}, nil
		}
		return originalLookup(ctx, session)
	}
	second, ok := provider.SnapshotManifest(wrongSession, m.RootID, m.ViewID)
	if !ok || !provider.AllowReachSummary(wrongSession, second) || provider.AllowReachSummary(ctx, second) {
		t.Fatal("second grant must authorize only its own summary")
	}
	if provider.AllowReachSummary(wrongSession, m) {
		t.Fatal("cross-session counts exposed")
	}
	original := roots[0]
	roots[0].ID = "reattached"
	if provider.AllowReachSummary(ctx, m) {
		t.Fatal("replacement grant retained access to a prior count")
	}
	roots[0] = original
	roots[0].Path = t.TempDir()
	if provider.AllowReachSummary(ctx, m) {
		t.Fatal("moved root retained access to a prior count")
	}
	roots[0] = original
}

// Keep real SQL, disk, renderer and delivery, controlling only foreground
// expiration. The deadline ceiling is exercised under virtual time.
func functionalNavigation(t *testing.T, captures *navcapture.CaptureIndex, manifests sourcenav.ManifestProvider, publisher sourcenav.ReachPublisher) *sourcenav.Service {
	t.Helper()
	return sourcenav.NewServiceWithForegroundDeadline(captures, manifests, publisher, func(ctx context.Context, deadline time.Time) (context.Context, context.CancelFunc) {
		if deadline.IsZero() {
			t.Errorf("invalid requested navigation deadline %v", deadline)
		}
		child, cancel := context.WithCancel(ctx)
		cancelled := false
		t.Cleanup(func() {
			if !cancelled || child.Err() == nil {
				t.Error("foreground navigation context still active")
			}
		})
		return child, func() { cancel(); cancelled = true }
	})
}

func setup63FileSourceNavFixture(t *testing.T) (string, *api.Session, []projectroot.RootRef, sourcenav.EvaluateInput) {
	t.Helper()
	// Warm the Go grammar independently of catalog captures.
	_ = repomap.TagsFromBytes(t.Context(), "warm.go", []byte("package warm\nfunc w() {}\n"))

	rootDir := t.TempDir()
	before := "package pkg\n\nfunc Compute(x int) int {\n\treturn x + 1\n}\n"
	after := "package pkg\n\nfunc Compute(x int) int {\n\treturn x + 2\n}\n"

	testutil.FailErr(t, "mkdir pkg", os.MkdirAll(filepath.Join(rootDir, "pkg"), 0o755))
	testutil.FailErr(t, "mkdir callers", os.MkdirAll(filepath.Join(rootDir, "callers"), 0o755))
	testutil.FailErr(t, "write compute.go", os.WriteFile(filepath.Join(rootDir, "pkg", "compute.go"), []byte(after), 0o644))
	for i := 1; i <= 63; i++ {
		src := fmt.Sprintf("package c%d\n\nfunc Use%d() int {\n\treturn Compute(%d)\n}\n// Compute(99)\nvar marker = \"Compute(99)\"\nvar callback = Compute\n", i, i, i)
		// A disk caller can exceed the foreground revision cap. The call must
		// survive background capture and still be counted on warm lookup.
		if i == 1 {
			src += "// " + strings.Repeat("x", sourcenav.MaxRevisionBytes) + "\n"
		}
		p := filepath.Join(rootDir, "callers", fmt.Sprintf("f%02d.go", i))
		testutil.FailErr(t, "write caller", os.WriteFile(p, []byte(src), 0o644))
	}

	sess := &api.Session{ID: "sess-63", ProjectID: "proj-63"}
	roots := []projectroot.RootRef{{ID: "r1", Path: rootDir}}
	writeIn := sourcenav.EvaluateInput{
		SessionID: sess.ID,
		ProjectID: sess.ProjectID,
		TurnID:    "turn-1",
		CallerID:  sess.ID,
		Observation: guidance.SourceNavObservation{
			InvocationID: "inv-write-1",
			Writes: []guidance.SourceNavCommittedWrite{{
				RootID:         "r1",
				ViewID:         "primary",
				Path:           "pkg/compute.go",
				BeforeRevision: "rev-1",
				AfterRevision:  "rev-2",
				BeforeBytes:    []byte(before),
				AfterBytes:     []byte(after),
			}},
		},
	}
	return rootDir, sess, roots, writeIn
}

type gatedManifest struct {
	workspaceManifestProvider
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (g *gatedManifest) SnapshotManifest(ctx context.Context, root, view string) (navcapture.CaptureManifest, bool) {
	m, ok := g.workspaceManifestProvider.SnapshotManifest(ctx, root, view)
	for i, f := range m.Files {
		if f.Path == "callers/f63.go" {
			m.Files[i].ReadBytes = func(ctx context.Context) ([]byte, error) {
				g.once.Do(func() { close(g.entered) })
				select {
				case <-ctx.Done():
					return nil, ctx.Err()
				case <-g.release:
					return f.ReadBytes(ctx)
				}
			}
		}
	}
	return m, ok
}

// readGeneration goes through the same authorized native reader as a tool.
// Each reopen must observe one whole generation including all matching rows.
func readGeneration(t *testing.T, tc tools.ToolContext, pointer string, matches int, complete bool, required ...string) string {
	t.Helper()
	var data string
	testutil.WaitFor(t, "authorized generation "+pointer, func() bool {
		resolved, err := projectpaths.ResolveRead(t.Context(), nil, tc, pointer)
		testutil.FailErr(t, "resolve reach", err)
		body, err := resolved.ReadBounded(1 << 20)
		testutil.FailErr(t, "read generation", err)
		data = string(body)
		seen := map[string]bool{}
		for n := 1; n <= 63; n++ {
			seen[fmt.Sprintf("callers/f%02d.go:4 Compute", n)] = false
		}
		count := 0
		for line := range strings.Lines(data) {
			if !strings.HasPrefix(line, "callers/f") {
				continue
			}
			row := strings.TrimSpace(line)
			if duplicate, exists := seen[row]; !exists || duplicate {
				t.Fatalf("unexpected or duplicate row %q in %s", row, pointer)
			}
			seen[row] = true
			count++
		}
		found := true
		for _, fact := range required {
			found = found && strings.Contains(data, fact)
		}
		if !strings.HasPrefix(data, "state: ") || !strings.HasSuffix(data, "\n") || !strings.Contains(data, fmt.Sprintf("matches: files=%d sites=%d\n", count, count)) {
			t.Fatalf("torn generation at %s: %q", pointer, data)
		}
		return found && count == matches && strings.HasPrefix(data, "state: complete\n") == complete
	})
	return data
}

func TestProductionManifestProviderColdToComplete63FileFixture(t *testing.T) {
	rootDir, sess, _, writeIn := setup63FileSourceNavFixture(t)

	cat := sourcecatalog.New()
	t.Cleanup(func() { _ = cat.Drain(context.Background()) })
	f, _, proj := documentProgram(t)
	warmNavigationGuidance(t)
	testutil.FailErr(t, "add second-root nonmatch", os.WriteFile(filepath.Join(f.Dir, "peer.go"), []byte("package peer\nfunc Outside(){ Compute(99) }\n"), 0o600))
	sess.ID, sess.ProjectID = f.Session, proj.ID
	writeIn.SessionID, writeIn.ProjectID, writeIn.CallerID, writeIn.SessionOutputDir = sess.ID, proj.ID, sess.ID, f.OutputDir
	dataDir := t.TempDir()
	views := outputviews.New(f.Database, dataDir, 0)
	registry := project.NewSQLRegistry(f.Database)
	attach, err := registry.AttachRoot(t.Context(), proj.ID, project.AttachRootParams{Path: rootDir, Label: "callsite"})
	testutil.FailErr(t, "attach source root", err)
	rootID := attach.Added.ID
	rootDir = attach.Added.Path
	writeIn.Observation.Writes[0].RootID = rootID
	provider := workspaceManifestProvider{
		getSession: func(context.Context, string) (*api.Session, error) { return sess, nil },
		getRoots: func(ctx context.Context, _ *api.Session) ([]projectroot.RootRef, error) {
			current, err := registry.Get(ctx, proj.ID)
			if err != nil {
				return nil, err
			}
			refs := make([]projectroot.RootRef, 0, len(current.Roots))
			for _, r := range current.Roots {
				refs = append(refs, projectroot.RootRef{ID: r.ID, Path: r.Path})
			}
			return refs, nil
		},
		currentSnapshot: cat.Current,
	}
	views.SetReachAuthorizer(provider.authorizeReach)
	publisher := outputReachPublisher{dataDir: dataDir, outputViews: views, screenText: func(_ context.Context, _, text string) (string, error) { return text, nil }}
	tc := tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: sess.ID, ProjectID: sess.ProjectID}, Host: tools.InvocationHost{SessionScratchDir: f.ScratchDir, SessionOutputDir: f.OutputDir, SessionOutputViews: views}}
	svc := functionalNavigation(t, cat.Captures, provider, publisher)

	ctx := guidance.WithAdvisoryDeliveryMeta(t.Context(), guidance.AdvisoryDeliveryMeta{
		SessionID: sess.ID,
		ProjectID: sess.ProjectID,
		TurnID:    "turn-1",
		CallerID:  sess.ID,
	})

	ctx = toolreach.WithRequest(ctx, toolreach.Offered([]string{"command"}).WithPrograms(func(name string) bool { return name == "cat" }))
	// 1. Cold catalog: SnapshotManifest and Prepare each observe a genuinely cold
	// catalog on their first Current call (the first Current call starts background
	// catalog warming, so using a dedicated coldCat for the SnapshotManifest check
	// keeps svc.Prepare on a fresh catalog).
	coldCat := sourcecatalog.New()
	t.Cleanup(func() { _ = coldCat.Drain(context.Background()) })
	coldProvider := workspaceManifestProvider{
		getSession:      provider.getSession,
		getRoots:        provider.getRoots,
		currentSnapshot: coldCat.Current,
	}
	coldManifest, ok := coldProvider.SnapshotManifest(ctx, rootID, "primary")
	if !ok || coldManifest.Enumerated {
		t.Fatalf("cold catalog must be partial, got ok=%v enumerated=%v", ok, coldManifest.Enumerated)
	}
	svc.BeginTurn(writeIn.SessionID, writeIn.TurnID)
	coldPending, coldOK := svc.Prepare(ctx, writeIn)
	if !coldOK || !coldPending.HasNote() || coldPending.Note.CoverageComplete {
		t.Fatalf("cold write must emit partial indexing note, got ok=%v note=%+v", coldOK, coldPending.Note)
	}
	if coldPending.Note.Pointer == "" {
		t.Fatal("cold catalog had no pointer")
	}
	readGeneration(t, tc, coldPending.Note.Pointer, 0, false)
	svc.Settle(coldPending, true, true)
	readGeneration(t, tc, coldPending.Note.Pointer, 63, true)
	svc.ClearSession(sess.ID)

	// 2. Warm the real sourcecatalog background snapshot -> entries carry real FileObservation pins.
	snap, err := cat.Snapshot(t.Context(), sess.ProjectID, []sourcecatalog.Root{{ID: rootID, Path: rootDir}})
	testutil.FailErr(t, "warm catalog snapshot", err)
	if snap.State != sourcecatalog.StateReady || len(snap.Entries) < 64 {
		t.Fatalf("expected ready snapshot with >=64 entries, got state=%s entries=%d", snap.State, len(snap.Entries))
	}

	warmManifest, ok := provider.SnapshotManifest(ctx, rootID, "primary")
	if !ok || !warmManifest.Enumerated || len(warmManifest.Files) != 64 {
		t.Fatalf("expected enumerated 64-file manifest, got ok=%v enum=%v files=%d", ok, warmManifest.Enumerated, len(warmManifest.Files))
	}
	for _, f := range warmManifest.Files {
		if !f.Version.Known || f.Version.Links == 0 {
			t.Fatalf("catalog entry %q missing authoritative FileObservation pin: %+v", f.Path, f.Version)
		}
	}

	// 3. Ready catalog with deterministically isolated COLD captures: start with a
	// fresh empty capture index and service against the ready production manifest
	// so any possible prior background warming cannot leak into step 3.
	captures := navcapture.NewCaptureIndex(cat.Literals, backgroundwork.Process(), 0, 0)
	t.Cleanup(func() { captures.InvalidateScope(sess.ProjectID) })
	gated := &gatedManifest{workspaceManifestProvider: provider, entered: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(gated.release) })
	defer release()
	readySvc := functionalNavigation(t, captures, gated, publisher)
	t.Cleanup(func() { readySvc.ClearSession(sess.ID) })

	ptr, final := checkSharedColdReach(t, ctx, tc, writeIn, rootID, captures, readySvc, gated, release)

	// 4. Warm captures: foreground Prepare returns COMPLETE 63/63
	// because warm cache hits do not consume the 8-file MaxParseFiles miss cap.
	writeIn.TurnID = "turn-3"
	writeIn.Observation.InvocationID = "inv-write-3"
	readySvc.BeginTurn(writeIn.SessionID, writeIn.TurnID)
	warmPending, warmOK := readySvc.Prepare(ctx, writeIn)
	if !warmOK || !warmPending.HasNote() {
		t.Fatalf("warm 63-file write must emit complete note, got ok=%v note=%+v",
			warmOK, warmPending.Note)
	}
	if !warmPending.Note.CoverageComplete || warmPending.Note.DistinctFiles != 63 || warmPending.Note.DistinctSites != 63 {
		t.Fatalf("got complete=%v files=%d sites=%d, want true/63/63",
			warmPending.Note.CoverageComplete, warmPending.Note.DistinctFiles, warmPending.Note.DistinctSites)
	}
	readySvc.Settle(warmPending, true, true)
	readGeneration(t, tc, warmPending.Note.Pointer, 63, true)

	// 5. Mixed warm + cold: invalidate 10 caller files so 53 remain warm and 10 are cold.
	// Foreground Prepare must fold all 53 warm hits plus <=8 cold misses (partial, >=53 files).
	invalPaths := make([]string, 0, 10)
	for i := 1; i <= 10; i++ {
		invalPaths = append(invalPaths, fmt.Sprintf("callers/f%02d.go", i))
	}
	captures.InvalidateRoot(rootDir, invalPaths...)
	writeIn.TurnID = "turn-4"
	writeIn.Observation.InvocationID = "inv-write-4"
	readySvc.BeginTurn(writeIn.SessionID, writeIn.TurnID)
	mixedPending, mixedOK := readySvc.Prepare(ctx, writeIn)
	if !mixedOK || !mixedPending.HasNote() || mixedPending.Note.CoverageComplete {
		t.Fatalf("mixed warm+cold must return partial note, got ok=%v note=%+v",
			mixedOK, mixedPending.Note)
	}
	if mixedPending.Note.DistinctFiles != 53 {
		t.Fatalf("mixed warm+cold expected all 53 warm files and deferred misses, got %d",
			mixedPending.Note.DistinctFiles)
	}
	readySvc.Settle(mixedPending, true, true)
	readGeneration(t, tc, mixedPending.Note.Pointer, 63, true)

	checkUnservedReach(t, ctx, provider, publisher, writeIn)
	checkInterruptedReach(t, ctx, tc, provider, publisher, writeIn, rootDir)
	// 6. Scope invalidation reconciles with ScopeID == ProjectID (while RootID isolates roots).
	if warmManifest.ScopeID != sess.ProjectID || warmManifest.RootID != rootID {
		t.Fatalf("unexpected manifest keys: scope=%q root=%q", warmManifest.ScopeID, warmManifest.RootID)
	}
	captures.InvalidateScope(sess.ProjectID)
	if captures.Stats().Entries != 0 {
		t.Fatalf("InvalidateScope(%q) must drop cached entries, got %d", sess.ProjectID, captures.Stats().Entries)
	}
	readySvc.ClearSession(sess.ID)
	checkRecoveredReach(t, f, tc, provider, dataDir, registry, rootID, rootDir, ptr, final)
}

func checkRecoveredReach(t *testing.T, f *programtest.Fixture, tc tools.ToolContext, provider workspaceManifestProvider, dataDir string, registry *project.SQLRegistry, rootID, rootDir, ptr, final string) {
	t.Helper()
	// A fresh manager must recover the last generation only while the
	// original root grant survives. Reattaching the path issues a new UUID.
	recovered := outputviews.New(f.Database, dataDir, 0)
	recovered.SetReachAuthorizer(provider.authorizeReach)
	tc.Host.SessionOutputViews = recovered
	if got := readGeneration(t, tc, ptr, 63, true); got != final {
		t.Fatal("restart changed the pinned generation")
	}
	_, err := registry.DetachRoot(t.Context(), tc.Identity.ProjectID, rootID)
	testutil.FailErr(t, "detach original source", err)
	reattached, err := registry.AttachRoot(t.Context(), tc.Identity.ProjectID, project.AttachRootParams{Path: rootDir, Label: "callsite"})
	testutil.FailErr(t, "reattach same path", err)
	if reattached.Added.ID == rootID {
		t.Fatal("registry reused an obsolete root grant")
	}
	testutil.FailErr(t, "prelaunch revalidation", recovered.EnsureSessionViews(t.Context(), tc.Identity.SessionID, f.OutputDir))
	if _, err := projectpaths.ResolveRead(t.Context(), nil, tc, ptr); err == nil {
		t.Fatal("reattached root inherited old grant")
	}
	if _, err := os.Lstat(filepath.Join(f.OutputDir, strings.TrimPrefix(ptr, "@output/"))); !os.IsNotExist(err) {
		t.Fatalf("revoked file survived handoff check: %v", err)
	}
}

func checkSharedColdReach(t *testing.T, ctx context.Context, tc tools.ToolContext, writeIn sourcenav.EvaluateInput, rootID string, captures *navcapture.CaptureIndex, readySvc *sourcenav.Service, gated *gatedManifest, release func()) (string, string) {
	t.Helper()
	writeIn.TurnID = "turn-2"
	writeIn.Observation.InvocationID = "inv-write-2"
	readySvc.BeginTurn(writeIn.SessionID, writeIn.TurnID)
	readyColdPending, readyColdOK := readySvc.Prepare(ctx, writeIn)
	if !readyColdOK || !readyColdPending.HasNote() || readyColdPending.Note.CoverageComplete {
		t.Fatalf("ready catalog with cold captures must return partial note, got ok=%v note=%+v",
			readyColdOK, readyColdPending.Note)
	}
	if readyColdPending.Note.DistinctFiles != 0 || captures.Stats().Parses != 0 {
		t.Fatalf("cold batch did not defer: note=%+v stats=%+v", readyColdPending.Note, captures.Stats())
	}
	ptr := readyColdPending.Note.Pointer
	if ptr == "" {
		t.Fatal("cold capture had no pointer")
	}
	readGeneration(t, tc, ptr, readyColdPending.Note.DistinctSites, false)
	area := writeIn
	area.Observation = guidance.SourceNavObservation{InvocationID: "area", AreaReads: []guidance.SourceNavAreaRead{{RootID: rootID, ViewID: "primary", Path: "pkg/compute.go", Dir: "pkg", Language: "go", FirstLine: 2, LastLine: 4, Revision: "rev-2", DeclaredCallables: []string{"Compute"}}}}
	readySvc.BeginTurn(area.SessionID, area.TurnID)
	other, ok := readySvc.Prepare(ctx, area)
	if !ok || other.Note.Pointer == "" || other.Note.Pointer == ptr || other.Note.Policy != sourcenav.PolicyAreaContext {
		t.Fatalf("independent area selection: %+v", other.Note)
	}
	readySvc.Settle(readyColdPending, true, true)
	readySvc.Settle(other, true, true)
	testutil.AwaitClosed(t, "controlled disk tail", gated.entered)
	for _, path := range []string{ptr, other.Note.Pointer} {
		readGeneration(t, tc, path, 62, false)
	}
	if st := captures.Stats(); st.BackgroundBuilds != 1 {
		t.Fatalf("expected one shared build: %+v", st)
	}
	release()
	final := readGeneration(t, tc, ptr, 63, true)
	if areaFinal := readGeneration(t, tc, other.Note.Pointer, 63, true); !strings.Contains(areaFinal, "area: pkg") || areaFinal == final {
		t.Fatalf("lost distinct area projection: %q", areaFinal)
	}

	// Wait deterministically for the production-started background build to finish
	// (BackgroundBuilds >= 1 and ActiveBuildBytes == 0 confirms build completion).
	testutil.WaitFor(t, "shared capture retirement", func() bool {
		st := captures.Stats()
		return st.BackgroundBuilds >= 1 && st.ActiveBuildBytes == 0
	})
	if st := captures.Stats(); st.BackgroundBuilds != 1 || st.Entries < 63 {
		t.Fatalf("unexpected shared capture work: %+v", st)
	}

	return ptr, final
}

var reachPointerPattern = regexp.MustCompile(`@output/reach/[A-Za-z0-9._-]+\.txt`)

type noopTurnSurface struct{}

func (noopTurnSurface) PromptTurnSurfaceID(string) string { return "" }

func TestEndToEndCommandDeliveryToOARNoteAndAuthorizedReachRead(t *testing.T) {
	// Warm the Go grammar independently of command delivery.
	_ = repomap.TagsFromBytes(t.Context(), "warm.go", []byte("package warm\nfunc w() {}\n"))

	f, proj, rootRef, outputViews, sess, pfSvc, getLastOut := setupEndToEndSourceNavFixture(t)

	// 1. Run a REAL command reading pkg/target.go so SourceNav facts come from production command delivery.
	raw1, err := f.Call(t, t.Context(), "cat pkg/target.go")
	testutil.FailErr(t, "real command cat pkg/target.go", err)
	lastOut := getLastOut()
	if lastOut == nil || len(lastOut.Facts.SourceNav.AreaReads) == 0 {
		t.Fatalf("real command did not record SourceNav.AreaReads: out=%+v", lastOut)
	}

	// 2. Run REAL OAR post-tool evaluation and verify rendered SOURCE_AREA_CONTEXT note with @output/reach/ pointer.
	advisoryCtx := guidance.WithAdvisoryDeliveryMeta(t.Context(), guidance.AdvisoryDeliveryMeta{
		SessionID:        sess.ID,
		ProjectID:        proj.ID,
		TurnID:           "turn-e2e-1",
		CallerID:         sess.ID,
		OccurrenceKey:    "call-e2e-1",
		SessionOutputDir: f.OutputDir,
		Budget:           guidance.NewOptionalAdvisoryBudget(guidance.MaxCombinedOptionalPostInvokeWarnBytes),
	})
	advisoryCtx = toolreach.WithRequest(advisoryCtx, toolreach.Offered([]string{"command"}).WithPrograms(func(name string) bool { return name == "cat" }))
	pfSvc.BeginSourceNavTurn(sess.ID, "turn-e2e-1")
	delivered, afterFacts := pfSvc.AfterTool(advisoryCtx, sess, "command", map[string]any{"command": "cat pkg/target.go"}, raw1, 1, lastOut.Facts)
	if !afterFacts.HasCode(policycode.SourceAreaContext) {
		t.Fatalf("expected SOURCE_AREA_CONTEXT from real command delivery, got codes=%v delivered=%q", afterFacts.Codes, delivered)
	}
	pointer := reachPointerPattern.FindString(delivered)
	if pointer == "" {
		t.Fatalf("rendered OAR note missing @output/reach/<host-id>.txt pointer: %q", delivered)
	}

	assertEndToEndReachReadAndControls(t, f, proj, rootRef, outputViews, sess, pointer)
}

// Exercise the installed renderer before measuring foreground navigation,
// just as testsetup/guidance does. This loads the shared prompt catalog
// without touching the navigation templates, source catalog or output views.
func warmNavigationGuidance(t *testing.T) {
	t.Helper()
	_, err := guidance.RenderTodayLine(t.Context(), time.Now(), "")
	testutil.FailErr(t, "load guidance catalog", err)
}

type endToEndSourceNavOptions struct {
	disableOutputViews bool
	useRealDeadline    bool
	screenText         func(ctx context.Context, sessionID, text string) (string, error)
}

func setupEndToEndSourceNavFixture(t *testing.T) (
	*programtest.Fixture,
	*project.Project,
	projectroot.RootRef,
	*outputviews.Manager,
	*api.Session,
	*policyfacts.Service,
	func() *tools.ToolInvocationOut,
) {
	f, proj, rootRef, outputViews, sess, pfSvc, _, getLastOut := setupEndToEndSourceNavFixtureWithOpts(t, endToEndSourceNavOptions{})
	return f, proj, rootRef, outputViews, sess, pfSvc, getLastOut
}

func setupEndToEndSourceNavFixtureWithOpts(t *testing.T, opts endToEndSourceNavOptions) (
	*programtest.Fixture,
	*project.Project,
	projectroot.RootRef,
	*outputviews.Manager,
	*api.Session,
	*policyfacts.Service,
	*oar.RuleSet,
	func() *tools.ToolInvocationOut,
) {
	t.Helper()
	f, _, proj := documentProgram(t)
	warmNavigationGuidance(t)
	pkgDir := filepath.Join(f.Dir, "pkg")
	callerDir := filepath.Join(f.Dir, "caller")
	testutil.FailErr(t, "mkdir pkg", os.MkdirAll(pkgDir, 0o755))
	testutil.FailErr(t, "mkdir caller", os.MkdirAll(callerDir, 0o755))
	testutil.FailErr(t, "write target.go", os.WriteFile(filepath.Join(pkgDir, "target.go"),
		[]byte("package pkg\n\nfunc Alpha() int {\n\treturn 1\n}\n"), 0o644))
	testutil.FailErr(t, "write use.go", os.WriteFile(filepath.Join(callerDir, "use.go"),
		[]byte("package caller\n\nimport \"example.com/pkg\"\n\nfunc Use() int {\n\treturn pkg.Alpha()\n}\n"), 0o644))
	testutil.FailErr(t, "write README.md", os.WriteFile(filepath.Join(f.Dir, "README.md"), []byte("# repo guide\n"), 0o644))

	dataDir := t.TempDir()
	var outputViews *outputviews.Manager
	if !opts.disableOutputViews {
		outputViews = outputviews.New(f.Database, dataDir, outputviews.DefaultMaxSessionOutputBytes)
	}
	prevContext := f.Context
	var lastOut *tools.ToolInvocationOut
	f.Context = func(dir string, tc *tools.ToolContext) {
		if prevContext != nil {
			prevContext(dir, tc)
		}
		out := &tools.ToolInvocationOut{}
		tc.Effects.Out = out
		tc.Host.SessionOutputViews = outputViews
		lastOut = out
	}

	cat := sourcecatalog.New()
	rootRef := projectroot.RootRef{ID: "r1", Path: f.Dir, IsPrimary: true}
	catRoot := sourcecatalog.Root{ID: "r1", Path: f.Dir}
	testutil.WaitFor(t, "initial inventory", func() bool {
		snap := cat.Current(t.Context(), proj.ID, []sourcecatalog.Root{catRoot})
		return snap.State == sourcecatalog.StateReady && len(snap.Entries) >= 3
	})

	sess := &api.Session{ID: f.Session, ProjectID: proj.ID}
	provider := workspaceManifestProvider{
		getSession: func(context.Context, string) (*api.Session, error) { return sess, nil },
		getRoots: func(context.Context, *api.Session) ([]projectroot.RootRef, error) {
			return []projectroot.RootRef{rootRef}, nil
		},
		currentSnapshot: cat.Current,
	}
	screenFn := opts.screenText
	if screenFn == nil {
		screenFn = func(_ context.Context, _, text string) (string, error) { return text, nil }
	}
	publisher := outputReachPublisher{
		dataDir:     dataDir,
		outputViews: outputViews,
		screenText:  screenFn,
	}
	var navSvc *sourcenav.Service
	if opts.useRealDeadline {
		navSvc = sourcenav.NewService(cat.Captures, provider, publisher)
	} else {
		navSvc = functionalNavigation(t, cat.Captures, provider, publisher)
	}
	t.Cleanup(func() { navSvc.ClearSession(sess.ID) })

	moduleRoot := configlayout.FindModuleRoot()
	repoRoot := filepath.Dir(moduleRoot)
	testutil.FailErr(t, "install anchor catalog", anchorcatalog.InstallBundled())
	testutil.FailErr(t, "install OAR engine declaration", oar.InstallEngineDeclarationBundled(filepath.Join(repoRoot, "schemas")))
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load hint config", err)
	rejectFmt := guidance.NewStaticRejectFormatter(hints)
	loader, err := oar.NewLoader(filepath.Join(repoRoot, "schemas"))
	testutil.FailErr(t, "oar loader", err)
	rs, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "load stock OAR policy", err)
	pipeline := oar.NewGuardPipeline(rs, loader, oar.NewCounterStore())
	pipeline.EnableAnchor(oar.AnchorToolPost)

	fb := policyfeedback.New()
	fb.SetRenderer(oar.NewRenderer(rejectFmt, nil))
	fb.SetAdvisoryRetention(policyfeedback.AdvisoryRetentionDeps{
		ScreenText: func(_ context.Context, _, text string) (string, error) { return text, nil },
	})
	pfSvc := policyfacts.New(nil)
	pfSvc.SetPipeline(pipeline)
	pfSvc.SetSources(nil, nil, nil, fb, nil)
	pfSvc.SetSurface(noopTurnSurface{})
	pfSvc.SetSourceNav(navSvc)
	return f, proj, rootRef, outputViews, sess, pfSvc, rs, func() *tools.ToolInvocationOut { return lastOut }
}

func assertEndToEndReachReadAndControls(
	t *testing.T,
	f *programtest.Fixture,
	proj *project.Project,
	rootRef projectroot.RootRef,
	outputViews *outputviews.Manager,
	sess *api.Session,
	pointer string,
) {
	t.Helper()
	// 3. Perform an AUTHORIZED structured read via @output/reach/ AND an AUTHORIZED
	// REAL COMMAND READ from a nested working directory via $output/reach/ alongside
	// an ordinary relative project path.
	ownTC := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: sess.ID, ProjectID: proj.ID},
		Host: tools.InvocationHost{
			SessionScratchDir:  f.ScratchDir,
			SessionOutputDir:   f.OutputDir,
			SessionOutputViews: outputViews,
		},
	}
	resolvedReach, err := projectpaths.ResolveRead(t.Context(), nil, ownTC, pointer)
	testutil.FailErr(t, "authorized ResolveRead of "+pointer, err)
	reachBytes, err := resolvedReach.ReadBounded(1 << 20)
	testutil.FailErr(t, "ReadBounded of "+pointer, err)
	if !strings.Contains(string(reachBytes), "caller/use.go") || !strings.Contains(string(reachBytes), "Alpha") {
		t.Fatalf("structured read of %s missing expected caller evidence:\n%s", pointer, string(reachBytes))
	}

	shellReachPath := "$output/" + strings.TrimPrefix(pointer, "@output/")
	out2 := callDocumentProgram(t, f, "cd pkg && cat target.go && cat "+shellReachPath)
	if out2.Status != 0 {
		t.Fatalf("authorized nested-cwd command read of %s failed: status=%d out=%+v", shellReachPath, out2.Status, out2)
	}
	if !strings.Contains(out2.Stdout, "func Alpha() int") {
		t.Fatalf("nested-cwd relative project read missing target.go content:\n%s", out2.Stdout)
	}
	if !strings.Contains(out2.Stdout, "caller/use.go") || !strings.Contains(out2.Stdout, "Alpha") {
		t.Fatalf("authorized command read of %s missing expected external caller evidence:\n%s", shellReachPath, out2.Stdout)
	}

	// 4. Permitted $scratch write + read from a nested working directory.
	outScratch := callDocumentProgram(t, f, "cd pkg && cat target.go > $scratch/copied.go && cat $scratch/copied.go")
	if outScratch.Status != 0 || !strings.Contains(outScratch.Stdout, "func Alpha() int") {
		t.Fatalf("nested-cwd $scratch write/read failed: status=%d out=%+v", outScratch.Status, outScratch)
	}

	// 5. $output write refusal from a nested working directory (@output/$output stays read-only):
	// assert the exact SURVEY_PATH_ESCAPE rejection code and structured target AND confirm no file was created.
	forbiddenPath := filepath.Join(f.OutputDir, "reach", "forbidden.txt")
	rawWrite, writeErr := f.Call(t, t.Context(), "cd pkg && cat target.go > $output/reach/forbidden.txt")
	var rejectCode string
	var rejectTarget string
	if writeErr != nil {
		reject := toolrejection.AsToolReject(writeErr)
		if reject == nil {
			t.Fatalf("expected typed ToolReject for $output write, got %v", writeErr)
		}
		rejectCode = reject.Code.String()
		rejectTarget, _ = reject.Data["path"].(string)
	} else {
		var writeOut command.ProgramOutcome
		testutil.FailErr(t, "unmarshal write refusal outcome", json.Unmarshal([]byte(rawWrite), &writeOut))
		if writeOut.Refusal == nil || writeOut.Status == 0 {
			t.Fatalf("expected typed refusal for $output write, got outcome=%+v", writeOut)
		}
		rejectCode = writeOut.Refusal.Code
		rejectTarget, _ = writeOut.Refusal.Details["path"].(string)
	}
	if rejectCode != "SURVEY_PATH_ESCAPE" {
		t.Fatalf("$output write rejection code = %q, want SURVEY_PATH_ESCAPE", rejectCode)
	}
	if filepath.Base(rejectTarget) != "forbidden.txt" {
		t.Fatalf("$output write rejection target = %q, want base forbidden.txt", rejectTarget)
	}
	if _, statErr := os.Lstat(forbiddenPath); !os.IsNotExist(statErr) {
		t.Fatalf("$output write mutated disk: lstat(%s) = %v", forbiddenPath, statErr)
	}

	// 6. Session isolation: give a second session valid roots and a working own-output
	// positive control, then verify it cannot read the first session's @output/reach/ view.
	otherOutDir := t.TempDir()
	testutil.FailErr(t, "seed other session own output", os.WriteFile(filepath.Join(otherOutDir, "own.txt"), []byte("own-ok\n"), 0o444))
	otherTC := tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "other-session-id", ProjectID: proj.ID},
		Source: tools.InvocationSource{
			Roots:        []projectroot.RootRef{rootRef},
			ActiveRootID: "r1",
		},
		Host: tools.InvocationHost{
			SessionScratchDir:  t.TempDir(),
			SessionOutputDir:   otherOutDir,
			SessionOutputViews: outputViews,
		},
	}
	ownResolved, ownErr := projectpaths.ResolveRead(t.Context(), nil, otherTC, "@output/own.txt")
	testutil.FailErr(t, "other session own-output positive control", ownErr)
	ownBytes, ownReadErr := ownResolved.ReadBounded(1024)
	testutil.FailErr(t, "read other session own-output positive control", ownReadErr)
	if string(ownBytes) != "own-ok\n" {
		t.Fatalf("other session own-output positive control = %q, want own-ok\\n", string(ownBytes))
	}
	_, isoErr := projectpaths.ResolveRead(t.Context(), nil, otherTC, pointer)
	if reject := toolrejection.AsToolReject(isoErr); reject == nil || reject.Code != policycode.CommandOutputReadUnavailable {
		t.Fatalf("session isolation expected %s, got %v", policycode.CommandOutputReadUnavailable, isoErr)
	}
}

func TestWorkspaceManifestDeclinesUnpinnedColdGenerations(t *testing.T) {
	for _, mode := range []string{"late_external_write", "new_epoch", "superseded_build"} {
		t.Run(mode, func(t *testing.T) {
			cat := sourcecatalog.New()
			t.Cleanup(func() { _ = cat.Drain(context.Background()) })
			root := t.TempDir()
			sess := &api.Session{ID: "sess", ProjectID: "project"}
			ctx := guidance.WithAdvisoryDeliveryMeta(t.Context(), guidance.AdvisoryDeliveryMeta{SessionID: sess.ID, ProjectID: sess.ProjectID})
			provider := workspaceManifestProvider{
				getSession: func(context.Context, string) (*api.Session, error) { return sess, nil },
				getRoots: func(context.Context, *api.Session) ([]projectroot.RootRef, error) {
					return []projectroot.RootRef{{ID: "r", Path: root}}, nil
				},
				currentSnapshot: func(ctx context.Context, projectID string, roots []sourcecatalog.Root) sourcecatalog.Snapshot {
					if mode == "late_external_write" {
						afterClaim := time.Now().UnixNano()
						path := filepath.Join(root, "later.go")
						testutil.WaitFor(t, "observe unwatched write newer than the cold claim", func() bool {
							testutil.FailErr(t, "simulate unwatched write", os.WriteFile(path, []byte("package later\nfunc Changed(){NewCaller()}\n"), 0o600))
							info, err := os.Stat(path)
							testutil.FailErr(t, "stat unwatched file", err)
							version := fspath.ObserveFile(info)
							if !version.Known {
								t.Fatal("missing change time for unwatched file")
							}
							return version.Changed > afterClaim
						})
					}
					return cat.Current(ctx, projectID, roots)
				},
			}
			m, ok := provider.SnapshotManifest(ctx, "r", "primary")
			if !ok || m.AwaitFirst == nil {
				t.Fatal("missing original cold claim")
			}
			if mode == "new_epoch" {
				repochangetest.Touch(t, root)
			}
			if mode == "superseded_build" {
				rootSpec := []sourcecatalog.Root{{ID: "r", Path: root}}
				_, err := cat.Snapshot(ctx, sess.ProjectID, rootSpec)
				testutil.FailErr(t, "settle first claim", err)
				cat.InvalidateRoot(root)
				_, err = cat.Snapshot(ctx, sess.ProjectID, rootSpec)
				testutil.FailErr(t, "supersede", err)
			}
			if later, ok := m.AwaitFirst(ctx); ok || len(later.Files) > 0 {
				t.Fatalf("later generation entered old claim: %+v", later)
			}
		})
	}
}

func checkInterruptedReach(t *testing.T, ctx context.Context, tc tools.ToolContext, provider workspaceManifestProvider, publisher outputReachPublisher, input sourcenav.EvaluateInput, root string) {
	t.Helper()
	for _, reason := range []string{"quota_cap", "stale_pin"} {
		t.Run(reason, func(t *testing.T) {
			var maxBytes int64
			if reason == "quota_cap" {
				maxBytes = 1024
			}
			captures := navcapture.NewCaptureIndex(nil, nil, 0, maxBytes)
			gated := &gatedManifest{workspaceManifestProvider: provider, entered: make(chan struct{}), release: make(chan struct{})}
			release := sync.OnceFunc(func() { close(gated.release) })
			defer release()
			service := functionalNavigation(t, captures, gated, publisher)
			defer service.ClearSession(input.SessionID)
			service.BeginTurn(input.SessionID, input.TurnID)
			pending, ok := service.Prepare(ctx, input)
			if !ok || pending.Note.Pointer == "" || pending.Note.CoverageComplete {
				t.Fatalf("missing cold partial on %s: %+v", reason, pending.Note)
			}
			service.Settle(pending, true, true)
			hits := pending.Note.DistinctSites
			facts := []string{"gap: " + reason}
			if reason == "stale_pin" {
				testutil.AwaitClosed(t, "controlled disk tail", gated.entered)
				path := filepath.Join(root, "callers", "f63.go")
				testutil.FailErr(t, "edit blocked source", os.WriteFile(path, []byte("package late\nfunc Replaced(){Compute(0);Compute(1)}\n"), 0o600))
				release()
				hits = 62
				facts = append(facts, "pending=0 skipped=1")
			}
			body := readGeneration(t, tc, pending.Note.Pointer, hits, false, facts...)
			if strings.Contains(body, "f63.go:") || strings.Contains(body, "peer.go:") {
				t.Fatal("a later edit or another root contributed evidence")
			}
			if reason == "quota_cap" && captures.Stats().PeakBytes > maxBytes {
				t.Fatalf("quota exceeded: %+v", captures.Stats())
			}
		})
	}
}

func checkUnservedReach(t *testing.T, ctx context.Context, provider workspaceManifestProvider, publisher outputReachPublisher, input sourcenav.EvaluateInput) {
	t.Helper()
	for _, kind := range []string{"no_reader", "no_storage", "spent", "expired", "suppressed"} {
		t.Run(kind, func(t *testing.T) {
			request := input
			callCtx := ctx
			switch kind {
			case "no_reader":
				callCtx = toolreach.WithRequest(ctx, toolreach.Offered([]string{"command"}).WithPrograms(func(name string) bool { return name == "curl" }))
			case "no_storage":
				request.SessionOutputDir = ""
			case "spent":
				meta := guidance.AdvisoryDeliveryMetaFromContext(ctx)
				meta.Budget = guidance.NewOptionalAdvisoryBudget(10)
				meta.Budget.Record("0123456789", false)
				callCtx = guidance.WithAdvisoryDeliveryMeta(ctx, meta)
			case "expired":
				request.Observation.CaptureWorkElapsed = sourcenav.DefaultForegroundBudget
			}
			captures := navcapture.NewCaptureIndex(nil, nil, 0, 0)
			service := functionalNavigation(t, captures, provider, publisher)
			defer service.ClearSession(request.SessionID)
			service.BeginTurn(request.SessionID, request.TurnID)
			candidate, ok := service.Prepare(callCtx, request)
			stats := captures.Stats()
			switch kind {
			case "spent", "expired":
				if candidate.HasNote() || stats.Parses != 0 {
					t.Fatalf("expired optional work continued: %+v %+v", candidate.Note, stats)
				}
			case "no_reader", "no_storage":
				if candidate.Note.Pointer != "" || stats.Parses == 0 || stats.Parses > 8 {
					t.Fatalf("unexpected deferral without authority: %+v %+v", candidate.Note, stats)
				}
			case "suppressed":
				if !candidate.HasNote() || candidate.Note.Pointer == "" || stats.Parses != 0 {
					t.Fatalf("control not admitted: %+v %+v", candidate.Note, stats)
				}
			}
			if ok {
				service.Settle(candidate, true, false)
			}
			if st := captures.Stats(); st.BackgroundBuilds != 0 || st.ActiveBuildBytes != 0 {
				t.Fatalf("ineligible or suppressed navigation started work: %+v", st)
			}
		})
	}
}

func TestLargeDiskCallerDefersAndOversizeIsSkipped(t *testing.T) {
	root := t.TempDir()
	snap := sourcecatalog.Snapshot{State: sourcecatalog.StateReady, Revision: 7}
	for i, n := range []int{sourcenav.MaxRevisionBytes + 1, repomap.DefaultWalkMaxFileBytes + 1} {
		path := fmt.Sprintf("caller%d.go", i)
		source := "package demo\nfunc Use(){ Compute() }\n//"
		source += strings.Repeat("x", n-len(source))
		file := filepath.Join(root, path)
		testutil.FailErr(t, "write", os.WriteFile(file, []byte(source), 0600))
		stat, err := os.Stat(file)
		testutil.FailErr(t, "stat", err)
		snap.Entries = append(snap.Entries, sourcecatalog.Entry{RootID: "r", Path: path, Size: stat.Size(), Version: fspath.ObserveFile(stat)})
	}
	manifest := reachManifest(t.Context(), "scope", projectroot.RootRef{ID: "r", Path: root}, snap)
	idx := navcapture.NewCaptureIndex(nil, nil, 16, 4<<20)
	req := navcapture.ReachRequest{Manifest: manifest, Language: "go", TargetNames: []string{"Compute"}, MaxParseFiles: 8, MaxForegroundBytes: sourcenav.MaxRevisionBytes,
		Analyzer: func(ctx context.Context, path string, source []byte) (navcapture.FileCapture, error) {
			out := repomap.TagsFromBytes(ctx, path, source)
			if out.Failure != nil || len(out.Calls) != 1 || len(source) != sourcenav.MaxRevisionBytes+1 {
				return navcapture.FileCapture{}, fmt.Errorf("invalid caller %s", path)
			}
			c := out.Calls[0]
			return navcapture.FileCapture{Language: "go", Calls: []navcapture.CaptureCall{{Name: c.Name, Line: c.Line, StartByte: c.StartByte, EndByte: c.EndByte}}}, nil
		}}
	cold := idx.LookupReach(t.Context(), req)
	if cold.Coverage.PendingFiles != 1 || cold.Coverage.SkippedFiles != 1 || idx.Stats().Parses != 0 {
		t.Fatalf("foreground read a large caller or lost the size gap: %+v", cold)
	}
	prep := idx.StartPreparation(t.Context(), req)
	defer prep.Unsubscribe()
	<-prep.Done()
	warm := idx.LookupReach(t.Context(), req)
	if warm.Coverage.Complete || warm.Coverage.SkippedFiles != 1 || warm.Coverage.PendingFiles != 0 || warm.Coverage.PartialReason != "size_cap" || warm.DistinctSites != 1 || warm.Rows[0].Path != "caller0.go" || idx.Stats().Parses != 1 {
		t.Fatalf("wrong retained caller or oversize accounting: %+v", warm)
	}
}

func TestEditorCommittedWriteDeliveryAndReach(t *testing.T) {
	f, proj, root, views, sess, pfSvc, getLastOut := setupEndToEndSourceNavFixture(t)
	cmd := "printf 'package pkg\\n\\nfunc Alpha() int {\\n\\treturn 2\\n}\\n' > pkg/target.go"
	raw, err := f.Call(t, t.Context(), cmd)
	testutil.FailErr(t, "change return value", err)
	out := getLastOut()
	if out == nil || len(out.Facts.SourceNav.Writes) != 1 {
		t.Fatalf("missing or duplicate editor write: %s", raw)
	}
	ctx := guidance.WithAdvisoryDeliveryMeta(t.Context(), guidance.AdvisoryDeliveryMeta{
		SessionID: sess.ID, ProjectID: proj.ID, TurnID: "turn-write", CallerID: sess.ID, OccurrenceKey: "write", SessionOutputDir: f.OutputDir, Budget: guidance.NewOptionalAdvisoryBudget(guidance.MaxCombinedOptionalPostInvokeWarnBytes),
	})
	ctx = toolreach.WithRequest(ctx, toolreach.Offered([]string{"command"}).WithPrograms(func(name string) bool { return name == "cat" }))
	pfSvc.BeginSourceNavTurn(sess.ID, "turn-write")
	delivered, facts := pfSvc.AfterTool(ctx, sess, "command", map[string]any{"command": cmd}, raw, 1, out.Facts)
	ptr := reachPointerPattern.FindString(delivered)
	if !facts.HasCode(policycode.SourceWriteCalls) || ptr == "" {
		t.Fatalf("missing write note: %q", delivered)
	}
	assertEndToEndReachReadAndControls(t, f, proj, root, views, sess, ptr)
}

func TestEndToEndReachPublicationUnavailableOrExpiredLeavesNoFalseLinkOrAccess(t *testing.T) {
	_ = repomap.TagsFromBytes(t.Context(), "warm.go", []byte("package warm\nfunc w() {}\n"))

	type reachMode struct {
		name        string
		cmd         string
		expectWrite bool
	}
	reachModes := map[string]reachMode{
		sourcenav.PolicyAreaContext: {
			name: "area_read",
			cmd:  "cat pkg/target.go",
		},
		sourcenav.PolicyWriteCalls: {
			name:        "committed_write",
			cmd:         "printf 'package pkg\\n\\nfunc Alpha(n int) int {\\n\\treturn n\\n}\\n' > pkg/target.go",
			expectWrite: true,
		},
	}
	nonReachPolicies := map[string]bool{
		sourcenav.PolicyReadContext: true,
	}

	// Derive the guard:source_nav policy set directly from the stock OAR catalog so
	// any newly added guard:source_nav policy must be explicitly classified and tested.
	_, _, _, _, _, _, stockRS, _ := setupEndToEndSourceNavFixtureWithOpts(t, endToEndSourceNavOptions{})
	var derivedPolicies []string
	for _, rule := range stockRS.All() {
		if rule.Emit != "guard:source_nav" {
			continue
		}
		if nonReachPolicies[rule.ID] {
			continue
		}
		if _, ok := reachModes[rule.ID]; !ok {
			t.Fatalf("stock guard:source_nav policy %s is not classified in reach publication/cancellation coverage", rule.ID)
		}
		derivedPolicies = append(derivedPolicies, rule.ID)
	}
	if len(derivedPolicies) != len(reachModes) {
		t.Fatalf("derived reach-publishing guard:source_nav policies = %v, want %d", derivedPolicies, len(reachModes))
	}

	cases := []string{"screen_error", "output_views_unavailable", "eval_expired_during_screen", "parent_canceled"}
	for _, policyID := range derivedPolicies {
		mode := reachModes[policyID]
		for _, tc := range cases {
			t.Run(mode.name+"/"+tc, func(t *testing.T) {
				var screenHook func(ctx context.Context, sessionID, text string) (string, error)
				var screened atomic.Bool
				opts := endToEndSourceNavOptions{
					disableOutputViews: tc == "output_views_unavailable",
					useRealDeadline:    true,
					screenText: func(ctx context.Context, sessionID, text string) (string, error) {
						screened.Store(true)
						if screenHook != nil {
							return screenHook(ctx, sessionID, text)
						}
						return text, nil
					},
				}
				f, proj, _, _, sess, pfSvc, _, getLastOut := setupEndToEndSourceNavFixtureWithOpts(t, opts)

				raw, err := f.Call(t, t.Context(), mode.cmd)
				testutil.FailErr(t, "real command "+mode.name, err)
				lastOut := getLastOut()
				if lastOut == nil {
					t.Fatal("missing ToolInvocationOut")
				}
				if mode.expectWrite && len(lastOut.Facts.SourceNav.Writes) == 0 {
					t.Fatalf("missing authentic SourceNav.Writes for %s", mode.name)
				}
				if !mode.expectWrite && len(lastOut.Facts.SourceNav.AreaReads) == 0 {
					t.Fatalf("missing authentic SourceNav.AreaReads for %s", mode.name)
				}

				var delivered string
				var afterFacts guidance.ToolResultFacts
				synctest.Test(t, func(t *testing.T) {
					baseCtx, cancelParent := context.WithCancel(t.Context())
					defer cancelParent()
					switch tc {
					case "screen_error":
						screenHook = func(context.Context, string, string) (string, error) {
							return "", errors.New("screening failed")
						}
					case "eval_expired_during_screen":
						screenHook = func(ctx context.Context, _, text string) (string, error) {
							time.Sleep(sourcenav.DefaultForegroundBudget + time.Millisecond)
							if ctx.Err() == nil {
								t.Errorf("expected real foreground budget expiry during screenText, got nil err")
							}
							return text, nil
						}
					case "parent_canceled":
						screenHook = func(_ context.Context, _, text string) (string, error) {
							cancelParent()
							return text, nil
						}
					}
					advisoryCtx := guidance.WithAdvisoryDeliveryMeta(baseCtx, guidance.AdvisoryDeliveryMeta{
						SessionID:        sess.ID,
						ProjectID:        proj.ID,
						TurnID:           "turn-e2e-" + tc,
						CallerID:         sess.ID,
						OccurrenceKey:    "call-e2e-" + tc,
						SessionOutputDir: f.OutputDir,
						Budget:           guidance.NewOptionalAdvisoryBudget(guidance.MaxCombinedOptionalPostInvokeWarnBytes),
					})
					advisoryCtx = toolreach.WithRequest(advisoryCtx, toolreach.Offered([]string{"command"}).WithPrograms(func(name string) bool { return name == "cat" }))
					pfSvc.BeginSourceNavTurn(sess.ID, "turn-e2e-"+tc)
					delivered, afterFacts = pfSvc.AfterTool(advisoryCtx, sess, "command", map[string]any{"command": mode.cmd}, raw, 1, lastOut.Facts)
					if tc == "eval_expired_during_screen" {
						time.Sleep(sourcenav.DefaultForegroundBudget + 2*time.Millisecond)
					}
					synctest.Wait()
				})

				if screened.Load() == (tc == "output_views_unavailable") {
					t.Fatalf("%s/%s: publication reached screening = %v", mode.name, tc, screened.Load())
				}
				if reachPointerPattern.FindString(delivered) != "" || strings.Contains(delivered, "@output/reach/") {
					t.Fatalf("%s/%s leaked false @output/reach/ pointer in delivered note: %q", mode.name, tc, delivered)
				}
				if tc == "parent_canceled" && slices.ContainsFunc(afterFacts.Codes, func(code policycode.Code) bool { return code.String() == policyID }) {
					t.Fatalf("%s/parent_canceled must suppress %s note, got codes=%v delivered=%q", mode.name, policyID, afterFacts.Codes, delivered)
				}
				entries, _ := os.ReadDir(filepath.Join(f.OutputDir, "reach"))
				if len(entries) != 0 {
					t.Fatalf("%s/%s left %d reach file(s) in session output dir", mode.name, tc, len(entries))
				}
			})
		}
	}
}
