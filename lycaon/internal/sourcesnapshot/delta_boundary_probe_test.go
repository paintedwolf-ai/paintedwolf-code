package sourcesnapshot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestBudgetBoundaryResurveyRecordsBudgetReason(t *testing.T) {
	store := openSnapshotStore(t)
	root := t.TempDir()
	for _, name := range []string{"f0.go", "f1.go", "f2.go", "f3.go"} {
		writeSource(t, root, name, "package root // "+name+"\n")
	}
	scope := boundedTestScope(root, sandbox.SurveyBudgets{DirectoryEntries: 3})
	first := publishInitialSnapshot(t, store, root, scope)

	var reasons []SurveyReason
	stop := store.ObserveSurveys(func(ev SurveyEvent) {
		if ev.Phase == SurveyPhaseResurvey {
			reasons = append(reasons, ev.Reason)
		}
	})
	defer stop()

	writeSource(t, root, "f0.go", "package root // edited\n")
	second := publishControlledDelta(t, store, root, scope, first, "f0.go")
	assertSnapshotMatchesDirect(t, store, second, root, scope)
	if len(reasons) != 1 || reasons[0] != SurveyBudgetBoundary {
		t.Fatalf("resurvey reasons = %v, want [%s]", reasons, SurveyBudgetBoundary)
	}
}

func TestDeltaOutsideCarriedBoundaryStaysIncremental(t *testing.T) {
	store := openSnapshotStore(t)
	root := t.TempDir()
	writeSource(t, root, ".gitignore", "ignored/\n")
	writeSource(t, root, "src/main.go", "package src // v1\n")
	writeSource(t, root, "data2/sibling.go", "package data2 // v1\n")
	writeSource(t, root, "ignored/out.o", "ignored")
	// Root has 5 entries (.gitignore, src, data2, ignored, data), staying within
	// DirectoryEntries=5 while data/ (6 files) is bounded.
	for _, name := range []string{"data/f0.go", "data/f1.go", "data/f2.go", "data/f3.go", "data/f4.go", "data/f5.go"} {
		writeSource(t, root, name, "package data // "+name+"\n")
	}
	scope := boundedTestScope(root, sandbox.SurveyBudgets{DirectoryEntries: 5, SubtreeEntries: 100, WalkEntries: 100})
	first := publishInitialSnapshot(t, store, root, scope)
	if first.AdmissionMode != AdmissionScopeBounded || first.FileCount != 3 {
		t.Fatalf("initial = (files=%d admission=%q boundaries=%+v), want 3 scope_bounded", first.FileCount, first.AdmissionMode, first.Boundaries)
	}

	surveys := surveyCount(t, store)
	writeSource(t, root, "src/main.go", "package src // v2\n")
	writeSource(t, root, "data2/sibling.go", "package data2 // v2\n")
	second := publishControlledDelta(t, store, root, scope, first, "src/main.go", "data2/sibling.go")
	if got := surveys(); got != 0 {
		t.Fatalf("root surveys = %d, want 0 for edits outside carried boundary", got)
	}
	assertSnapshotMatchesDirect(t, store, second, root, scope)

	writeSource(t, root, "ignored/out.o", "ignored v2")
	third := publishControlledDelta(t, store, root, scope, second, "ignored/out.o")
	if got := surveys(); got != 0 {
		t.Fatalf("root surveys = %d, want 0 for ignored scope edit", got)
	}
	assertSnapshotMatchesDirect(t, store, third, root, scope)
}

func TestDeltaBeneathCarriedBoundaryThroughEnsureMatchesDirectCapture(t *testing.T) {
	store := openSnapshotStore(t)
	root := t.TempDir()
	coverRoot(t, root)
	writeSource(t, root, "src/keep.go", "package src\n")
	for _, name := range []string{"data/f0.go", "data/f1.go", "data/f2.go", "data/f3.go"} {
		writeSource(t, root, name, "package data // "+name+"\n")
	}
	scope := boundedTestScope(root, sandbox.SurveyBudgets{DirectoryEntries: 3, SubtreeEntries: 100, WalkEntries: 100})
	req := Request{Roots: []Root{{Path: root}}, Scope: scope}
	first, err := store.Ensure(t.Context(), req)
	testutil.FailErr(t, "publish initial generation", err)
	if first.FileCount != 1 || first.AdmissionMode != AdmissionScopeBounded {
		t.Fatalf("initial = (files=%d admission=%q boundaries=%+v), want 1 scope_bounded", first.FileCount, first.AdmissionMode, first.Boundaries)
	}

	writeSource(t, root, "data/f0.go", "package data // edited\n")
	notifyChange(root, "data/f0.go")
	second, err := store.Ensure(t.Context(), req)
	testutil.FailErr(t, "publish delta generation", err)
	assertSnapshotMatchesDirect(t, store, second, root, scope)
}

