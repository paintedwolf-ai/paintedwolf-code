package workerworkspace

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/workspace"
)

func TestBuildChangeMarksHandlesAddedChangedRenamedDeletedAndAncestors(t *testing.T) {
	marks := BuildChangeMarks(workspace.WorkerTreeChangeSet{
		Files: []workspace.WorkerFileChange{
			{RootID: "r1", Path: "src/new.go", Kind: workspace.WorkerChangeAdded},
			{RootID: "r1", Path: "src/sub/mod.go", Kind: workspace.WorkerChangeChanged},
			{RootID: "r1", Path: "src/moved.go", Kind: workspace.WorkerChangeRenamed, RenamedFrom: "src/old.go"},
		},
		Deleted:         2,
		UnmappedChanges: 1,
	})

	if marks.Unavailable || !marks.Ready {
		t.Fatalf("expected ready available marks, got %+v", marks)
	}
	if marks.Summary.Changed != 3 || marks.Summary.Deleted != 2 || marks.Summary.UnmappedChanges != 1 {
		t.Fatalf("summary = %+v, want changed=3 deleted=2 unmapped=1", marks.Summary)
	}
	if fm := marks.Files[RootPath{RootID: "r1", Path: "src/new.go"}]; fm.Kind != workspace.WorkerChangeAdded {
		t.Fatalf("new.go mark = %+v, want added", fm)
	}
	if fm := marks.Files[RootPath{RootID: "r1", Path: "src/sub/mod.go"}]; fm.Kind != workspace.WorkerChangeChanged {
		t.Fatalf("mod.go mark = %+v, want changed", fm)
	}
	if fm := marks.Files[RootPath{RootID: "r1", Path: "src/moved.go"}]; fm.Kind != workspace.WorkerChangeRenamed || fm.RenamedFrom != "src/old.go" {
		t.Fatalf("moved.go mark = %+v, want renamed from src/old.go", fm)
	}
	// Directories must carry contains_changes, never a file change mark.
	for _, dir := range []string{".", "src", "src/sub"} {
		if !marks.Dirs[RootPath{RootID: "r1", Path: dir}] {
			t.Fatalf("expected contains_changes on dir %q", dir)
		}
		if _, isFile := marks.Files[RootPath{RootID: "r1", Path: dir}]; isFile {
			t.Fatalf("directory %q must never be marked as a changed file", dir)
		}
	}
	if marks.Revision == "" {
		t.Fatal("expected non-empty marks revision")
	}
}

func TestBuildChangeMarksKeepsLeadingDoubleDotFilenamesAndRejectsParentTraversal(t *testing.T) {
	marks := BuildChangeMarks(workspace.WorkerTreeChangeSet{
		Files: []workspace.WorkerFileChange{
			{RootID: "r1", Path: "..notes", Kind: workspace.WorkerChangeAdded},
			{RootID: "r1", Path: "docs/..guide.md", Kind: workspace.WorkerChangeChanged},
			{RootID: "r1", Path: "..", Kind: workspace.WorkerChangeChanged},
			{RootID: "r1", Path: "../escape.txt", Kind: workspace.WorkerChangeChanged},
		},
	})

	if _, ok := marks.Files[RootPath{RootID: "r1", Path: "..notes"}]; !ok {
		t.Fatalf("expected ..notes to be kept in change marks, got %+v", marks.Files)
	}
	if _, ok := marks.Files[RootPath{RootID: "r1", Path: "docs/..guide.md"}]; !ok {
		t.Fatalf("expected docs/..guide.md to be kept in change marks, got %+v", marks.Files)
	}
	if _, ok := marks.Files[RootPath{RootID: "r1", Path: ".."}]; ok {
		t.Fatalf("expected .. to be rejected")
	}
	if _, ok := marks.Files[RootPath{RootID: "r1", Path: "../escape.txt"}]; ok {
		t.Fatalf("expected ../escape.txt to be rejected")
	}
	if marks.Summary.Changed != 2 {
		t.Fatalf("summary.Changed = %d, want 2", marks.Summary.Changed)
	}
}

func TestChangeCoalescerBurstOf20YieldsAtMostTwoComputations(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	rerunDone := make(chan struct{})
	var runs atomic.Int64
	var startOnce sync.Once
	var rerunOnce sync.Once

	c := NewChangeCoalescer(t.Context(), func(ctx context.Context) (*ChangeMarks, error) {
		n := runs.Add(1)
		if n == 1 {
			startOnce.Do(func() { close(started) })
			select {
			case <-release:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return BuildChangeMarks(workspace.WorkerTreeChangeSet{
			Files:   []workspace.WorkerFileChange{{RootID: "r1", Path: "a.go", Kind: workspace.WorkerChangeChanged}},
			Deleted: int(n),
		}), nil
	}, func(m *ChangeMarks) {
		if m.Summary.Deleted >= 2 {
			rerunOnce.Do(func() { close(rerunDone) })
		}
	})

	// Trigger first computation and wait until it is in flight.
	c.Trigger()
	select {
	case <-started:
	case <-t.Context().Done():
		t.Fatal("context canceled before first computation started")
	}

	// Fire a burst of 20 triggers while computation 1 is in flight.
	for range 20 {
		c.Trigger()
	}
	close(release)

	// Wait for the coalesced rerun to publish, then Close() waits for all
	// goroutines to finish before checking the exact computation count.
	select {
	case <-rerunDone:
	case <-t.Context().Done():
		t.Fatalf("context canceled waiting for coalesced rerun; runs=%d", runs.Load())
	}
	c.Close()

	if got := runs.Load(); got != 2 {
		t.Fatalf("burst of 20 triggers yielded %d computations, want 2", got)
	}
}
