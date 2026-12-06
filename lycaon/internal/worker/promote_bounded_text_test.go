package worker_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter/platform"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/internal/workspace"
	"github.com/lycaon/lycaon/pkg/api"
)

func promoteSyntheticFiles(t *testing.T, jobID string, count, fileBytes int) (api.WorkerMergeResult, int) {
	t.Helper()
	ctx := context.Background()
	primary := t.TempDir()
	const rootID = "root-id"
	manager := workspace.NewManager(t.TempDir(), platform.NewSelector(platform.Config{}), workspace.Filesystem{})
	roots := []projectroot.RootRef{{
		ID: rootID, Label: "project", Path: primary, IsPrimary: true,
	}}
	binding, _, err := manager.CreateWorkerBranch(ctx, roots, rootID, jobID)
	testutil.FailErr(t, "create worker branch", err)
	overlay := binding.Root
	scope := api.TaskScope{Mode: api.TaskScopeModeWrite, Paths: []string{"books/**"}}
	baseline := workspaceBaselinePath(t, overlay)

	testutil.FailErr(t, "mkdir overlay books", os.MkdirAll(filepath.Join(overlay, "books"), 0o755))
	body := []byte(strings.Repeat("x", fileBytes))
	for i := range count {
		p := filepath.Join(overlay, "books", fmt.Sprintf("book-%02d.txt", i+1))
		testutil.FailErr(t, "write overlay book", os.WriteFile(p, body, 0o644))
	}

	task := &api.WorkerTask{
		ID:                    jobID,
		ParentSessionID:       "parent-1",
		ProjectID:             testdbseed.DefaultProjectID,
		WorkspacePath:         primary,
		WorkspaceRoot:         overlay,
		WorkspaceRootID:       rootID,
		WorkspaceBaselinePath: baseline,
		MergeStatus:           api.WorkerMergeStatusPending,
		AgentType:             "implementer",
		Scope:                 &scope,
		Status:                api.WorkerStatusComplete,
	}
	ledger := &promoteLedgerStub{}
	svc := &worker.MergeService{
		Queue:         &mergeQueueStub{task: task},
		Branches:      &mergeQueueStub{task: task},
		Store:         &mergeStoreStub{},
		Reject:        mergeRejectFmt(t),
		SourceLedger:  ledger,
		SourceHistory: ledger,
		HostDataDir:   t.TempDir(),
	}

	out, err := svc.PromoteOverlay(ctx, "parent-1", jobID, api.PromoteOverlayInput{
		ToolCallID: "call-promote",
		UserTurn:   1,
	})
	testutil.FailErr(t, "PromoteOverlay", err)

	msg := api.Message{
		ID:   "msg-promote",
		Role: api.MessageRoleTool,
		ToolResult: &api.ToolResult{
			Tool:             "promote_overlay",
			ToolCallID:       "call-promote",
			Content:          "promoted",
			OverlayPromotion: out.OverlayPromotion,
		},
	}
	raw, err := json.Marshal(msg)
	testutil.FailErr(t, "marshal stored tool result row", err)
	return out, len(raw)
}

// Landing seven large files (each past MaxFileEditBytes) retains no file text,
// counts files_omitted == 7, keeps the stored row serialized size small and
// completely independent of the promoted byte volume, and projects "7 files
// changed" on the action card.
func TestPromoteOverlayLargeFilesRowSizeIndependentOfPromotedBytes(t *testing.T) {
	const fileCount = 7
	// Both sizes exceed MaxFileEditBytes while remaining under MaxRevisionContentBytes.
	sizeNearBound := api.MaxFileEditBytes + api.MaxFileEditBytes/2 // 768 KiB (~750 KB)
	sizeTriple := api.MaxFileEditBytes * 3                         // 1.5 MiB

	outNear, rowBytesNear := promoteSyntheticFiles(t, "job-books-near", fileCount, sizeNearBound)
	outTriple, rowBytesTriple := promoteSyntheticFiles(t, "job-books-triple", fileCount, sizeTriple)

	for name, out := range map[string]api.WorkerMergeResult{"near": outNear, "triple": outTriple} {
		if out.OverlayPromotion == nil {
			t.Fatalf("%s: OverlayPromotion is nil, want FilesOmitted=%d", name, fileCount)
		}
		if len(out.OverlayPromotion.Files) != 0 {
			t.Fatalf("%s: retained %d files, want 0", name, len(out.OverlayPromotion.Files))
		}
		if out.OverlayPromotion.FilesOmitted != fileCount {
			t.Fatalf("%s: FilesOmitted = %d, want %d", name, out.OverlayPromotion.FilesOmitted, fileCount)
		}
	}
	if rowBytesNear != rowBytesTriple {
		t.Fatalf("stored row bytes depend on promoted bytes: near=%d triple=%d", rowBytesNear, rowBytesTriple)
	}
	if rowBytesNear >= 16<<10 {
		t.Fatalf("stored row bytes = %d, want < %d", rowBytesNear, 16<<10)
	}
	t.Logf("seven large files promotion: files_omitted=%d held=%d row_bytes_near=%d row_bytes_triple=%d",
		outNear.OverlayPromotion.FilesOmitted, len(outNear.OverlayPromotion.Files), rowBytesNear, rowBytesTriple)

	// Transcript projection folds files_omitted into FileEditsOmitted and ActionFactChanged.
	projected := messageview.TranscriptMessage(api.Message{
		ID:   "msg-promote",
		Role: api.MessageRoleTool,
		ToolResult: &api.ToolResult{
			Tool:             "promote_overlay",
			ToolCallID:       "call-promote",
			Content:          "promoted",
			OverlayPromotion: outNear.OverlayPromotion,
		},
	})
	if projected.ToolResult.FileEditsOmitted != fileCount {
		t.Fatalf("projected FileEditsOmitted = %d, want %d", projected.ToolResult.FileEditsOmitted, fileCount)
	}
	var changed *api.ActionFact
	if projected.ToolResult.Action != nil {
		for i := range projected.ToolResult.Action.Facts {
			if projected.ToolResult.Action.Facts[i].Kind == api.ActionFactChanged {
				changed = &projected.ToolResult.Action.Facts[i]
				break
			}
		}
	}
	if changed == nil || changed.Files != fileCount {
		t.Fatalf("projected action changed fact = %+v, want Files=%d", changed, fileCount)
	}
}

// Landing eight small files (4 KiB each) keeps all eight diffs inline with zero omitted.
func TestPromoteOverlaySmallFilesRetainedInline(t *testing.T) {
	const fileCount = 8
	const smallSize = 4 << 10

	out, _ := promoteSyntheticFiles(t, "job-small-files", fileCount, smallSize)
	if out.OverlayPromotion == nil {
		t.Fatal("OverlayPromotion is nil")
	}
	if len(out.OverlayPromotion.Files) != fileCount || out.OverlayPromotion.FilesOmitted != 0 {
		t.Fatalf("held=%d omitted=%d, want %d and 0", len(out.OverlayPromotion.Files), out.OverlayPromotion.FilesOmitted, fileCount)
	}
}