func TestDeltaProbeStaleChildAfterAncestorReplacement(t *testing.T) {
	t.Run("replaced_by_symlink_outside_root", func(t *testing.T) {
		store := openSnapshotStore(t)
		root := t.TempDir()
		outside := t.TempDir()
		writeSource(t, root, "keep.go", "package keep\n")
		writeSource(t, root, "a/child.go", "package a\n")
		for i := range 10 {
			writeSource(t, outside, fmt.Sprintf("ext-%02d.go", i), "package ext\n")
		}
		writeSource(t, outside, "child.go", "package outside\n")

		scope := boundedTestScope(root, sandbox.SurveyBudgets{DirectoryEntries: 5, SubtreeEntries: 100, WalkEntries: 100})
		first := publishInitialSnapshot(t, store, root, scope)
		if first.FileCount != 2 {
			t.Fatalf("initial files = %d, want 2", first.FileCount)
		}

		testutil.FailErr(t, "remove a", os.RemoveAll(filepath.Join(root, "a")))
		testutil.FailErr(t, "symlink a to outside", os.Symlink(outside, filepath.Join(root, "a")))

		second := publishControlledDelta(t, store, root, scope, first, "a/child.go")
		if second.FileCount != 1 {
			t.Fatalf("after symlink replacement files = %d, want 1 (only keep.go)", second.FileCount)
		}
		assertSnapshotMatchesDirect(t, store, second, root, scope)
	})

	t.Run("replaced_by_in_root_symlink_to_sibling", func(t *testing.T) {
		store := openSnapshotStore(t)
		root := t.TempDir()
		writeSource(t, root, "a/file.go", "package a // file\n")
		writeSource(t, root, "a/stale.go", "package a // stale\n")
		writeSource(t, root, "b/file.go", "package b // target\n")
		writeSource(t, root, "b/keep.go", "package b // keep\n")

		scope := boundedTestScope(root, sandbox.SurveyBudgets{DirectoryEntries: 5, SubtreeEntries: 100, WalkEntries: 100})
		first := publishInitialSnapshot(t, store, root, scope)
		if first.FileCount != 4 {
			t.Fatalf("initial files = %d, want 4", first.FileCount)
		}

		testutil.FailErr(t, "remove a", os.RemoveAll(filepath.Join(root, "a")))
		testutil.FailErr(t, "symlink a to b", os.Symlink("b", filepath.Join(root, "a")))

		second := publishControlledDelta(t, store, root, scope, first, "a/file.go")
		entries := entryPaths(t, store, second)
		if len(entries) != 2 {
			t.Fatalf("after in-root symlink replacement entries = %v, want only b/file.go and b/keep.go", entries)
		}
		if _, leaked := entries["a/file.go"]; leaked {
			t.Fatalf("symlink alias a/file.go was admitted: %v", entries)
		}
		if _, stale := entries["a/stale.go"]; stale {
			t.Fatalf("stale sibling a/stale.go remained after ancestor replacement: %v", entries)
		}
		if _, ok := entries["b/file.go"]; !ok {
			t.Fatalf("real target b/file.go lost: %v", entries)
		}
		if _, ok := entries["b/keep.go"]; !ok {
			t.Fatalf("real target b/keep.go lost: %v", entries)
		}
		assertSnapshotMatchesDirect(t, store, second, root, scope)
	})

	t.Run("replaced_by_regular_file", func(t *testing.T) {
		store := openSnapshotStore(t)
		root := t.TempDir()
		writeSource(t, root, "keep.go", "package keep\n")
		writeSource(t, root, "a/child.go", "package a\n")
		scope := boundedTestScope(root, sandbox.SurveyBudgets{DirectoryEntries: 5, SubtreeEntries: 100, WalkEntries: 100})
		first := publishInitialSnapshot(t, store, root, scope)

		testutil.FailErr(t, "remove a", os.RemoveAll(filepath.Join(root, "a")))
		writeSource(t, root, "a", "regular file replacing dir\n")

		second := publishControlledDelta(t, store, root, scope, first, "a/child.go")
		assertSnapshotMatchesDirect(t, store, second, root, scope)
	})
}

