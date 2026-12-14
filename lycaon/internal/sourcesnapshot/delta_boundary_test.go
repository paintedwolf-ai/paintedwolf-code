package sourcesnapshot

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/sourcescope"
	"github.com/lycaon/lycaon/internal/testutil"
)

func boundedTestScope(root string, budgets sandbox.SurveyBudgets) *sourcescope.Scope {
	return sourcescope.New(root, sourcescope.Options{
		Plane: sourcescope.Plane{
			IgnoreFiles: true,
			Budgets:     budgets,
		},
	})
}

func publishInitialSnapshot(t *testing.T, store *Store, root string, scope *sourcescope.Scope) Snapshot {
	t.Helper()
	snap, err := store.Ensure(t.Context(), Request{
		Roots:     []Root{{Path: root}},
		Scope:     scope,
		Unwatched: true,
	})
	testutil.FailErr(t, "publish initial snapshot", err)
	return snap
}

// publishControlledDelta exercises the ordered candidate -> applyDelta -> publishCandidates
// path directly, independent of platform watcher settlement guarantees.
func publishControlledDelta(t *testing.T, store *Store, root string, scope *sourcescope.Scope, base Snapshot, paths ...string) Snapshot {
	t.Helper()
	_, manifests, err := store.load(t.Context(), base.ID)
	testutil.FailErr(t, "load base manifest", err)
	if len(manifests) != 1 {
		t.Fatalf("base snapshot %s has %d manifests, want 1", base.ID, len(manifests))
	}
	req := Request{Roots: []Root{{Path: root}}, Scope: scope}
	plan := deltaPlan{
		covered:    manifests[0],
		boundaries: append([]Boundary(nil), base.Boundaries...),
		scopeID:    scope.Identity(),
		paths:      paths,
	}
	cand, err := store.candidate(t.Context(), req, Root{Path: root}, plan)
	testutil.FailErr(t, "apply controlled delta", err)
	defer cand.close(t.Context(), store)
	snap, _, _, err := store.publishCandidates(t.Context(), req, []rootCapture{{candidate: cand, plan: plan}}, CaptureExact, time.Now())
	testutil.FailErr(t, "publish controlled delta", err)
	return snap
}

func assertSnapshotMatchesDirect(t *testing.T, deltaStore *Store, deltaSnap Snapshot, root string, scope *sourcescope.Scope) Snapshot {
	t.Helper()
	directStore := openSnapshotStore(t)
	directSnap, err := directStore.Ensure(t.Context(), Request{
		Roots:     []Root{{Path: root}},
		Scope:     scope,
		Unwatched: true,
	})
	testutil.FailErr(t, "independent direct capture", err)

	deltaEntries := entryPaths(t, deltaStore, deltaSnap)
	directEntries := entryPaths(t, directStore, directSnap)
	if !reflect.DeepEqual(deltaEntries, directEntries) {
		t.Fatalf("delta entries differ from independent direct capture on unchanged disk:\n  delta:  %v\n  direct: %v", deltaEntries, directEntries)
	}
	if deltaSnap.FileCount != directSnap.FileCount {
		t.Fatalf("FileCount = %d, direct capture = %d", deltaSnap.FileCount, directSnap.FileCount)
	}
	if deltaSnap.MerkleSHA256 != directSnap.MerkleSHA256 {
		t.Fatalf("MerkleSHA256 = %q, direct capture = %q", deltaSnap.MerkleSHA256, directSnap.MerkleSHA256)
	}
	if deltaSnap.AdmissionMode != directSnap.AdmissionMode {
		t.Fatalf("AdmissionMode = %q, direct capture = %q", deltaSnap.AdmissionMode, directSnap.AdmissionMode)
	}
	deltaBounds := sortedBoundaries(deltaSnap.Boundaries)
	directBounds := sortedBoundaries(directSnap.Boundaries)
	if !reflect.DeepEqual(deltaBounds, directBounds) {
		t.Fatalf("Boundaries = %+v, direct capture = %+v", deltaBounds, directBounds)
	}
	return directSnap
}

