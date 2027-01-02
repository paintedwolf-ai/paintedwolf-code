package portablepython_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
)

// memoryLedger keeps the records of file changes for the length of a test.
type memoryLedger map[string]pythondocuments.OperationRecord

func (l memoryLedger) LoadOperation(_ context.Context, id string) (pythondocuments.OperationRecord, bool, error) {
	rec, ok := l[id]
	return rec, ok, nil
}

func (l memoryLedger) SaveOperation(_ context.Context, rec pythondocuments.OperationRecord) error {
	l[rec.OperationID] = rec
	return nil
}

type intervalSwitchingEditorBridge struct {
	draft       pythondocuments.EditorDraft
	open        bool
	onPublish   func(opID string, base pythondocuments.DocumentVersion, data []byte, begin func()) (pythondocuments.DocumentRevision, bool, error)
	publishHits int
}

func (b *intervalSwitchingEditorBridge) StatDraft(ctx context.Context, rootID, branch, relPath string) (pythondocuments.EditorDraft, bool, error) {
	return b.CaptureDraft(ctx, rootID, branch, relPath)
}

func (b *intervalSwitchingEditorBridge) CaptureDraft(_ context.Context, _, _, _ string) (pythondocuments.EditorDraft, bool, error) {
	if !b.open {
		return pythondocuments.EditorDraft{}, false, nil
	}
	return b.draft, true, nil
}

func (b *intervalSwitchingEditorBridge) PublishDraft(_ context.Context, opID, _, _, _ string, base pythondocuments.DocumentVersion, data []byte, begin func()) (pythondocuments.DocumentRevision, bool, error) {
	b.publishHits++
	if b.onPublish != nil {
		return b.onPublish(opID, base, data, begin)
	}
	return pythondocuments.DocumentRevision{}, false, nil
}

