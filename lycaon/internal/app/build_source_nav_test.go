package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repomap"
	_ "github.com/lycaon/lycaon/internal/repomap/gtsqueries"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcecatalog/navcapture"
	"github.com/lycaon/lycaon/internal/sourcenav"
	"github.com/lycaon/lycaon/internal/testutil"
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

	// 6. Large catalog (10,000 entries) completes well inside the 25 ms foreground cap
	// because no per-file stat sweep is performed.
	largeEntries := make([]sourcecatalog.Entry, 0, 10000)
	for i := 0; i < 10000; i++ {
		largeEntries = append(largeEntries, sourcecatalog.Entry{
			RootID: "root-a",
			Path:   fmt.Sprintf("dir%02d/file%04d.go", i%50, i),
			Size:   128,
		})
	}
	largeProvider := workspaceManifestProvider{
		getSession: func(context.Context, string) (*api.Session, error) { return sess, nil },
		getRoots:   func(context.Context, *api.Session) ([]projectroot.RootRef, error) { return roots, nil },
		currentSnapshot: func(context.Context, string, []sourcecatalog.Root) sourcecatalog.Snapshot {
			return sourcecatalog.Snapshot{State: sourcecatalog.StateReady, Revision: 9, Entries: largeEntries}
		},
	}
	dlCtx, dlCancel := context.WithTimeout(ctx, sourcenav.DefaultForegroundBudget)
	defer dlCancel()
	start := time.Now()
	lm, ok := largeProvider.SnapshotManifest(dlCtx, "root-a", "primary")
	if !ok || len(lm.Files) != 10000 {
		t.Fatalf("large catalog manifest failed: ok=%v len=%d elapsed=%v", ok, len(lm.Files), time.Since(start))
	}
}

