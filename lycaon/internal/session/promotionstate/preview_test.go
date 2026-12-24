package promotionstate

import (
	"context"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPreviewRetainsConflictsAndClearsCompletedJobs(t *testing.T) {
	s := New()
	rows := NormalizePromotePathStatusRows([]api.WorkerPromotePathStatus{{Path: "src/../a.go", Status: api.WorkerPromotePathOutcomeConflict}, {Path: "a.go"}, {Path: "../escape"}, {Path: "b.go"}})
	if len(rows) != 2 || rows[0].Path != "a.go" {
		t.Fatalf("normalized rows = %+v", rows)
	}
	s.RecordPromotePathStatus("session", "job", rows, true)
	unchanged := true
	want := overlayplan.PreviewSnapshot{ID: "p", Current: true, CleanPaths: []string{"b.go"}, ConflictPaths: []string{"a.go"}}
	s.RecordPreview("session", "job", want, func(context.Context) bool { return unchanged })
	got, ok := s.Preview(t.Context(), "session", "job")
	if !ok || !reflect.DeepEqual(got, want) {
		t.Fatalf("preview = %+v available=%v", got, ok)
	}
	got.CleanPaths[0] = "changed"
	unchanged = false
	if got, ok = s.Preview(t.Context(), "session", "job"); !ok || got.Current {
		t.Fatalf("a preview of changed files is current: %+v", got)
	}
	board := s.PromotePathBoardLines("session")
	if len(board) != 1 || board[0].WorkerID != "job" || len(board[0].Paths) != 2 {
		t.Fatalf("board = %+v", board)
	}
	board[0].Paths[0].Path = "changed"
	if got.CleanPaths[0] != "b.go" || s.PromotePathBoardLines("session")[0].Paths[0].Path != "a.go" {
		t.Fatal("caller mutated retained preview")
	}
	s.ClearPromotePathStatus("session", "job")
	if len(s.PromotePathBoardLines("session")) != 0 {
		t.Fatal("completed job retained on board")
	}
	if _, ok = s.Preview(t.Context(), "session", "job"); ok {
		t.Fatal("completed preview retained")
	}
	s.SetMergeReconcilePaths("session", []string{"./a.go", "a.go", "../escape"})
	if !s.Allowed("session", "a.go") || s.Allowed("session", "../escape") || s.Allowed("other", "a.go") {
		t.Fatal("reconcile allowance escaped session/path")
	}
	s.Forget("session")
	if s.Allowed("session", "a.go") {
		t.Fatal("forgotten session retained reconcile allowance")
	}
}
