package portablepython_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
)

// TestOwnerPinningRejectsDiskToEditorSwitchAndReplacementDocument verifies:
//  1. An earlier disk OperationPending is never retried through an editor that
//     happens to be open on reopen.
//  2. An earlier editor OperationPending pinned to DocumentID "doc-old" fails
//     closed if a replacement document ("doc-new") is open on reopen.
//  3. Replaying an existing OperationID with mismatched operation, target, or
//     normalized inputs is rejected with OperationMismatchError.
func TestOwnerPinningRejectsDiskToEditorSwitchAndReplacementDocument(t *testing.T) {
	t.Run("disk_pending_with_editor_open_now", func(t *testing.T) {
		receiptDir := t.TempDir()
		workDir := t.TempDir()
		door := newCountingDiskDoor(workDir)
		roots := []pythondocuments.HostRootConfig{{ID: "default", Dir: workDir}}
		specs := []pythondocuments.RootSpec{{ID: "default", Label: "workspace", Default: true}}
		execID := "disk-pending-editor-later"

		store1 := pythondocuments.NewHostDocumentStore(roots, nil, door)
		store1.AfterEffectBeforeSave = func(string) error {
			return errors.New("crash after disk write before op save")
		}
		svc1 := newDurablePortablePythonService(t, receiptDir)
		req := portablepython.ToolRequest{
			ExecutionID: execID,
			CallID:      execID,
			SessionID:   "sess-owner-1",
			Actor:       "coordinator",
			View:        "primary",
			Surface:     "agent",
			Store:       store1,
			RootSpecs:   specs,
			Settlement:  portablepython.SettlementOptions{ProjectID: "proj-owner"},
			RawArgs:     map[string]any{"code": `open("/workspace/a.txt", "w").write("from-disk")`},
		}
		resp1, err := svc1.ExecuteTool(t.Context(), req)
		testutil.FailErr(t, "initial disk run", err)
		if resp1.Databases == nil || !resp1.Databases.OverlayPending {
			t.Fatalf("expected overlay_pending, got %+v", resp1.Databases)
		}

		// Now an editor opens on a.txt before recovery: pinned disk op must NOT switch to editor!
		editor := newIdempotentEditorBridge("a.txt", "from-disk")
		req.Store = pythondocuments.NewHostDocumentStore(roots, editor, door)
		svc2 := newDurablePortablePythonService(t, receiptDir)
		_, err = svc2.ExecuteTool(t.Context(), req)
		var unresolvedErr *pythondocuments.OperationOutcomeUnresolvedError
		if !errors.As(err, &unresolvedErr) {
			t.Fatalf("expected OperationOutcomeUnresolvedError when disk pending op sees newly opened editor, got %v", err)
		}
		if editor.writeCount("a.txt") != 0 {
			t.Fatalf("disk pending op must not invoke editor: editor writes=%d", editor.writeCount("a.txt"))
		}
	})

	t.Run("editor_pending_with_replacement_document", func(t *testing.T) {
		receiptDir := t.TempDir()
		workDir := t.TempDir()
		testutil.FailErr(t, "seed a.txt", os.WriteFile(filepath.Join(workDir, "a.txt"), []byte("seed"), 0o600))
		editor1 := newIdempotentEditorBridge("a.txt", "seed")
		door := newCountingDiskDoor(workDir)
		roots := []pythondocuments.HostRootConfig{{ID: "default", Dir: workDir}}
		specs := []pythondocuments.RootSpec{{ID: "default", Label: "workspace", Default: true}}
		execID := "editor-replacement-doc"

		store1 := pythondocuments.NewHostDocumentStore(roots, editor1, door)
		store1.AfterEffectBeforeSave = func(string) error {
			return errors.New("crash after editor write before op save")
		}
		svc1 := newDurablePortablePythonService(t, receiptDir)
		req := portablepython.ToolRequest{
			ExecutionID: execID,
			CallID:      execID,
			SessionID:   "sess-owner-2",
			Actor:       "coordinator",
			View:        "primary",
			Surface:     "agent",
			Store:       store1,
			RootSpecs:   specs,
			Settlement:  portablepython.SettlementOptions{ProjectID: "proj-owner"},
			RawArgs:     map[string]any{"code": `open("/workspace/a.txt", "w").write("v2")`},
		}
		resp1, err := svc1.ExecuteTool(t.Context(), req)
		testutil.FailErr(t, "initial editor run", err)
		if resp1.Databases == nil || !resp1.Databases.OverlayPending {
			t.Fatalf("expected overlay_pending, got %+v", resp1.Databases)
		}

		// Replacement document at the same path has a different DocumentID!
		editor2 := newIdempotentEditorBridge("a.txt", "seed")
		d := editor2.drafts["a.txt"]
		d.DocumentID = "doc-replacement"
		editor2.drafts["a.txt"] = d
		req.Store = pythondocuments.NewHostDocumentStore(roots, editor2, door)
		svc2 := newDurablePortablePythonService(t, receiptDir)
		_, err = svc2.ExecuteTool(t.Context(), req)
		var unresolvedErr *pythondocuments.OperationOutcomeUnresolvedError
		if !errors.As(err, &unresolvedErr) {
			t.Fatalf("expected OperationOutcomeUnresolvedError for replacement document, got %v", err)
		}
		if editor2.writeCount("a.txt") != 0 {
			t.Fatalf("replacement document must not receive replay edit: writes=%d", editor2.writeCount("a.txt"))
		}
	})

	t.Run("mismatched_replay_rejected", func(t *testing.T) {
		receiptDir := t.TempDir()
		workDir := t.TempDir()
		roots := []pythondocuments.HostRootConfig{{ID: "default", Dir: workDir}}
		door := native.NewPythonMutationDoor(tools.ToolContext{}, roots)
		store := pythondocuments.NewHostDocumentStore(roots, nil, door)
		ledger, err := portablepython.NewSettlementReceiptStore(receiptDir)
		testutil.FailErr(t, "new ledger", err)
		store.SetOperationLedger(ledger)

		target := pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "a.txt"}
		opID := pythondocuments.OperationIdentity("exec-mismatch", "write", target, nil)
		_, err = store.PublishWrite(t.Context(), pythondocuments.PublishWriteRequest{
			OperationID:  opID,
			Target:       target,
			BaseRevision: pythondocuments.DocumentRevision{RootID: "default", Absent: true},
			Bytes:        []byte("original"),
			Create:       true,
		})
		testutil.FailErr(t, "initial commit", err)

		// Replaying the same OperationID with different bytes must be rejected!
		_, err = store.PublishWrite(t.Context(), pythondocuments.PublishWriteRequest{
			OperationID:  opID,
			Target:       target,
			BaseRevision: pythondocuments.DocumentRevision{RootID: "default", Absent: true},
			Bytes:        []byte("tampered"),
			Create:       true,
		})
		var mismatchErr *pythondocuments.OperationMismatchError
		if !errors.As(err, &mismatchErr) {
			t.Fatalf("expected OperationMismatchError on tampered replay, got %v", err)
		}
	})
}