func TestProductionManifestProviderColdToComplete63FileFixture(t *testing.T) {
	// Warm Go grammar once for steady-state 25 ms foreground measurement.
	_ = repomap.TagsFromBytes(t.Context(), "warm.go", []byte("package warm\nfunc w() {}\n"))

	rootDir := t.TempDir()
	before := "package pkg\n\nfunc Compute(x int) int {\n\treturn x + 1\n}\n"
	after := "package pkg\n\nfunc Compute(x int) int {\n\treturn x + 2\n}\n"

	testutil.FailErr(t, "mkdir pkg", os.MkdirAll(filepath.Join(rootDir, "pkg"), 0o755))
	testutil.FailErr(t, "mkdir callers", os.MkdirAll(filepath.Join(rootDir, "callers"), 0o755))
	testutil.FailErr(t, "write compute.go", os.WriteFile(filepath.Join(rootDir, "pkg", "compute.go"), []byte(after), 0o644))
	for i := 1; i <= 63; i++ {
		src := fmt.Sprintf("package c%d\n\nfunc Use%d() int {\n\treturn Compute(%d)\n}\n", i, i, i)
		p := filepath.Join(rootDir, "callers", fmt.Sprintf("f%02d.go", i))
		testutil.FailErr(t, "write caller", os.WriteFile(p, []byte(src), 0o644))
	}

	cat := sourcecatalog.New()
	t.Cleanup(func() { _ = cat.Drain(context.Background()) })

	sess := &api.Session{ID: "sess-63", ProjectID: "proj-63"}
	roots := []projectroot.RootRef{{ID: "r1", Path: rootDir}}
	provider := workspaceManifestProvider{
		getSession:      func(context.Context, string) (*api.Session, error) { return sess, nil },
		getRoots:        func(context.Context, *api.Session) ([]projectroot.RootRef, error) { return roots, nil },
		currentSnapshot: cat.Current,
	}
	svc := sourcenav.NewService(cat.Captures, provider, nil)

	ctx := guidance.WithAdvisoryDeliveryMeta(t.Context(), guidance.AdvisoryDeliveryMeta{
		SessionID: sess.ID,
		ProjectID: sess.ProjectID,
		TurnID:    "turn-1",
		CallerID:  sess.ID,
	})
	writeIn := sourcenav.EvaluateInput{
		SessionID: sess.ID,
		ProjectID: sess.ProjectID,
		TurnID:    "turn-1",
		CallerID:  sess.ID,
		Observation: sourcenav.Observation{
			InvocationID: "inv-write-1",
			Writes: []sourcenav.CommittedWrite{{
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

	// 1. Cold catalog: SnapshotManifest reports partial (indexing) without blocking.
	coldManifest, ok := provider.SnapshotManifest(ctx, "r1", "primary")
	if !ok || coldManifest.Enumerated {
		t.Fatalf("cold catalog must be partial, got ok=%v enumerated=%v", ok, coldManifest.Enumerated)
	}
	coldPending, coldOK := svc.Prepare(ctx, writeIn)
	if !coldOK || !coldPending.HasNote() || coldPending.Note.CoverageComplete {
		t.Fatalf("cold write must emit partial indexing note, got ok=%v note=%+v", coldOK, coldPending.Note)
	}
	svc.Settle(coldPending, true, true)

	// 2. Warm the real sourcecatalog background snapshot -> entries carry real FileObservation pins.
	snap, err := cat.Snapshot(t.Context(), sess.ProjectID, []sourcecatalog.Root{{ID: "r1", Path: rootDir}})
	testutil.FailErr(t, "warm catalog snapshot", err)
	if snap.State != sourcecatalog.StateReady || len(snap.Entries) < 64 {
		t.Fatalf("expected ready snapshot with >=64 entries, got state=%s entries=%d", snap.State, len(snap.Entries))
	}

	warmManifest, ok := provider.SnapshotManifest(ctx, "r1", "primary")
	if !ok || !warmManifest.Enumerated || len(warmManifest.Files) != 64 {
		t.Fatalf("expected enumerated 64-file manifest, got ok=%v enum=%v files=%d", ok, warmManifest.Enumerated, len(warmManifest.Files))
	}
	for _, f := range warmManifest.Files {
		if !f.Version.Known || f.Version.Links == 0 {
			t.Fatalf("catalog entry %q missing authoritative FileObservation pin: %+v", f.Path, f.Version)
		}
	}

	// 3. Warm captures via background StartPreparation, then verify foreground 25 ms lookup returns complete 63/63.
	prep := cat.Captures.StartPreparation(t.Context(), navcapture.ReachRequest{
		Manifest:    warmManifest,
		Language:    "go",
		TargetNames: []string{"Compute"},
		Role:        navcapture.ReachRoleCall,
		Analyzer: func(aCtx context.Context, path string, src []byte) (navcapture.FileCapture, error) {
			out := repomap.TagsFromBytes(aCtx, path, src)
			fc := navcapture.FileCapture{Language: out.Language}
			for _, d := range out.Definitions {
				fc.Definitions = append(fc.Definitions, navcapture.CaptureDefinition{
					Kind: d.Kind, Name: d.Name, FirstLine: d.FirstLine, LastLine: d.LastLine, StartByte: d.StartByte, EndByte: d.EndByte,
				})
			}
			for _, c := range out.Calls {
				fc.Calls = append(fc.Calls, navcapture.CaptureCall{
					Name: c.Name, Line: c.Line, StartByte: c.StartByte, EndByte: c.EndByte,
				})
			}
			return fc, nil
		},
	})
	<-prep.Done()
	prep.Unsubscribe()

	writeIn.TurnID = "turn-2"
	writeIn.Observation.InvocationID = "inv-write-2"
	warmPending, warmOK := svc.Prepare(ctx, writeIn)
	if !warmOK || !warmPending.HasNote() {
		t.Fatalf("warm 63-file write must emit complete note within 25 ms, got ok=%v note=%+v", warmOK, warmPending.Note)
	}
	if !warmPending.Note.CoverageComplete || warmPending.Note.DistinctFiles != 63 || warmPending.Note.DistinctSites != 63 {
		t.Fatalf("got complete=%v files=%d sites=%d, want true/63/63",
			warmPending.Note.CoverageComplete, warmPending.Note.DistinctFiles, warmPending.Note.DistinctSites)
	}
	svc.Settle(warmPending, true, true)
}
