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

// A pending file change is retried only through the disk or the editor document
// it started with, and only with the same inputs.
func TestOwnerPinningRejectsDiskToEditorSwitchAndReplacementDocument(t *testing.T) {
	t.Run("disk_pending_with_editor_open_now", func(t *testing.T) {
		receiptDir := t.TempDir()
		workDir := t.TempDir()
		door := newCountingDiskDoor(workDir)
		roots := []pythondocuments.HostRootConfig{{ID: "default", Dir: workDir}}
		specs := []pythondocuments.RootSpec{{ID: "default", Label: "workspace", GuestPath: "/workspace", Default: true}}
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
		specs := []pythondocuments.RootSpec{{ID: "default", Label: "workspace", GuestPath: "/workspace", Default: true}}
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
open("src.txt", "w").write("moved-body")
os.rename("src.txt", "x")
open("x:move_write", "w").write("literal-body")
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

// A failure before any effect can be tried again or is reported as a conflict.
// A move stopped half way never overwrites a later edit of its destination.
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
}

// interruptedMoveDoor stops a modified move after its destination is written
// and before its source is removed, where the door records the removal.
type interruptedMoveDoor struct {
	*native.PythonMutationDoor
	beforeRemoval func()
}

func (d interruptedMoveDoor) SetOperationLedger(ledger pythondocuments.OperationLedger) {
	d.PythonMutationDoor.SetOperationLedger(interruptedMoveLedger{OperationLedger: ledger, beforeRemoval: d.beforeRemoval})
}

type interruptedMoveLedger struct {
	pythondocuments.OperationLedger
	beforeRemoval func()
}

func (l interruptedMoveLedger) SaveOperation(rec pythondocuments.OperationRecord) error {
	if rec.Operation == pythonruntime.WorkspaceDelete && rec.Status == pythondocuments.OperationPending {
		if l.beforeRemoval != nil {
			l.beforeRemoval()
		}
		return errors.New("interrupted before source removal")
	}
	return l.OperationLedger.SaveOperation(rec)
}

func runPartialMoveFixture(t *testing.T, execID string, tamperDst func(workDir string)) (*portablepython.ToolResponse, *portablepython.ToolResponse, string) {
	t.Helper()
	receiptDir := t.TempDir()
	workDir := t.TempDir()
	testutil.FailErr(t, "seed src.txt", os.WriteFile(filepath.Join(workDir, "src.txt"), []byte("before"), 0o600))
	roots := []pythondocuments.HostRootConfig{{ID: "default", Dir: workDir}}

	door1 := native.NewPythonMutationDoor(tools.ToolContext{}, roots)

	svc1 := newDurablePortablePythonService(t, receiptDir)
	req := portablepython.ToolRequest{
		ExecutionID: execID,
		CallID:      execID,
		SessionID:   "sess-mv-dst",
		Actor:       "coordinator",
		View:        "primary",
		Surface:     "agent",
		Roots:       roots,
		MutationDoor: interruptedMoveDoor{PythonMutationDoor: door1, beforeRemoval: func() {
			if tamperDst != nil {
				tamperDst(workDir)
			}
		}},
		Settlement: portablepython.SettlementOptions{ProjectID: "proj-mv-dst"},
		RawArgs: map[string]any{"code": `
import os
open("src.txt", "w").write("agent-move")
os.rename("src.txt", "dst.txt")
`},
	}
	resp1, err := svc1.ExecuteTool(t.Context(), req)
	testutil.FailErr(t, "initial partial move", err)
	if resp1.Databases == nil || !resp1.Databases.OverlayPending {
		t.Fatalf("expected overlay_pending, got %+v", resp1.Databases)
	}

	req.MutationDoor = native.NewPythonMutationDoor(tools.ToolContext{}, roots)
	svc2 := newDurablePortablePythonService(t, receiptDir)
	resp2, err := svc2.ExecuteTool(t.Context(), req)
	testutil.FailErr(t, "fresh-service recovery", err)

	req.MutationDoor = native.NewPythonMutationDoor(tools.ToolContext{}, roots)
	svc3 := newDurablePortablePythonService(t, receiptDir)
	resp3, err := svc3.ExecuteTool(t.Context(), req)
	testutil.FailErr(t, "second fresh-service replay", err)
	return resp2, resp3, workDir
}

// TestPartialMoveDestinationVerificationAndIdempotence verifies that a pending
// source removal checks the committed destination before deleting src.txt
// (preserving src.txt and external state on changed or missing destination),
// completes cleanly on an unchanged destination, and keeps completed moves
// idempotent across subsequent external edits.
func TestPartialMoveDestinationVerificationAndIdempotence(t *testing.T) {
	t.Run("changed_destination_preserves_source_and_reports_partial", func(t *testing.T) {
		resp2, resp3, workDir := runPartialMoveFixture(t, "partial-move-changed-dst", func(w string) {
			_ = os.WriteFile(filepath.Join(w, "dst.txt"), []byte("external-dst-edit"), 0o600)
		})
		for label, resp := range map[string]*portablepython.ToolResponse{"recovery": resp2, "restart_replay": resp3} {
			if resp.CleanCompletion || resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabasePartialSettlement {
				t.Fatalf("%s: expected partial settlement, got clean=%t db=%+v", label, resp.CleanCompletion, resp.Databases)
			}
			if resp.Databases.Reason != "file_conflict" || resp.Databases.RestoreAvailable {
				t.Fatalf("%s: expected file_conflict without a database restore, got %+v", label, resp.Databases)
			}
			if resp.Settlement == nil || len(resp.Settlement.Published) != 1 || len(resp.Settlement.Conflicts) != 1 {
				t.Fatalf("%s: expected original committed receipt + typed conflict, got %+v", label, resp.Settlement)
			}
		}
		gotSrc, err := os.ReadFile(filepath.Join(workDir, "src.txt"))
		testutil.FailErr(t, "read preserved src.txt", err)
		if string(gotSrc) != "before" {
			t.Fatalf("src.txt altered: got %q, want before", string(gotSrc))
		}
		gotDst, err := os.ReadFile(filepath.Join(workDir, "dst.txt"))
		testutil.FailErr(t, "read preserved dst.txt", err)
		if string(gotDst) != "external-dst-edit" {
			t.Fatalf("dst.txt overwritten: got %q, want external-dst-edit", string(gotDst))
		}
	})

	t.Run("missing_destination_preserves_source_and_reports_partial", func(t *testing.T) {
		resp2, resp3, workDir := runPartialMoveFixture(t, "partial-move-missing-dst", func(w string) {
			_ = os.Remove(filepath.Join(w, "dst.txt"))
		})
		for label, resp := range map[string]*portablepython.ToolResponse{"recovery": resp2, "restart_replay": resp3} {
			if resp.CleanCompletion || resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabasePartialSettlement {
				t.Fatalf("%s: expected partial settlement, got clean=%t db=%+v", label, resp.CleanCompletion, resp.Databases)
			}
			if resp.Databases.RestoreAvailable || resp.Settlement == nil || len(resp.Settlement.Published) != 1 || len(resp.Settlement.Conflicts) != 1 {
				t.Fatalf("%s: expected the original receipt and conflict without a database restore, got db=%+v settlement=%+v", label, resp.Databases, resp.Settlement)
			}
			if resp.Settlement.Conflicts[0].ActualRevision != "absent" {
				t.Fatalf("%s: expected absent actual revision, got %+v", label, resp.Settlement.Conflicts[0])
			}
		}
		gotSrc, err := os.ReadFile(filepath.Join(workDir, "src.txt"))
		testutil.FailErr(t, "read preserved src.txt", err)
		if string(gotSrc) != "before" {
			t.Fatalf("src.txt altered: got %q, want before", string(gotSrc))
		}
		if _, err := os.Stat(filepath.Join(workDir, "dst.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected dst.txt to remain absent, got %v", err)
		}
	})

	t.Run("unchanged_destination_completes_move_on_restart", func(t *testing.T) {
		resp2, resp3, workDir := runPartialMoveFixture(t, "partial-move-unchanged-dst", nil)
		for label, resp := range map[string]*portablepython.ToolResponse{"recovery": resp2, "restart_replay": resp3} {
			if !resp.CleanCompletion || resp.Databases == nil || resp.Databases.Outcome != portablepython.DatabasePublished {
				t.Fatalf("%s: expected published move, got clean=%t db=%+v", label, resp.CleanCompletion, resp.Databases)
			}
		}
		gotDst, err := os.ReadFile(filepath.Join(workDir, "dst.txt"))
		testutil.FailErr(t, "read dst.txt", err)
		if string(gotDst) != "agent-move" {
			t.Fatalf("dst.txt = %q, want agent-move", string(gotDst))
		}
		if _, err := os.Stat(filepath.Join(workDir, "src.txt")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected src.txt removed, got %v", err)
		}
	})

	t.Run("completed_move_idempotent_after_subsequent_external_edit", func(t *testing.T) {
		receiptDir := t.TempDir()
		workDir := t.TempDir()
		testutil.FailErr(t, "seed src.txt", os.WriteFile(filepath.Join(workDir, "src.txt"), []byte("before"), 0o600))
		roots := []pythondocuments.HostRootConfig{{ID: "default", Dir: workDir}}
		execID := "completed-move-idempotent"

		svc1 := newDurablePortablePythonService(t, receiptDir)
		req := portablepython.ToolRequest{
			ExecutionID:  execID,
			CallID:       execID,
			SessionID:    "sess-mv-idem",
			Actor:        "coordinator",
			View:         "primary",
			Surface:      "agent",
			Roots:        roots,
			MutationDoor: native.NewPythonMutationDoor(tools.ToolContext{}, roots),
			Settlement:   portablepython.SettlementOptions{ProjectID: "proj-mv-idem"},
			RawArgs: map[string]any{"code": `
import os
open("src.txt", "w").write("agent-move")
os.rename("src.txt", "dst.txt")
`},
		}
		resp1, err := svc1.ExecuteTool(t.Context(), req)
		testutil.FailErr(t, "initial move", err)
		if !resp1.CleanCompletion || resp1.Databases == nil || resp1.Databases.Outcome != portablepython.DatabasePublished {
			t.Fatalf("expected published move, got clean=%t db=%+v", resp1.CleanCompletion, resp1.Databases)
		}
		testutil.FailErr(t, "external edit dst.txt", os.WriteFile(filepath.Join(workDir, "dst.txt"), []byte("later-external-edit"), 0o600))

		req.MutationDoor = native.NewPythonMutationDoor(tools.ToolContext{}, roots)
		svc2 := newDurablePortablePythonService(t, receiptDir)
		resp2, err := svc2.ExecuteTool(t.Context(), req)
		testutil.FailErr(t, "replay completed move", err)
		if !resp2.CleanCompletion || resp2.Databases == nil || resp2.Databases.Outcome != portablepython.DatabasePublished {
			t.Fatalf("expected idempotent published replay, got clean=%t db=%+v", resp2.CleanCompletion, resp2.Databases)
		}
		gotDst, err := os.ReadFile(filepath.Join(workDir, "dst.txt"))
		testutil.FailErr(t, "read dst.txt", err)
		if string(gotDst) != "later-external-edit" {
			t.Fatalf("completed move replay overwrote later edit: got %q", string(gotDst))
		}
	})
}

type intervalSwitchingEditorBridge struct {
	draft       pythondocuments.EditorDraft
	open        bool
	onPublish   func(opID string, baseRev pythondocuments.DocumentRevision, data []byte, begin func()) (pythondocuments.DocumentRevision, bool, error)
	publishHits int
}

func (b *intervalSwitchingEditorBridge) CaptureDraft(_ context.Context, _, _, _ string) (pythondocuments.EditorDraft, bool, error) {
	if !b.open {
		return pythondocuments.EditorDraft{}, false, nil
	}
	return b.draft, true, nil
}

func (b *intervalSwitchingEditorBridge) PublishDraft(_ context.Context, opID, _, _, _ string, baseRev pythondocuments.DocumentRevision, data []byte, begin func()) (pythondocuments.DocumentRevision, bool, error) {
	b.publishHits++
	if b.onPublish != nil {
		return b.onPublish(opID, baseRev, data, begin)
	}
	return pythondocuments.DocumentRevision{}, false, nil
}

// When the editor closes or its document is replaced, the change is refused and
// never written to disk instead. A finished edit is still known afterwards.
func TestEditorDispatchBindingAndClosedEditorReceipts(t *testing.T) {
	target := pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "a.txt"}

	t.Run("initial_replacement_or_closure_never_falls_back_to_disk", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			baseDoc  string
			open     bool
			draftDoc string
		}{
			{name: "replacement_during_lookup_to_dispatch", baseDoc: "doc-A", open: true, draftDoc: "doc-A"},
			{name: "closure_during_lookup_to_dispatch", baseDoc: "", open: true, draftDoc: "doc-A"},
			{name: "staged_doc_closed_before_lookup", baseDoc: "doc-A", open: false},
			{name: "staged_doc_replaced_before_lookup", baseDoc: "doc-A", open: true, draftDoc: "doc-B"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				workDir := t.TempDir()
				receiptDir := t.TempDir()
				testutil.FailErr(t, "seed disk", os.WriteFile(filepath.Join(workDir, "a.txt"), []byte("disk-original"), 0o600))
				roots := []pythondocuments.HostRootConfig{{ID: "default", Dir: workDir}}
				door := native.NewPythonMutationDoor(tools.ToolContext{}, roots)
				ledger, err := portablepython.NewSettlementReceiptStore(receiptDir)
				testutil.FailErr(t, "new ledger", err)
				var seenPinnedID string
				editor := &intervalSwitchingEditorBridge{
					open:  tc.open,
					draft: pythondocuments.EditorDraft{DocumentID: tc.draftDoc, Revision: "1", Bytes: []byte("disk-original")},
					onPublish: func(_ string, baseRev pythondocuments.DocumentRevision, _ []byte, _ func()) (pythondocuments.DocumentRevision, bool, error) {
						seenPinnedID = baseRev.DocumentID
						// Simulate replacement or closure in lookup->dispatch interval.
						return pythondocuments.DocumentRevision{}, false, nil
					},
				}
				store := pythondocuments.NewHostDocumentStore(roots, editor, door)
				store.SetOperationLedger(ledger)

				opID := pythondocuments.OperationIdentity("exec-interval-"+tc.name, "write", target, nil)
				_, err = store.PublishWrite(t.Context(), pythondocuments.PublishWriteRequest{
					OperationID:  opID,
					Target:       target,
					BaseRevision: pythondocuments.DocumentRevision{RootID: "default", DocumentID: tc.baseDoc, DocumentRevision: "1"},
					Bytes:        []byte("agent-edit"),
				})
				var conflictErr *pythondocuments.RevisionConflictError
				if !errors.As(err, &conflictErr) {
					t.Fatalf("expected RevisionConflictError without disk fallback, got %v", err)
				}
				if tc.open && tc.draftDoc == "doc-A" && seenPinnedID != "doc-A" {
					t.Fatalf("expected pinned DocumentID doc-A passed to PublishDraft, got %q", seenPinnedID)
				}
				gotDisk, rErr := os.ReadFile(filepath.Join(workDir, "a.txt"))
				testutil.FailErr(t, "read disk", rErr)
				if string(gotDisk) != "disk-original" {
					t.Fatalf("disk file mutated by fallback: got %q, want disk-original", string(gotDisk))
				}
			})
		}
	})

	// A refusal before the edit begins left the document alone, so the same
	// operation can still be delivered. After that only the editor knows.
	t.Run("refusal_before_the_edit_begins_can_be_retried", func(t *testing.T) {
		for _, begins := range []bool{false, true} {
			workDir := t.TempDir()
			testutil.FailErr(t, "seed disk", os.WriteFile(filepath.Join(workDir, "a.txt"), []byte("disk-original"), 0o600))
			roots := []pythondocuments.HostRootConfig{{ID: "default", Dir: workDir}}
			ledger, err := portablepython.NewSettlementReceiptStore(t.TempDir())
			testutil.FailErr(t, "new ledger", err)
			refused := errors.New("refused")
			editor := &intervalSwitchingEditorBridge{
				open:  true,
				draft: pythondocuments.EditorDraft{DocumentID: "doc-A", Revision: "1", Bytes: []byte("disk-original")},
				onPublish: func(_ string, _ pythondocuments.DocumentRevision, _ []byte, begin func()) (pythondocuments.DocumentRevision, bool, error) {
					if begins {
						begin()
					}
					return pythondocuments.DocumentRevision{}, true, refused
				},
			}
			store := pythondocuments.NewHostDocumentStore(roots, editor, native.NewPythonMutationDoor(tools.ToolContext{}, roots))
			store.SetOperationLedger(ledger)
			req := pythondocuments.PublishWriteRequest{
				OperationID:  pythondocuments.OperationIdentity("exec-refused", "write", target, nil),
				Target:       target,
				BaseRevision: pythondocuments.DocumentRevision{RootID: "default", DocumentID: "doc-A", DocumentRevision: "1"},
				Bytes:        []byte("agent-edit"),
			}
			if _, err := store.PublishWrite(t.Context(), req); !errors.Is(err, refused) {
				t.Fatalf("begins=%t: publish = %v, want the refusal", begins, err)
			}
			want := pythondocuments.OperationNotApplied
			if begins {
				want = pythondocuments.OperationPending
			}
			if rec, ok, err := ledger.LoadOperation(req.OperationID); err != nil || !ok || rec.Status != want {
				t.Fatalf("begins=%t: operation = %+v (found=%t, err=%v), want %s", begins, rec, ok, err, want)
			}
		}
	})

	t.Run("pending_replay_interval_closure_fails_closed", func(t *testing.T) {
		workDir := t.TempDir()
		receiptDir := t.TempDir()
		testutil.FailErr(t, "seed disk", os.WriteFile(filepath.Join(workDir, "a.txt"), []byte("disk-original"), 0o600))
		roots := []pythondocuments.HostRootConfig{{ID: "default", Dir: workDir}}
		door := native.NewPythonMutationDoor(tools.ToolContext{}, roots)
		ledger, err := portablepython.NewSettlementReceiptStore(receiptDir)
		testutil.FailErr(t, "new ledger", err)

		req := pythondocuments.PublishWriteRequest{
			OperationID:  pythondocuments.OperationIdentity("exec-pending-interval", "write", target, nil),
			Target:       target,
			BaseRevision: pythondocuments.DocumentRevision{RootID: "default", DocumentID: "doc-A", DocumentRevision: "1"},
			Bytes:        []byte("agent-edit"),
		}
		testutil.FailErr(t, "seed pending editor op", ledger.SaveOperation(pythondocuments.OperationRecord{
			OperationID: req.OperationID,
			Owner:       pythondocuments.OperationOwnerEditor,
			DocumentID:  "doc-A",
			Operation:   "write",
			Target:      pythondocuments.CanonicalTargetKey(target),
			InputDigest: pythondocuments.WriteInputDigest(req),
			Status:      pythondocuments.OperationPending,
		}))
		editor := &intervalSwitchingEditorBridge{
			open:  true,
			draft: pythondocuments.EditorDraft{DocumentID: "doc-A", Revision: "1", Bytes: []byte("disk-original")},
			onPublish: func(_ string, _ pythondocuments.DocumentRevision, _ []byte, _ func()) (pythondocuments.DocumentRevision, bool, error) {
				return pythondocuments.DocumentRevision{}, false, nil
			},
		}
		store := pythondocuments.NewHostDocumentStore(roots, editor, door)
		store.SetOperationLedger(ledger)

		_, err = store.PublishWrite(t.Context(), req)
		var unresolved *pythondocuments.OperationOutcomeUnresolvedError
		if !errors.As(err, &unresolved) {
			t.Fatalf("expected OperationOutcomeUnresolvedError on pending replay interval closure, got %v", err)
		}
		gotDisk, rErr := os.ReadFile(filepath.Join(workDir, "a.txt"))
		testutil.FailErr(t, "read disk", rErr)
		if string(gotDisk) != "disk-original" {
			t.Fatalf("disk file mutated on pending replay: got %q", string(gotDisk))
		}
	})
}