func TestDeltaProbeHonorsContextCancellation(t *testing.T) {
	store := openSnapshotStore(t)
	root := t.TempDir()
	writeSource(t, root, "a/keep.go", "package a\n")
	scope := boundedTestScope(root, sandbox.SurveyBudgets{DirectoryEntries: 10, SubtreeEntries: 100, WalkEntries: 100})
	first := publishInitialSnapshot(t, store, root, scope)

	_, manifests, err := store.load(t.Context(), first.ID)
	testutil.FailErr(t, "load base manifest", err)
	writeSource(t, root, "a/new.go", "package a // new\n")

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	plan := deltaPlan{
		covered:    manifests[0],
		boundaries: append([]Boundary(nil), first.Boundaries...),
		scopeID:    scope.Identity(),
		paths:      []string{"a/new.go"},
	}
	cand, err := store.candidate(canceledCtx, Request{Roots: []Root{{Path: root}}, Scope: scope}, Root{Path: root}, plan)
	if cand != nil {
		cand.close(t.Context(), store)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled delta candidate err = %v, want context.Canceled", err)
	}

	// A stop after the first batch of a large directory ends the listing there.
	bigRoot := t.TempDir()
	for i := range 300 {
		writeSource(t, bigRoot, fmt.Sprintf("many/f-%03d.go", i), "package many\n")
	}
	handle, err := os.OpenRoot(bigRoot)
	testutil.FailErr(t, "open big root", err)
	defer func() { _ = handle.Close() }()
	r := &deltaBoundaryReconciler{store: store, dirCap: 400, rootHandle: handle}
	outcome, err := r.probeDirCap(t.Context(), "many")
	testutil.FailErr(t, "probe the whole directory", err)
	if outcome == dirProbeUnknown || outcome == dirProbeExceeded {
		t.Fatalf("probe of 300 entries under a cap of 400 = %v", outcome)
	}
	// Asked before opening and before the first batch, then canceled.
	stopped := &canceledAfter{Context: t.Context(), asks: 2}
	if _, err := r.probeDirCap(stopped, "many"); !errors.Is(err, context.Canceled) {
		t.Fatalf("probe stopped between batches err = %v, want context.Canceled", err)
	}
}

// canceledAfter is canceled once its error was asked for the given number of times.
type canceledAfter struct {
	context.Context
	asks int
}

func (c *canceledAfter) Err() error {
	if c.asks == 0 {
		return context.Canceled
	}
	c.asks--
	return nil
}

func TestDeltaOrdinaryEditOnWideTreeDoesZeroDirProbes(t *testing.T) {
	store := openSnapshotStore(t)
	root := t.TempDir()
	for i := range 100 {
		writeSource(t, root, fmt.Sprintf("root-%03d.go", i), "package root\n")
		writeSource(t, root, fmt.Sprintf("src/file-%03d.go", i), "package src\n")
	}
	for i := range 260 {
		writeSource(t, root, fmt.Sprintf("bulk/item-%03d.go", i), "package bulk\n")
	}
	scope := boundedTestScope(root, sandbox.SurveyBudgets{DirectoryEntries: 250, SubtreeEntries: 1000, WalkEntries: 10000})
	first := publishInitialSnapshot(t, store, root, scope)
	if first.FileCount != 200 || first.AdmissionMode != AdmissionScopeBounded {
		t.Fatalf("initial = (files=%d admission=%q boundaries=%+v), want 200 scope_bounded", first.FileCount, first.AdmissionMode, first.Boundaries)
	}

	before := store.Metrics()
	surveys := surveyCount(t, store)
	writeSource(t, root, "src/file-000.go", "package src // edited\n")
	second := publishControlledDelta(t, store, root, scope, first, "src/file-000.go")
	after := store.Metrics()

	if got := surveys(); got != 0 {
		t.Fatalf("root surveys = %d, want 0 for ordinary edit on wide tree", got)
	}
	if got := after.DirProbes - before.DirProbes; got != 0 {
		t.Fatalf("dir probes = %d, want 0 for ordinary edit to already-admitted file", got)
	}
	assertSnapshotMatchesDirect(t, store, second, root, scope)
}
