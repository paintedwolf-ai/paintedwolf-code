package tools_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/fileedit"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// A child's edits join the parent's by the rules of one result: one edit per
// file, with the count of edits past the bound carried along.
func TestMergeChildComposesFileEdits(t *testing.T) {
	text := func(value string) *string { return &value }
	parent := &tools.ToolInvocationOut{}
	parent.RecordFileEdit(api.FileEditSnapshot{RootID: "r1", Path: "a.go", Before: text("2"), After: "3"})
	child := &tools.ToolInvocationOut{Log: fileedit.Log{FileEditsOmitted: 2}}
	child.RecordFileEdit(api.FileEditSnapshot{RootID: "r1", Path: "a.go", Before: text("1"), After: "2"})
	for i := range api.MaxFileEdits {
		child.RecordFileEdit(api.FileEditSnapshot{RootID: "r1", Path: fmt.Sprintf("%d.go", i), After: "x"})
	}
	parent.MergeChild(t.Context(), child, tools.MergeStageOK)
	first := parent.FileEdits[0]
	if len(parent.FileEdits) != api.MaxFileEdits || first.Before == nil || *first.Before != "1" || first.After != "3" {
		t.Fatalf("merged %d edits, the first %+v; want the bound and one composed edit", len(parent.FileEdits), first)
	}
	// The child reached the bound one file early and omitted that file.
	if parent.FileEditsOmitted != 2+1 {
		t.Fatalf("omitted %d, want 3", parent.FileEditsOmitted)
	}
}

func TestRecordFileEditCountsOmittedFileOnceAcrossCoalescingAndFollowUps(t *testing.T) {
	text := func(value string) *string { return &value }
	halfBefore := strings.Repeat("a", api.MaxFileEditBytes/2)
	halfAfter := strings.Repeat("b", api.MaxFileEditBytes-len(halfBefore))
	overAfter := strings.Repeat("c", api.MaxFileEditBytes-len(halfBefore)+1)

	out := &tools.ToolInvocationOut{}
	out.RecordFileEdit(api.FileEditSnapshot{RootID: "r1", Path: "big.txt", Before: text(halfBefore), After: halfAfter})
	if len(out.FileEdits) != 1 || out.FileEditsOmitted != 0 {
		t.Fatalf("after first edit: held=%d omitted=%d, want 1 and 0", len(out.FileEdits), out.FileEditsOmitted)
	}
	// Coalescing edit pushes past MaxFileEditBytes by 1 byte -> evicted, omitted once.
	out.RecordFileEdit(api.FileEditSnapshot{RootID: "r1", Path: "big.txt", Before: text(halfAfter), After: overAfter})
	if len(out.FileEdits) != 0 || out.FileEditsOmitted != 1 {
		t.Fatalf("after overflow edit: held=%d omitted=%d, want 0 and 1", len(out.FileEdits), out.FileEditsOmitted)
	}
	// Subsequent small edit to the same file stays omitted without re-adding or double-counting.
	out.RecordFileEdit(api.FileEditSnapshot{RootID: "r1", Path: "big.txt", Before: text(overAfter), After: "small"})
	if len(out.FileEdits) != 0 || out.FileEditsOmitted != 1 {
		t.Fatalf("after follow-up edit: held=%d omitted=%d, want 0 and 1", len(out.FileEdits), out.FileEditsOmitted)
	}
	// Merging a child that also omitted the same file does not double-count.
	child := &tools.ToolInvocationOut{}
	child.RecordFileEdit(api.FileEditSnapshot{RootID: "r1", Path: "big.txt", Before: text("small"), After: overAfter})
	out.MergeChild(t.Context(), child, tools.MergeStageOK)
	if len(out.FileEdits) != 0 || out.FileEditsOmitted != 1 {
		t.Fatalf("after merging child with same omitted file: held=%d omitted=%d, want 0 and 1", len(out.FileEdits), out.FileEditsOmitted)
	}
	// Reverting back to original text clears the omission count.
	out.RecordFileEdit(api.FileEditSnapshot{RootID: "r1", Path: "big.txt", Before: text(overAfter), After: halfBefore})
	if len(out.FileEdits) != 0 || out.FileEditsOmitted != 0 {
		t.Fatalf("after reverting to original: held=%d omitted=%d, want 0 and 0", len(out.FileEdits), out.FileEditsOmitted)
	}
}
