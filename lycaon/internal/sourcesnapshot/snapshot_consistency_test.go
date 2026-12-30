package sourcesnapshot

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestIsCurrentDetectsSwappedAdmittedPathsWithSameCount(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	testutil.FailErr(t, "write a.go", os.WriteFile(filepath.Join(root, "a.go"), []byte("package a\n"), 0o644))
	testutil.FailErr(t, "write b.go", os.WriteFile(filepath.Join(root, "b.go"), []byte("package b\n"), 0o644))
	testutil.FailErr(t, "write gitignore ignoring b.go", os.WriteFile(filepath.Join(root, ".gitignore"), []byte(".gitignore\nb.go\n"), 0o644))

	s := openSnapshotStore(t)
	snap, err := s.Ensure(ctx, Request{Roots: []Root{{Path: root}}, Verify: VerifyContent})
	testutil.FailErr(t, "initial capture", err)
	if snap.FileCount != 1 {
		t.Fatalf("FileCount = %d, want 1 (only a.go admitted)", snap.FileCount)
	}
	current, err := s.IsCurrent(ctx, snap.ID)
	testutil.FailErr(t, "IsCurrent before gitignore swap", err)
	if !current {
		t.Fatal("expected initial snapshot to be current")
	}

	// Swap .gitignore so a.go is now ignored and b.go is admitted.
	// FileCount stays 1 and a.go remains untouched on disk.
	testutil.FailErr(t, "swap gitignore to ignore a.go", os.WriteFile(filepath.Join(root, ".gitignore"), []byte(".gitignore\na.go\n"), 0o644))

	current, err = s.IsCurrent(ctx, snap.ID)
	testutil.FailErr(t, "IsCurrent after gitignore swap", err)
	if current {
		t.Fatal("IsCurrent returned true after admitted path swapped from a.go to b.go with same count")
	}
}

func TestPublishReplacesBoundariesForSameSnapshotID(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	testutil.FailErr(t, "write a.go", os.WriteFile(filepath.Join(root, "a.go"), []byte("package a\n"), 0o644))

	s := openSnapshotStore(t)
	req := Request{Roots: []Root{{Path: root}}, Verify: VerifyContent}
	cand, err := s.survey(ctx, req, Root{Path: root}, SurveyPhaseInitial, SurveyNoCoveredHead)
	testutil.FailErr(t, "survey", err)
	defer cand.close(ctx, s)
	manifest, err := cand.manifest(ctx, s)
	testutil.FailErr(t, "manifest", err)

	withBoundary := []publishedRoot{{
		root:     Root{Path: root},
		manifest: manifest,
		boundaries: []Boundary{{
			RootPath: root,
			Path:     "too-large",
			Reason:   sandbox.BoundaryReason("directory_cap"),
			Detail:   "exceeded directory cap",
			Entries:  999,
		}},
	}}
	snap1, err := s.publish(ctx, req, withBoundary, CaptureExact, AdmissionScopeBounded)
	testutil.FailErr(t, "publish with boundary", err)

	withoutBoundary := []publishedRoot{{
		root:     Root{Path: root},
		manifest: manifest,
	}}
	snap2, err := s.publish(ctx, req, withoutBoundary, CaptureExact, AdmissionScopeBounded)
	testutil.FailErr(t, "publish without boundary", err)
	if snap1.ID != snap2.ID {
		t.Fatalf("expected identical snapshot ID for identical file set: %q vs %q", snap1.ID, snap2.ID)
	}

	got, err := s.queries.ListSourceSnapshotBoundaries(ctx, snap2.ID)
	testutil.FailErr(t, "list boundaries after removal", err)
	if len(got) != 0 {
		t.Fatalf("stale boundaries remained after republish: %+v", got)
	}
}

