package app

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcenav"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestWorkspaceManifestProviderMultiRootStaleViewAndCancellation(t *testing.T) {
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
		t.Fatalf("expected no foreground stat pin when catalog pin is absent: %+v", m.Files[0])
	}

	// 2. Non-primary/overlay view MUST NOT be represented with unrelated live workspace bytes.
	if _, ok := provider.SnapshotManifest(ctx, "root-a", "overlay-branch-1"); ok {
		t.Fatal("overlay view must not be satisfied with live primary workspace bytes")
	}

	// 3. Unattached root or mismatched project is refused.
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

	// 4. Pre-canceled context returns immediately without querying snapshot.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, ok := provider.SnapshotManifest(canceledCtx, "root-a", "primary"); ok {
		t.Fatal("canceled context must refuse manifest")
	}

	// 5. Large catalog (10,000 entries) completes well inside the 25 ms foreground cap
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
