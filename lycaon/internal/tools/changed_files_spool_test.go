package tools

import (
	"errors"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/scratch"
)

func TestChangedFilesSpoolOpenAndWriteErrorsAreStickyAndPropagate(t *testing.T) {
	t.Run("spool_open_error", func(t *testing.T) {
		out := &ToolInvocationOut{
			changedFilesSpoolOpen: func() (*scratch.ByteSpool, error) {
				return nil, errors.New("disk full")
			},
		}
		for i := range MaxChangedFiles + 2 {
			out.RecordChangedFile(fmt.Sprintf("/ws/open-err-%d.go", i))
		}
		if !out.ChangedFilesIncomplete {
			t.Fatal("expected ChangedFilesIncomplete=true after spool open error")
		}
		if out.SourceContext == nil || !out.SourceContext.Truncated {
			t.Fatalf("expected SourceContext.Truncated=true, got %+v", out.SourceContext)
		}
		if err := out.WalkSpilledChangedFiles(func(string) error { return nil }); !errors.Is(err, ErrChangedFilesSpoolIncomplete) {
			t.Fatalf("WalkSpilledChangedFiles err = %v, want ErrChangedFilesSpoolIncomplete", err)
		}

		parent := &ToolInvocationOut{}
		parent.MergeChild(out, MergeStageOK)
		if !parent.ChangedFilesIncomplete || parent.SourceContext == nil || !parent.SourceContext.Truncated {
			t.Fatalf("MergeChild did not propagate sticky incomplete state: %+v", parent)
		}
		taken := parent.TakeCommitted()
		if !taken.ChangedFilesIncomplete || parent.ChangedFilesIncomplete {
			t.Fatalf("TakeCommitted did not move ChangedFilesIncomplete: taken=%v left=%v", taken.ChangedFilesIncomplete, parent.ChangedFilesIncomplete)
		}
	})

	t.Run("spool_write_error", func(t *testing.T) {
		closedSpool, err := scratch.NewByteSpool()
		if err != nil {
			t.Fatalf("NewByteSpool: %v", err)
		}
		_ = closedSpool.Close()

		out := &ToolInvocationOut{
			changedFilesSpoolOpen: func() (*scratch.ByteSpool, error) {
				return closedSpool, nil
			},
		}
		for i := range MaxChangedFiles + 1 {
			out.RecordChangedFile(fmt.Sprintf("/ws/write-err-%d.go", i))
		}
		if !out.ChangedFilesIncomplete {
			t.Fatal("expected ChangedFilesIncomplete=true after spool write error")
		}
	})

	t.Run("child_spool_read_error_and_deterministic_cleanup", func(t *testing.T) {
		child := &ToolInvocationOut{}
		for i := range MaxChangedFiles + 3 {
			child.RecordChangedFile(fmt.Sprintf("/ws/child-%d.go", i))
		}
		if child.changedFilesSpool == nil {
			t.Fatal("expected child spool to be created past MaxChangedFiles")
		}
		// Force child spool read failure by closing the underlying spool before MergeChild.
		_ = child.changedFilesSpool.Close()

		parent := &ToolInvocationOut{}
		defer func() { _ = parent.CloseChangedFilesSpool() }()
		parent.MergeChild(child, MergeStageFailed)

		if child.changedFilesSpool != nil {
			t.Fatal("MergeChild did not deterministically clear consumed child spool")
		}
		if !parent.ChangedFilesIncomplete {
			t.Fatal("expected parent ChangedFilesIncomplete=true after child spool read failure")
		}
		if parent.SourceContext == nil || !parent.SourceContext.Truncated {
			t.Fatalf("expected parent SourceContext.Truncated=true, got %+v", parent.SourceContext)
		}
	})

	t.Run("normal_child_spool_closed_on_merge_and_close", func(t *testing.T) {
		child := &ToolInvocationOut{}
		for i := range MaxChangedFiles + 2 {
			child.RecordChangedFile(fmt.Sprintf("/ws/norm-%d.go", i))
		}
		if child.changedFilesSpool == nil {
			t.Fatal("expected child spool to be non-nil")
		}
		parent := &ToolInvocationOut{}
		parent.MergeChild(child, MergeStageOK)
		if child.changedFilesSpool != nil {
			t.Fatal("consumed child spool was not closed and cleared in MergeChild")
		}
		if parent.changedFilesSpool == nil {
			t.Fatal("expected parent to spill overflow into its own spool")
		}
		if err := parent.CloseChangedFilesSpool(); err != nil {
			t.Fatalf("CloseChangedFilesSpool: %v", err)
		}
		if parent.changedFilesSpool != nil {
			t.Fatal("CloseChangedFilesSpool did not clear spool reference")
		}
	})
}