func TestConcurrentPublishLeavesCompleteBoundarySet(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	testutil.FailErr(t, "write a.go", os.WriteFile(filepath.Join(root, "a.go"), []byte("package a\n"), 0o644))

	s := openSnapshotStore(t)
	req := Request{Roots: []Root{{Path: root}}, Verify: VerifyContent}
	cand, err := s.survey(ctx, req, Root{Path: root}, SurveyPhaseInitial, SurveyNoCoveredHead)
	testutil.FailErr(t, "survey", err)
	defer cand.close(ctx, s)
	manifest, err := cand.manifest(ctx, s)
	testutil.FailErr(t, "manifest", err)

	setA := []publishedRoot{{
		root:     Root{Path: root},
		manifest: manifest,
		boundaries: []Boundary{
			{RootPath: root, Path: "a1", Reason: sandbox.BoundaryReason("directory_cap"), Detail: "A1", Entries: 10},
			{RootPath: root, Path: "a2", Reason: sandbox.BoundaryReason("directory_cap"), Detail: "A2", Entries: 20},
		},
	}}
	setB := []publishedRoot{{
		root:     Root{Path: root},
		manifest: manifest,
		boundaries: []Boundary{
			{RootPath: root, Path: "b1", Reason: sandbox.BoundaryReason("directory_cap"), Detail: "B1", Entries: 30},
			{RootPath: root, Path: "b2", Reason: sandbox.BoundaryReason("directory_cap"), Detail: "B2", Entries: 40},
		},
	}}
	var wg sync.WaitGroup
	errs := make(chan error, 12)
	var snapID string
	var mu sync.Mutex
	for i := range 12 {
		wg.Add(1)
		roots := setA
		if i%2 == 1 {
			roots = setB
		}
		go func(pr []publishedRoot) {
			defer wg.Done()
			snap, perr := s.publish(ctx, req, pr, CaptureExact, AdmissionScopeBounded)
			if perr == nil {
				mu.Lock()
				snapID = snap.ID
				mu.Unlock()
			}
			errs <- perr
		}(roots)
	}
	wg.Wait()
	close(errs)
	for perr := range errs {
		testutil.FailErr(t, "concurrent publish", perr)
	}
	final, err := s.queries.ListSourceSnapshotBoundaries(ctx, snapID)
	testutil.FailErr(t, "list boundaries after concurrent publishes", err)
	isSetA := len(final) == 2 && final[0].Path == "a1" && final[1].Path == "a2"
	isSetB := len(final) == 2 && final[0].Path == "b1" && final[1].Path == "b2"
	if !isSetA && !isSetB {
		t.Fatalf("concurrent publishes left incomplete/mixed boundaries: %+v", final)
	}
}

func TestCandidateCloseDeletesStagingWithCanceledContext(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	testutil.FailErr(t, "write a.go", os.WriteFile(filepath.Join(root, "a.go"), []byte("package a\n"), 0o644))

	s := openSnapshotStore(t)
	req := Request{Roots: []Root{{Path: root}}, Verify: VerifyContent}
	cand, err := s.survey(ctx, req, Root{Path: root}, SurveyPhaseInitial, SurveyNoCoveredHead)
	testutil.FailErr(t, "survey", err)
	buildID := cand.build
	if got := countRows(t, s, `SELECT COUNT(*) FROM source_manifest_staging WHERE build_id = '`+buildID+`'`); got != 1 {
		t.Fatalf("staged rows before close = %d, want 1", got)
	}

	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	cand.close(canceledCtx, s)

	if got := countRows(t, s, `SELECT COUNT(*) FROM source_manifest_staging WHERE build_id = '`+buildID+`'`); got != 0 {
		t.Fatalf("staged rows remained after close with canceled context: %d", got)
	}
}

func TestSweepReclaimsAbandonedSameProcessBuild(t *testing.T) {
	ctx := t.Context()
	s := openSnapshotStore(t)
	abandonedID := newBuildID()
	testutil.FailErr(t, "seed abandoned same-process build", s.queries.InsertSourceManifestStaging(ctx, db.InsertSourceManifestStagingParams{
		BuildID: abandonedID, Path: "leaked.go", Identity: string(IdentityStat), Size: 1, Mode: 0o644,
	}))
	_, err := s.Sweep(ctx, time.Now())
	testutil.FailErr(t, "sweep abandoned same-process build", err)
	if got := countRows(t, s, `SELECT COUNT(*) FROM source_manifest_staging WHERE build_id = '`+abandonedID+`'`); got != 0 {
		t.Fatalf("abandoned same-process build was not reclaimed by Sweep: %d rows", got)
	}
}