// TestCompoundMoveStepDistinctFromLiteralMoveWriteFilename verifies that a
// modified move to "x" (using typed StepOperationID "move_write") never
// collides with an independent write to a legal filename literally named
// "x:move_write" in the same invocation.
func TestCompoundMoveStepDistinctFromLiteralMoveWriteFilename(t *testing.T) {
	receiptDir := t.TempDir()
	workDir := t.TempDir()
	testutil.FailErr(t, "seed src.txt", os.WriteFile(filepath.Join(workDir, "src.txt"), []byte("seed"), 0o600))
	roots := []pythondocuments.HostRootConfig{{ID: "default", Dir: workDir}}
	door := native.NewPythonMutationDoor(tools.ToolContext{}, roots)

	svc := newDurablePortablePythonService(t, receiptDir)
	execID := "compound-step-vs-literal-filename"
	resp, err := svc.ExecuteTool(t.Context(), portablepython.ToolRequest{
		ExecutionID:  execID,
		CallID:       execID,
		SessionID:    "sess-literal",
		Actor:        "coordinator",
		View:         "primary",
		Surface:      "agent",
		Roots:        roots,
		MutationDoor: door,
		Settlement:   portablepython.SettlementOptions{ProjectID: "proj-literal"},
		RawArgs: map[string]any{"code": `
import os
open("/workspace/src.txt", "w").write("moved-body")
os.rename("/workspace/src.txt", "/workspace/x")
open("/workspace/x:move_write", "w").write("literal-body")
`},
	})
	testutil.FailErr(t, "execute", err)
	if !resp.CleanCompletion || resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabasePublished {
		t.Fatalf("expected published, got clean=%t db=%+v", resp.CleanCompletion, resp.Databases)
	}
	gotX, err := os.ReadFile(filepath.Join(workDir, "x"))
	testutil.FailErr(t, "read x", err)
	gotLiteral, err := os.ReadFile(filepath.Join(workDir, "x:move_write"))
	testutil.FailErr(t, "read x:move_write", err)
	if string(gotX) != "moved-body" || string(gotLiteral) != "literal-body" {
		t.Fatalf("got x=%q x:move_write=%q", string(gotX), string(gotLiteral))
	}
}