func sortedBoundaries(in []Boundary) []Boundary {
	out := append([]Boundary(nil), in...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].Reason < out[j].Reason
	})
	return out
}

func TestDeltaBeneathCarriedBoundaryMatchesDirectCapture(t *testing.T) {
	t.Run("root_directory_cap_write_does_not_leak", func(t *testing.T) {
		store := openSnapshotStore(t)
		root := t.TempDir()
		for _, name := range []string{"f0.go", "f1.go", "f2.go", "f3.go"} {
			writeSource(t, root, name, "package root // "+name+"\n")
		}
		scope := boundedTestScope(root, sandbox.SurveyBudgets{DirectoryEntries: 3})
		first := publishInitialSnapshot(t, store, root, scope)
		if first.FileCount != 0 || first.AdmissionMode != AdmissionScopeBounded {
			t.Fatalf("initial root = (files=%d admission=%q boundaries=%+v), want 0 scope_bounded", first.FileCount, first.AdmissionMode, first.Boundaries)
		}

		writeSource(t, root, "f0.go", "package root // edited\n")
		second := publishControlledDelta(t, store, root, scope, first, "f0.go")
		assertSnapshotMatchesDirect(t, store, second, root, scope)
	})

	t.Run("nested_directory_cap_write_does_not_leak", func(t *testing.T) {
		store := openSnapshotStore(t)
		root := t.TempDir()
		writeSource(t, root, "src/keep.go", "package src\n")
		for _, name := range []string{"data/f0.go", "data/f1.go", "data/f2.go", "data/f3.go"} {
			writeSource(t, root, name, "package data // "+name+"\n")
		}
		scope := boundedTestScope(root, sandbox.SurveyBudgets{DirectoryEntries: 3})
		first := publishInitialSnapshot(t, store, root, scope)
		if first.FileCount != 1 {
			t.Fatalf("initial files = %d, want 1 (src/keep.go)", first.FileCount)
		}

		writeSource(t, root, "data/f0.go", "package data // edited\n")
		second := publishControlledDelta(t, store, root, scope, first, "data/f0.go")
		assertSnapshotMatchesDirect(t, store, second, root, scope)
	})

	t.Run("deep_nested_directory_cap_file_and_dir_events", func(t *testing.T) {
		store := openSnapshotStore(t)
		root := t.TempDir()
		for _, name := range []string{"a/b/f0.go", "a/b/f1.go", "a/b/f2.go", "a/b/sub/deep.go"} {
			writeSource(t, root, name, "package ab // "+name+"\n")
		}
		scope := boundedTestScope(root, sandbox.SurveyBudgets{DirectoryEntries: 3})
		first := publishInitialSnapshot(t, store, root, scope)

		writeSource(t, root, "a/b/sub/deep.go", "package ab // edited\n")
		second := publishControlledDelta(t, store, root, scope, first, "a/b/sub/deep.go")
		assertSnapshotMatchesDirect(t, store, second, root, scope)

		writeSource(t, root, "a/b/sub/extra.go", "package ab // extra\n")
		third := publishControlledDelta(t, store, root, scope, second, "a/b/sub")
		assertSnapshotMatchesDirect(t, store, third, root, scope)
	})

	t.Run("delete_lifts_root_directory_cap", func(t *testing.T) {
		store := openSnapshotStore(t)
		root := t.TempDir()
		for _, name := range []string{"f0.go", "f1.go", "f2.go", "f3.go"} {
			writeSource(t, root, name, "package root // "+name+"\n")
		}
		scope := boundedTestScope(root, sandbox.SurveyBudgets{DirectoryEntries: 3})
		first := publishInitialSnapshot(t, store, root, scope)

		testutil.FailErr(t, "remove f2", os.Remove(filepath.Join(root, "f2.go")))
		testutil.FailErr(t, "remove f3", os.Remove(filepath.Join(root, "f3.go")))
		second := publishControlledDelta(t, store, root, scope, first, "f2.go", "f3.go")
		if second.FileCount != 2 || second.AdmissionMode != AdmissionScope {
			t.Fatalf("after lift = (files=%d admission=%q boundaries=%+v), want 2 scope", second.FileCount, second.AdmissionMode, second.Boundaries)
		}
		assertSnapshotMatchesDirect(t, store, second, root, scope)
	})

	t.Run("delete_lifts_nested_directory_cap", func(t *testing.T) {
		store := openSnapshotStore(t)
		root := t.TempDir()
		writeSource(t, root, "src/keep.go", "package src\n")
		for _, name := range []string{"data/f0.go", "data/f1.go", "data/f2.go", "data/f3.go"} {
			writeSource(t, root, name, "package data // "+name+"\n")
		}
		scope := boundedTestScope(root, sandbox.SurveyBudgets{DirectoryEntries: 3})
		first := publishInitialSnapshot(t, store, root, scope)

		testutil.FailErr(t, "remove data/f2", os.Remove(filepath.Join(root, "data", "f2.go")))
		testutil.FailErr(t, "remove data/f3", os.Remove(filepath.Join(root, "data", "f3.go")))
		second := publishControlledDelta(t, store, root, scope, first, "data/f2.go", "data/f3.go")
		if second.FileCount != 3 || second.AdmissionMode != AdmissionScope {
			t.Fatalf("after lift = (files=%d admission=%q boundaries=%+v), want 3 scope", second.FileCount, second.AdmissionMode, second.Boundaries)
		}
		assertSnapshotMatchesDirect(t, store, second, root, scope)
	})

	t.Run("rename_and_remove_bounded_directory", func(t *testing.T) {
		store := openSnapshotStore(t)
		root := t.TempDir()
		writeSource(t, root, "src/keep.go", "package src\n")
		for _, name := range []string{"data/f0.go", "data/f1.go", "data/f2.go", "data/f3.go"} {
			writeSource(t, root, name, "package data // "+name+"\n")
		}
		scope := boundedTestScope(root, sandbox.SurveyBudgets{DirectoryEntries: 3})
		first := publishInitialSnapshot(t, store, root, scope)

		testutil.FailErr(t, "rename data", os.Rename(filepath.Join(root, "data"), filepath.Join(root, "moved")))
		second := publishControlledDelta(t, store, root, scope, first, "data", "moved")
		assertSnapshotMatchesDirect(t, store, second, root, scope)

		testutil.FailErr(t, "remove moved", os.RemoveAll(filepath.Join(root, "moved")))
		third := publishControlledDelta(t, store, root, scope, second, "moved")
		if third.AdmissionMode != AdmissionScope || len(third.Boundaries) != 0 {
			t.Fatalf("after remove = (admission=%q boundaries=%+v), want scope with no boundaries", third.AdmissionMode, third.Boundaries)
		}
		assertSnapshotMatchesDirect(t, store, third, root, scope)
	})

	t.Run("subtree_cap_edit_and_lift", func(t *testing.T) {
		store := openSnapshotStore(t)
		root := t.TempDir()
		writeSource(t, root, "src/keep.go", "package src\n")
		for _, name := range []string{"data/sub/f0.go", "data/sub/f1.go", "data/sub/f2.go", "data/sub/f3.go"} {
			writeSource(t, root, name, "package sub // "+name+"\n")
		}
		scope := boundedTestScope(root, sandbox.SurveyBudgets{DirectoryEntries: 100, SubtreeEntries: 3, WalkEntries: 100})
		first := publishInitialSnapshot(t, store, root, scope)
		if first.AdmissionMode != AdmissionScopeBounded {
			t.Fatalf("initial admission = %q, want scope_bounded", first.AdmissionMode)
		}

		writeSource(t, root, "data/sub/f3.go", "package sub // edited\n")
		second := publishControlledDelta(t, store, root, scope, first, "data/sub/f3.go")
		assertSnapshotMatchesDirect(t, store, second, root, scope)

		testutil.FailErr(t, "remove f2", os.Remove(filepath.Join(root, "data", "sub", "f2.go")))
		testutil.FailErr(t, "remove f3", os.Remove(filepath.Join(root, "data", "sub", "f3.go")))
		third := publishControlledDelta(t, store, root, scope, second, "data/sub/f2.go", "data/sub/f3.go")
		if third.AdmissionMode != AdmissionScope {
			t.Fatalf("after lift admission = %q boundaries=%+v, want scope", third.AdmissionMode, third.Boundaries)
		}
		assertSnapshotMatchesDirect(t, store, third, root, scope)
	})

	t.Run("walk_budget_edit_and_lift", func(t *testing.T) {
		store := openSnapshotStore(t)
		root := t.TempDir()
		for _, name := range []string{"a/f0.go", "a/f1.go", "z/z0.go", "z/z1.go"} {
			writeSource(t, root, name, "package walk // "+name+"\n")
		}
		scope := boundedTestScope(root, sandbox.SurveyBudgets{DirectoryEntries: 100, SubtreeEntries: 100, WalkEntries: 4})
		first := publishInitialSnapshot(t, store, root, scope)
		if first.AdmissionMode != AdmissionScopeBounded {
			t.Fatalf("initial admission = %q, want scope_bounded", first.AdmissionMode)
		}

		writeSource(t, root, "z/z1.go", "package walk // edited\n")
		second := publishControlledDelta(t, store, root, scope, first, "z/z1.go")
		assertSnapshotMatchesDirect(t, store, second, root, scope)

		testutil.FailErr(t, "remove z", os.RemoveAll(filepath.Join(root, "z")))
		third := publishControlledDelta(t, store, root, scope, second, "z")
		if third.AdmissionMode != AdmissionScope {
			t.Fatalf("after lift admission = %q boundaries=%+v, want scope", third.AdmissionMode, third.Boundaries)
		}
		assertSnapshotMatchesDirect(t, store, third, root, scope)
	})

	t.Run("ancestor_budget_enforced_when_nested_directory_cap_lifts", func(t *testing.T) {
		store := openSnapshotStore(t)
		root := t.TempDir()
		for _, name := range []string{"a/keep0.go", "a/keep1.go", "a/keep2.go", "a/b/f0.go", "a/b/f1.go", "a/b/f2.go", "a/b/f3.go"} {
			writeSource(t, root, name, "package ab // "+name+"\n")
		}
		scope := boundedTestScope(root, sandbox.SurveyBudgets{DirectoryEntries: 3, SubtreeEntries: 4, WalkEntries: 100})
		first := publishInitialSnapshot(t, store, root, scope)
		if first.AdmissionMode != AdmissionScopeBounded {
			t.Fatalf("initial admission = %q, want scope_bounded", first.AdmissionMode)
		}

		// Removing a/b/f3.go brings a/b to 3 entries (within DirectoryEntries=3),
		// so entering a/b now exceeds ancestor a's SubtreeEntries=4.
		testutil.FailErr(t, "remove a/b/f3.go", os.Remove(filepath.Join(root, "a", "b", "f3.go")))
		second := publishControlledDelta(t, store, root, scope, first, "a/b/f3.go")
		assertSnapshotMatchesDirect(t, store, second, root, scope)
	})

	t.Run("root_directory_cap_crossed_from_unbounded", func(t *testing.T) {
		store := openSnapshotStore(t)
		root := t.TempDir()
		for _, name := range []string{"f0.go", "f1.go", "f2.go"} {
			writeSource(t, root, name, "package root // "+name+"\n")
		}
		scope := boundedTestScope(root, sandbox.SurveyBudgets{DirectoryEntries: 3})
		first := publishInitialSnapshot(t, store, root, scope)
		if first.FileCount != 3 || first.AdmissionMode != AdmissionScope {
			t.Fatalf("initial = (files=%d admission=%q), want 3 scope", first.FileCount, first.AdmissionMode)
		}

		writeSource(t, root, "f3.go", "package root // f3.go\n")
		second := publishControlledDelta(t, store, root, scope, first, "f3.go")
		if second.FileCount != 0 || second.AdmissionMode != AdmissionScopeBounded {
			t.Fatalf("after crossing root cap = (files=%d admission=%q boundaries=%+v), want 0 scope_bounded", second.FileCount, second.AdmissionMode, second.Boundaries)
		}
		assertSnapshotMatchesDirect(t, store, second, root, scope)
	})

	t.Run("nested_directory_cap_crossed_from_unbounded", func(t *testing.T) {
		store := openSnapshotStore(t)
		root := t.TempDir()
		writeSource(t, root, "src/keep.go", "package src\n")
		for _, name := range []string{"data/f0.go", "data/f1.go", "data/f2.go"} {
			writeSource(t, root, name, "package data // "+name+"\n")
		}
		scope := boundedTestScope(root, sandbox.SurveyBudgets{DirectoryEntries: 3})
		first := publishInitialSnapshot(t, store, root, scope)
		if first.FileCount != 4 || first.AdmissionMode != AdmissionScope {
			t.Fatalf("initial = (files=%d admission=%q), want 4 scope", first.FileCount, first.AdmissionMode)
		}

		writeSource(t, root, "data/f3.go", "package data // f3.go\n")
		second := publishControlledDelta(t, store, root, scope, first, "data/f3.go")
		if second.FileCount != 1 || second.AdmissionMode != AdmissionScopeBounded {
			t.Fatalf("after crossing nested cap = (files=%d admission=%q boundaries=%+v), want 1 scope_bounded", second.FileCount, second.AdmissionMode, second.Boundaries)
		}
		assertSnapshotMatchesDirect(t, store, second, root, scope)
	})

	t.Run("cap_lifted_then_crossed_again", func(t *testing.T) {
		store := openSnapshotStore(t)
		root := t.TempDir()
		writeSource(t, root, "src/keep.go", "package src\n")
		for _, name := range []string{"data/f0.go", "data/f1.go", "data/f2.go", "data/f3.go"} {
			writeSource(t, root, name, "package data // "+name+"\n")
		}
		scope := boundedTestScope(root, sandbox.SurveyBudgets{DirectoryEntries: 3, SubtreeEntries: 100, WalkEntries: 100})
		first := publishInitialSnapshot(t, store, root, scope)
		if first.FileCount != 1 || first.AdmissionMode != AdmissionScopeBounded {
			t.Fatalf("initial = (files=%d admission=%q), want 1 scope_bounded", first.FileCount, first.AdmissionMode)
		}

		testutil.FailErr(t, "remove data/f3.go", os.Remove(filepath.Join(root, "data", "f3.go")))
		second := publishControlledDelta(t, store, root, scope, first, "data/f3.go")
		if second.FileCount != 4 || second.AdmissionMode != AdmissionScope {
			t.Fatalf("after lift = (files=%d admission=%q boundaries=%+v), want 4 scope", second.FileCount, second.AdmissionMode, second.Boundaries)
		}
		assertSnapshotMatchesDirect(t, store, second, root, scope)

		writeSource(t, root, "data/f4.go", "package data // f4.go\n")
		third := publishControlledDelta(t, store, root, scope, second, "data/f4.go")
		if third.FileCount != 1 || third.AdmissionMode != AdmissionScopeBounded {
			t.Fatalf("after re-crossing cap = (files=%d admission=%q boundaries=%+v), want 1 scope_bounded", third.FileCount, third.AdmissionMode, third.Boundaries)
		}
		assertSnapshotMatchesDirect(t, store, third, root, scope)
	})
}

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
