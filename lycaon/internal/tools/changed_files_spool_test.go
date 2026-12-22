package tools

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/scratch"
)

func TestChangedFilesSpoolOpenAndWriteErrorsAreStickyAndPropagate(t *testing.T) {
	t.Run("spool_open_error", func(t *testing.T) {
		out := &ToolInvocationOut{
			ChangedFiles: ChangedFilesState{
				spoolOpen: func() (*scratch.ByteSpool, error) {
					return nil, errors.New("disk full")
				},
			},
		}
		for i := range MaxChangedFiles + 2 {
			out.RecordChangedFile(t.Context(), fmt.Sprintf("/ws/open-err-%d.go", i))
		}
		if !out.ChangedFiles.Incomplete {
			t.Fatal("expected ChangedFiles.Incomplete=true after spool open error")
		}
		if out.SourceContext == nil || !out.SourceContext.Truncated {
			t.Fatalf("expected SourceContext.Truncated=true, got %+v", out.SourceContext)
		}
		if err := out.WalkSpilledChangedFiles(func(string) error { return nil }); !errors.Is(err, ErrChangedFilesSpoolIncomplete) {
			t.Fatalf("WalkSpilledChangedFiles err = %v, want ErrChangedFilesSpoolIncomplete", err)
		}

		parent := &ToolInvocationOut{}
		parent.MergeChild(t.Context(), out, MergeStageOK)
		if !parent.ChangedFiles.Incomplete || parent.SourceContext == nil || !parent.SourceContext.Truncated {
			t.Fatalf("MergeChild did not propagate sticky incomplete state: %+v", parent)
		}
		taken := parent.TakeCommitted()
		if !taken.ChangedFiles.Incomplete || parent.ChangedFiles.Incomplete {
			t.Fatalf("TakeCommitted did not move ChangedFiles.Incomplete: taken=%v left=%v", taken.ChangedFiles.Incomplete, parent.ChangedFiles.Incomplete)
		}
	})

	t.Run("spool_write_error", func(t *testing.T) {
		closedSpool, err := scratch.NewByteSpool()
		if err != nil {
			t.Fatalf("NewByteSpool: %v", err)
		}
		_ = closedSpool.Close()

		out := &ToolInvocationOut{
			ChangedFiles: ChangedFilesState{
				spoolOpen: func() (*scratch.ByteSpool, error) {
					return closedSpool, nil
				},
			},
		}
		for i := range MaxChangedFiles + 1 {
			out.RecordChangedFile(t.Context(), fmt.Sprintf("/ws/write-err-%d.go", i))
		}
		if !out.ChangedFiles.Incomplete {
			t.Fatal("expected ChangedFiles.Incomplete=true after spool write error")
		}
	})

	t.Run("child_spool_read_error_and_deterministic_cleanup", func(t *testing.T) {
		child := &ToolInvocationOut{}
		for i := range MaxChangedFiles + 3 {
			child.RecordChangedFile(t.Context(), fmt.Sprintf("/ws/child-%d.go", i))
		}
		if child.ChangedFiles.spool == nil {
			t.Fatal("expected child spool to be created past MaxChangedFiles")
		}
		// Force child spool read failure by closing the underlying spool before MergeChild.
		_ = child.ChangedFiles.spool.Close()

		parent := &ToolInvocationOut{}
		defer func() { _ = parent.CloseChangedFilesSpool() }()
		parent.MergeChild(t.Context(), child, MergeStageFailed)

		if child.ChangedFiles.spool != nil {
			t.Fatal("MergeChild did not deterministically clear consumed child spool")
		}
		if !parent.ChangedFiles.Incomplete {
			t.Fatal("expected parent ChangedFiles.Incomplete=true after child spool read failure")
		}
		if parent.SourceContext == nil || !parent.SourceContext.Truncated {
			t.Fatalf("expected parent SourceContext.Truncated=true, got %+v", parent.SourceContext)
		}
	})

	t.Run("normal_child_spool_closed_on_merge_and_close", func(t *testing.T) {
		child := &ToolInvocationOut{}
		for i := range MaxChangedFiles + 2 {
			child.RecordChangedFile(t.Context(), fmt.Sprintf("/ws/norm-%d.go", i))
		}
		if child.ChangedFiles.spool == nil {
			t.Fatal("expected child spool to be non-nil")
		}
		parent := &ToolInvocationOut{}
		parent.MergeChild(t.Context(), child, MergeStageOK)
		if child.ChangedFiles.spool != nil {
			t.Fatal("consumed child spool was not closed and cleared in MergeChild")
		}
		if parent.ChangedFiles.spool == nil {
			t.Fatal("expected parent to spill overflow into its own spool")
		}
		if err := parent.CloseChangedFilesSpool(); err != nil {
			t.Fatalf("CloseChangedFilesSpool: %v", err)
		}
		if parent.ChangedFiles.spool != nil {
			t.Fatal("CloseChangedFilesSpool did not clear spool reference")
		}
	})

	t.Run("canceled_context_marks_incomplete_and_without_cancel_persists_merge", func(t *testing.T) {
		canceledCtx, cancel := context.WithCancel(t.Context())
		cancel()

		canceledOut := &ToolInvocationOut{}
		defer func() { _ = canceledOut.CloseChangedFilesSpool() }()
		for i := range MaxChangedFiles + 2 {
			canceledOut.RecordChangedFile(canceledCtx, fmt.Sprintf("/ws/cancel-%d.go", i))
		}
		if !canceledOut.ChangedFiles.Incomplete {
			t.Fatal("expected ChangedFiles.Incomplete=true when overflow spill sees canceled context")
		}
		if err := canceledOut.WalkSpilledChangedFiles(func(string) error { return nil }); !errors.Is(err, ErrChangedFilesSpoolIncomplete) {
			t.Fatalf("WalkSpilledChangedFiles err = %v, want ErrChangedFilesSpoolIncomplete", err)
		}

		// Committed child effects must survive caller cancellation when merged
		// with context.WithoutCancel(canceledCtx).
		child := &ToolInvocationOut{}
		for i := range MaxChangedFiles + 3 {
			child.RecordChangedFile(t.Context(), fmt.Sprintf("/ws/committed-%d.go", i))
		}
		parent := &ToolInvocationOut{}
		defer func() { _ = parent.CloseChangedFilesSpool() }()
		parent.MergeChild(context.WithoutCancel(canceledCtx), child, MergeStageOK)
		if parent.ChangedFiles.Incomplete {
			t.Fatal("MergeChild(WithoutCancel) unexpectedly marked parent incomplete")
		}
		if len(parent.ChangedFiles.Paths) != MaxChangedFiles || parent.ChangedFiles.Omitted != 3 {
			t.Fatalf("MergeChild(WithoutCancel) got paths=%d omitted=%d, want %d and 3", len(parent.ChangedFiles.Paths), parent.ChangedFiles.Omitted, MaxChangedFiles)
		}
		var spilled []string
		if err := parent.WalkSpilledChangedFiles(func(p string) error {
			spilled = append(spilled, p)
			return nil
		}); err != nil {
			t.Fatalf("WalkSpilledChangedFiles after WithoutCancel merge: %v", err)
		}
		if len(spilled) != 3 {
			t.Fatalf("spilled count = %d, want 3", len(spilled))
		}
	})
}