// TestPreEffectFailuresAndChangedDstOnPartialMove verifies:
//  1. A pre-effect RevisionConflictError in PythonMutationDoor records
//     OperationRejected and returns typed RevisionConflictError on replay.
//  2. A pre-effect context cancellation records OperationNotApplied and allows
//     a subsequent fresh-service retry to succeed.
//  3. A modified move whose destination is externally edited after :move_write
//     and before :move_delete recovers cleanly without overwriting the
//     external destination edit.
func TestPreEffectFailuresAndChangedDstOnPartialMove(t *testing.T) {
	t.Run("pre_effect_conflict_preserves_typed_conflict", func(t *testing.T) {
		receiptDir := t.TempDir()
		workDir := t.TempDir()
		testutil.FailErr(t, "seed a.txt", os.WriteFile(filepath.Join(workDir, "a.txt"), []byte("external"), 0o600))
		roots := []pythondocuments.HostRootConfig{{ID: "default", Dir: workDir}}
		door := native.NewPythonMutationDoor(tools.ToolContext{}, roots)
		ledger, err := portablepython.NewSettlementReceiptStore(receiptDir)
		testutil.FailErr(t, "new ledger", err)
		door.SetOperationLedger(ledger)

		target := pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "a.txt"}
		req := pythondocuments.PublishWriteRequest{
			OperationID:  pythondocuments.OperationIdentity("exec-pre-conflict", "write", target, nil),
			Target:       target,
			BaseRevision: pythondocuments.DocumentRevision{RootID: "default", Absent: true},
			Bytes:        []byte("agent"),
			Create:       true,
		}
		_, err1 := door.ApplyFile(t.Context(), req)
		var c1 *pythondocuments.RevisionConflictError
		if !errors.As(err1, &c1) {
			t.Fatalf("expected initial RevisionConflictError, got %v", err1)
		}
		// Fresh door + reopened ledger must still return typed RevisionConflictError, NOT OperationOutcomeUnresolvedError!
		reopened, err := portablepython.NewSettlementReceiptStore(receiptDir)
		testutil.FailErr(t, "reopen ledger", err)
		door2 := native.NewPythonMutationDoor(tools.ToolContext{}, roots)
		door2.SetOperationLedger(reopened)
		_, err2 := door2.ApplyFile(t.Context(), req)
		var c2 *pythondocuments.RevisionConflictError
		if !errors.As(err2, &c2) {
			t.Fatalf("expected typed RevisionConflictError on replay, got %v", err2)
		}
	})

	t.Run("pre_effect_cancel_preserves_retry", func(t *testing.T) {
		receiptDir := t.TempDir()
		workDir := t.TempDir()
		roots := []pythondocuments.HostRootConfig{{ID: "default", Dir: workDir}}
		door1 := native.NewPythonMutationDoor(tools.ToolContext{}, roots)
		ledger1, err := portablepython.NewSettlementReceiptStore(receiptDir)
		testutil.FailErr(t, "new ledger", err)
		door1.SetOperationLedger(ledger1)

		target := pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "retry.txt"}
		req := pythondocuments.PublishWriteRequest{
			OperationID:  pythondocuments.OperationIdentity("exec-pre-cancel", "write", target, nil),
			Target:       target,
			BaseRevision: pythondocuments.DocumentRevision{RootID: "default", Absent: true},
			Bytes:        []byte("ok-after-retry"),
			Create:       true,
		}
		canceledCtx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := door1.ApplyFile(canceledCtx, req); err == nil {
			t.Fatal("expected error on canceled pre-effect write")
		}

		// Fresh door + reopened ledger retries cleanly!
		ledger2, err := portablepython.NewSettlementReceiptStore(receiptDir)
		testutil.FailErr(t, "reopen ledger", err)
		door2 := native.NewPythonMutationDoor(tools.ToolContext{}, roots)
		door2.SetOperationLedger(ledger2)
		res, err := door2.ApplyFile(t.Context(), req)
		testutil.FailErr(t, "retry after pre-effect cancel", err)
		if res.BytesWritten != int64(len("ok-after-retry")) {
			t.Fatalf("unexpected retry result: %+v", res)
		}
	})

	t.Run("partial_move_with_changed_destination_before_source_removal", func(t *testing.T) {
		receiptDir := t.TempDir()
		workDir := t.TempDir()
		testutil.FailErr(t, "seed src.txt", os.WriteFile(filepath.Join(workDir, "src.txt"), []byte("before"), 0o600))
		roots := []pythondocuments.HostRootConfig{{ID: "default", Dir: workDir}}
		execID := "partial-move-changed-dst"

		door1 := native.NewPythonMutationDoor(tools.ToolContext{}, roots)
		door1.BeforeRemoveSource = func() {
			// External writer edits dst.txt AFTER :move_write committed and BEFORE :move_delete!
			_ = os.WriteFile(filepath.Join(workDir, "dst.txt"), []byte("external-dst-edit"), 0o600)
		}
		door1.BeforeRemoveSourceErr = func() error {
			return errors.New("interrupted before source removal")
		}

		svc1 := newDurablePortablePythonService(t, receiptDir)
		req := portablepython.ToolRequest{
			ExecutionID:  execID,
			CallID:       execID,
			SessionID:    "sess-mv-dst",
			Actor:        "coordinator",
			View:         "primary",
			Surface:      "agent",
			Roots:        roots,
			MutationDoor: door1,
			Settlement:   portablepython.SettlementOptions{ProjectID: "proj-mv-dst"},
			RawArgs: map[string]any{"code": `
import os
open("/workspace/src.txt", "w").write("agent-move")
os.rename("/workspace/src.txt", "/workspace/dst.txt")
`},
		}
		resp1, err := svc1.ExecuteTool(t.Context(), req)
		testutil.FailErr(t, "initial partial move", err)
		if resp1.Databases == nil || !resp1.Databases.OverlayPending {
			t.Fatalf("expected overlay_pending, got %+v", resp1.Databases)
		}

		// Fresh Service recovers :move_write without overwriting "external-dst-edit" and removes src.txt!
		req.MutationDoor = native.NewPythonMutationDoor(tools.ToolContext{}, roots)
		svc2 := newDurablePortablePythonService(t, receiptDir)
		resp2, err := svc2.ExecuteTool(t.Context(), req)
		testutil.FailErr(t, "fresh-service recovery", err)
		if !resp2.CleanCompletion || resp2.Databases == nil || resp2.Databases.Outcome != portablepython.DatabasePublished {
			t.Fatalf("expected published recovery, got clean=%t db=%+v", resp2.CleanCompletion, resp2.Databases)
		}
		gotDst, err := os.ReadFile(filepath.Join(workDir, "dst.txt"))
		testutil.FailErr(t, "read dst.txt", err)
		if string(gotDst) != "external-dst-edit" {
			t.Fatalf("recovery overwrote external destination edit: got %q, want external-dst-edit", string(gotDst))
		}
		if _, err := os.Stat(filepath.Join(workDir, "src.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected src.txt removed on recovery, got %v", err)
		}
	})
}