// TestClosedEditorCommittedAndRejectedReceipts verifies that committed and
// rejected editor receipts recover cleanly across fresh stores when the editor
// is no longer open, retaining exactly one original edit without touching disk.
func TestClosedEditorCommittedAndRejectedReceipts(t *testing.T) {
	target := pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "default", RelPath: "a.txt"}
	workDir := t.TempDir()
	receiptDir := t.TempDir()
	testutil.FailErr(t, "seed disk", os.WriteFile(filepath.Join(workDir, "a.txt"), []byte("disk-original"), 0o600))
	roots := []pythondocuments.HostRootConfig{{ID: "default", Dir: workDir}}
	door1 := native.NewPythonMutationDoor(tools.ToolContext{}, roots)
	ledger1, err := portablepython.NewSettlementReceiptStore(receiptDir)
	testutil.FailErr(t, "new ledger1", err)

	// 1. Committed editor write.
	editor1 := &intervalSwitchingEditorBridge{
		open:  true,
		draft: pythondocuments.EditorDraft{DocumentID: "doc-A", Revision: "1", Bytes: []byte("v1")},
		onPublish: func(_ string, baseRev pythondocuments.DocumentRevision, _ []byte, _ func()) (pythondocuments.DocumentRevision, bool, error) {
			return pythondocuments.DocumentRevision{RootID: "default", DocumentID: baseRev.DocumentID, DocumentRevision: "2"}, true, nil
		},
	}
	store1 := pythondocuments.NewHostDocumentStore(roots, editor1, door1)
	store1.SetOperationLedger(ledger1)
	commitReq := pythondocuments.PublishWriteRequest{
		OperationID:  pythondocuments.OperationIdentity("exec-closed-commit", "write", target, nil),
		Target:       target,
		BaseRevision: pythondocuments.DocumentRevision{RootID: "default", DocumentID: "doc-A", DocumentRevision: "1"},
		Bytes:        []byte("v2"),
	}
	res1, err := store1.PublishWrite(t.Context(), commitReq)
	testutil.FailErr(t, "initial editor commit", err)
	if res1.CommittedRevision.DocumentRevision != "2" || editor1.publishHits != 1 {
		t.Fatalf("unexpected initial commit: res=%+v hits=%d", res1, editor1.publishHits)
	}

	// 2. Rejected editor write.
	rejectEditor := &intervalSwitchingEditorBridge{
		open:  true,
		draft: pythondocuments.EditorDraft{DocumentID: "doc-A", Revision: "2", Bytes: []byte("v2")},
		onPublish: func(_ string, baseRev pythondocuments.DocumentRevision, _ []byte, _ func()) (pythondocuments.DocumentRevision, bool, error) {
			return pythondocuments.DocumentRevision{}, true, &pythondocuments.RevisionConflictError{
				Conflict: pythonruntime.RevisionConflict{Target: target, ExpectedRevision: baseRev.Identity(), ActualRevision: "3"},
			}
		},
	}
	storeReject := pythondocuments.NewHostDocumentStore(roots, rejectEditor, door1)
	storeReject.SetOperationLedger(ledger1)
	rejectReq := pythondocuments.PublishWriteRequest{
		OperationID:  pythondocuments.OperationIdentity("exec-closed-reject", "write", target, nil),
		Target:       target,
		BaseRevision: pythondocuments.DocumentRevision{RootID: "default", DocumentID: "doc-A", DocumentRevision: "1"},
		Bytes:        []byte("stale"),
	}
	_, rejErr := storeReject.PublishWrite(t.Context(), rejectReq)
	var c1 *pythondocuments.RevisionConflictError
	if !errors.As(rejErr, &c1) {
		t.Fatalf("expected initial RevisionConflictError, got %v", rejErr)
	}

	// 3. Editor is now closed. Fresh HostDocumentStore + reopened ledger must
	// replay both committed and rejected receipts without touching disk.
	ledger2, err := portablepython.NewSettlementReceiptStore(receiptDir)
	testutil.FailErr(t, "reopen ledger2", err)
	closedEditor := &intervalSwitchingEditorBridge{open: false}
	store2 := pythondocuments.NewHostDocumentStore(roots, closedEditor, native.NewPythonMutationDoor(tools.ToolContext{}, roots))
	store2.SetOperationLedger(ledger2)

	resReplay, err := store2.PublishWrite(t.Context(), commitReq)
	testutil.FailErr(t, "closed-editor committed replay", err)
	if resReplay.CommittedRevision.DocumentRevision != "2" || closedEditor.publishHits != 0 {
		t.Fatalf("unexpected closed-editor committed replay: res=%+v hits=%d", resReplay, closedEditor.publishHits)
	}
	_, rejReplayErr := store2.PublishWrite(t.Context(), rejectReq)
	var c2 *pythondocuments.RevisionConflictError
	if !errors.As(rejReplayErr, &c2) {
		t.Fatalf("expected closed-editor RevisionConflictError replay, got %v", rejReplayErr)
	}
	gotDisk, rErr := os.ReadFile(filepath.Join(workDir, "a.txt"))
	testutil.FailErr(t, "read disk", rErr)
	if string(gotDisk) != "disk-original" {
		t.Fatalf("closed-editor replay mutated disk: got %q", string(gotDisk))
	}
}