func (b *intervalSwitchingEditorBridge) UnreadVersion(_ context.Context, _ string, current int64) (int64, error) {
	return current, nil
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
			{name: "opened_after_the_program_read_the_disk", baseDoc: "", open: true, draftDoc: "doc-A"},
			{name: "staged_doc_closed_before_lookup", baseDoc: "doc-A", open: false},
			{name: "staged_doc_replaced_before_lookup", baseDoc: "doc-A", open: true, draftDoc: "doc-B"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				workDir := t.TempDir()
				testutil.FailErr(t, "seed disk", os.WriteFile(filepath.Join(workDir, "a.txt"), []byte("disk-original"), 0o600))
				roots := []pythondocuments.HostRootConfig{{ID: "default", Dir: workDir}}
				door := native.NewPythonMutationDoor(tools.ToolContext{}, roots)
				ledger := memoryLedger{}
				var seenPinnedID string
				editor := &intervalSwitchingEditorBridge{
					open:  tc.open,
					draft: pythondocuments.EditorDraft{DocumentID: tc.draftDoc, Revision: 1, Bytes: []byte("disk-original")},
					onPublish: func(_ string, base pythondocuments.DocumentVersion, _ []byte, _ func()) (pythondocuments.DocumentRevision, bool, error) {
						seenPinnedID = base.ID()
						// Simulate replacement or closure in lookup->dispatch interval.
						return pythondocuments.DocumentRevision{}, false, nil
					},
				}
				store := pythondocuments.NewHostDocumentStore(roots, editor, door)
				store.SetOperationLedger(ledger)

				opID := pythondocuments.OperationIdentity("exec-interval-"+tc.name, "write", target, nil)
				_, err := store.PublishWrite(t.Context(), pythondocuments.PublishWriteRequest{
					OperationID:  opID,
					Target:       target,
					BaseRevision: pythondocuments.DocumentRevision{RootID: "default", DocumentID: tc.baseDoc, Version: 1},
					Bytes:        []byte("agent-edit"),
				})
				var conflictErr *pythondocuments.RevisionConflictError
				if !errors.As(err, &conflictErr) {
					t.Fatalf("expected RevisionConflictError without disk fallback, got %v", err)
				}
				// An edit goes to the document only as the program saw it.
				if seenPinnedID != "" && seenPinnedID != tc.baseDoc || seenPinnedID == "" && tc.draftDoc == "doc-A" && tc.baseDoc == "doc-A" {
					t.Fatalf("edit sent for document %q, the program saw %q", seenPinnedID, tc.baseDoc)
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
			ledger := memoryLedger{}
			refused := errors.New("refused")
			editor := &intervalSwitchingEditorBridge{
				open:  true,
				draft: pythondocuments.EditorDraft{DocumentID: "doc-A", Revision: 1, Bytes: []byte("disk-original")},
				onPublish: func(_ string, _ pythondocuments.DocumentVersion, _ []byte, begin func()) (pythondocuments.DocumentRevision, bool, error) {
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
				BaseRevision: pythondocuments.DocumentRevision{RootID: "default", DocumentID: "doc-A", Version: 1},
				Bytes:        []byte("agent-edit"),
			}
			if _, err := store.PublishWrite(t.Context(), req); !errors.Is(err, refused) {
				t.Fatalf("begins=%t: publish = %v, want the refusal", begins, err)
			}
			want := pythondocuments.OperationNotApplied
			if begins {
				want = pythondocuments.OperationPending
			}
			if rec, ok, err := ledger.LoadOperation(t.Context(), req.OperationID); err != nil || !ok || rec.Status != want {
				t.Fatalf("begins=%t: operation = %+v (found=%t, err=%v), want %s", begins, rec, ok, err, want)
			}
		}
	})

	t.Run("pending_replay_interval_closure_fails_closed", func(t *testing.T) {
		workDir := t.TempDir()
		testutil.FailErr(t, "seed disk", os.WriteFile(filepath.Join(workDir, "a.txt"), []byte("disk-original"), 0o600))
		roots := []pythondocuments.HostRootConfig{{ID: "default", Dir: workDir}}
		door := native.NewPythonMutationDoor(tools.ToolContext{}, roots)
		ledger := memoryLedger{}

		req := pythondocuments.PublishWriteRequest{
			OperationID:  pythondocuments.OperationIdentity("exec-pending-interval", "write", target, nil),
			Target:       target,
			BaseRevision: pythondocuments.DocumentRevision{RootID: "default", DocumentID: "doc-A", Version: 1},
			Bytes:        []byte("agent-edit"),
		}
		pending := req.Operation()
		pending.Owner, pending.DocumentID = pythondocuments.OperationOwnerEditor, "doc-A"
		pending.Status = pythondocuments.OperationPending
		testutil.FailErr(t, "seed pending editor op", ledger.SaveOperation(t.Context(), pending))
		editor := &intervalSwitchingEditorBridge{
			open:  true,
			draft: pythondocuments.EditorDraft{DocumentID: "doc-A", Revision: 1, Bytes: []byte("disk-original")},
			onPublish: func(_ string, _ pythondocuments.DocumentVersion, _ []byte, _ func()) (pythondocuments.DocumentRevision, bool, error) {
				return pythondocuments.DocumentRevision{}, false, nil
			},
		}
		store := pythondocuments.NewHostDocumentStore(roots, editor, door)
		store.SetOperationLedger(ledger)

		_, err := store.PublishWrite(t.Context(), req)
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
	testutil.FailErr(t, "seed disk", os.WriteFile(filepath.Join(workDir, "a.txt"), []byte("disk-original"), 0o600))
	roots := []pythondocuments.HostRootConfig{{ID: "default", Dir: workDir}}
	door1 := native.NewPythonMutationDoor(tools.ToolContext{}, roots)
	ledger1 := memoryLedger{}

	// 1. Committed editor write.
	editor1 := &intervalSwitchingEditorBridge{
		open:  true,
		draft: pythondocuments.EditorDraft{DocumentID: "doc-A", Revision: 1, Bytes: []byte("v1")},
		onPublish: func(_ string, base pythondocuments.DocumentVersion, _ []byte, _ func()) (pythondocuments.DocumentRevision, bool, error) {
			return pythondocuments.DocumentRevision{RootID: "default", DocumentID: base.ID(), Version: 2}, true, nil
		},
	}
	store1 := pythondocuments.NewHostDocumentStore(roots, editor1, door1)
	store1.SetOperationLedger(ledger1)
	commitReq := pythondocuments.PublishWriteRequest{
		OperationID:  pythondocuments.OperationIdentity("exec-closed-commit", "write", target, nil),
		Target:       target,
		BaseRevision: pythondocuments.DocumentRevision{RootID: "default", DocumentID: "doc-A", Version: 1},
		Bytes:        []byte("v2"),
	}
	res1, err := store1.PublishWrite(t.Context(), commitReq)
	testutil.FailErr(t, "initial editor commit", err)
	if res1.CommittedRevision.Version != 2 || editor1.publishHits != 1 {
		t.Fatalf("unexpected initial commit: res=%+v hits=%d", res1, editor1.publishHits)
	}

	// 2. Rejected editor write.
	rejectEditor := &intervalSwitchingEditorBridge{
		open:  true,
		draft: pythondocuments.EditorDraft{DocumentID: "doc-A", Revision: 2, Bytes: []byte("v2")},
		onPublish: func(_ string, base pythondocuments.DocumentVersion, _ []byte, _ func()) (pythondocuments.DocumentRevision, bool, error) {
			return pythondocuments.DocumentRevision{}, true, &pythondocuments.RevisionConflictError{
				Conflict: pythonruntime.RevisionConflict{Target: target, ExpectedRevision: strconv.FormatInt(base.Revision(), 10), ActualRevision: "3"},
			}
		},
	}
	storeReject := pythondocuments.NewHostDocumentStore(roots, rejectEditor, door1)
	storeReject.SetOperationLedger(ledger1)
	rejectReq := pythondocuments.PublishWriteRequest{
		OperationID:  pythondocuments.OperationIdentity("exec-closed-reject", "write", target, nil),
		Target:       target,
		BaseRevision: pythondocuments.DocumentRevision{RootID: "default", DocumentID: "doc-A", Version: 1},
		Bytes:        []byte("stale"),
	}
	_, rejErr := storeReject.PublishWrite(t.Context(), rejectReq)
	var c1 *pythondocuments.RevisionConflictError
	if !errors.As(rejErr, &c1) {
		t.Fatalf("expected initial RevisionConflictError, got %v", rejErr)
	}

	// 3. Editor is now closed. A fresh store over the same ledger must
	// replay both committed and rejected receipts without touching disk.
	closedEditor := &intervalSwitchingEditorBridge{open: false}
	store2 := pythondocuments.NewHostDocumentStore(roots, closedEditor, native.NewPythonMutationDoor(tools.ToolContext{}, roots))
	store2.SetOperationLedger(ledger1)

	resReplay, err := store2.PublishWrite(t.Context(), commitReq)
	testutil.FailErr(t, "closed-editor committed replay", err)
	if resReplay.CommittedRevision.Version != 2 || closedEditor.publishHits != 0 {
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
