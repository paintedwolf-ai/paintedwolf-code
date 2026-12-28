package editordoc

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestReplicaAndSnapshotRetriesAcrossServerDerivedTurns(t *testing.T) {
	t.Run("SubmitReplica replays across busy-to-idle and busy-to-busy turns while preserving attribution and rejecting mutations", func(t *testing.T) {
		f := newExternalFixture(t, map[string]string{"a.txt": "base\n"})
		d := f.open(t, "a.txt")
		peer, joined := replicaForTest(t, f, d, "win-1")
		sub := peerEdit(t, peer, joined, "win-1", documentcore.Edit{Index: 5, Insert: "edited\n"})
		sub.SessionID = "sess-1"
		sub.Turn = 1

		first, err := f.service.SubmitReplica(t.Context(), f.project.ID, d.ID, sub)
		testutil.FailErr(t, "initial busy-turn submit", err)

		// busy (1) -> idle (0)
		idleRetry := sub
		idleRetry.Turn = 0
		replayedIdle, err := f.service.SubmitReplica(t.Context(), f.project.ID, d.ID, idleRetry)
		testutil.FailErr(t, "busy-to-idle retry", err)
		if replayedIdle.AcceptedRevision != first.AcceptedRevision || replayedIdle.Document.Revision != first.Document.Revision {
			t.Fatalf("idle replay diverged: got (%d,%d), want (%d,%d)",
				replayedIdle.AcceptedRevision, replayedIdle.Document.Revision, first.AcceptedRevision, first.Document.Revision)
		}

		// busy (1) -> different busy (2)
		nextBusyRetry := sub
		nextBusyRetry.Turn = 2
		replayedBusy, err := f.service.SubmitReplica(t.Context(), f.project.ID, d.ID, nextBusyRetry)
		testutil.FailErr(t, "busy-to-different-busy retry", err)
		if replayedBusy.AcceptedRevision != first.AcceptedRevision || replayedBusy.Document.Revision != first.Document.Revision {
			t.Fatalf("next-busy replay diverged: got (%d,%d), want (%d,%d)",
				replayedBusy.AcceptedRevision, replayedBusy.Document.Revision, first.AcceptedRevision, first.Document.Revision)
		}

		// Changed payload fails closed.
		changedPayload := sub
		changedPayload.Turn = 0
		changedPayload.Update = append([]byte(nil), sub.Update...)
		changedPayload.Update[0] ^= 0xff
		if _, err := f.service.SubmitReplica(t.Context(), f.project.ID, d.ID, changedPayload); !errors.Is(err, ErrOperationConflict) {
			t.Fatalf("changed payload error = %v, want ErrOperationConflict", err)
		}

		// Changed session fails closed.
		changedSession := sub
		changedSession.Turn = 0
		changedSession.SessionID = "sess-other"
		if _, err := f.service.SubmitReplica(t.Context(), f.project.ID, d.ID, changedSession); !errors.Is(err, ErrOperationConflict) {
			t.Fatalf("changed session error = %v, want ErrOperationConflict", err)
		}

		// Changed client identity fails closed.
		changedClient := sub
		changedClient.Turn = 0
		changedClient.ClientID = "win-other"
		if _, err := f.service.SubmitReplica(t.Context(), f.project.ID, d.ID, changedClient); !errors.Is(err, ErrOperationConflict) {
			t.Fatalf("changed client error = %v, want ErrOperationConflict", err)
		}

		// Wrong project / unauthorized scope fails closed.
		if _, err := f.service.SubmitReplica(t.Context(), "other-project", d.ID, idleRetry); !errors.Is(err, ErrNotFound) {
			t.Fatalf("wrong project error = %v, want ErrNotFound", err)
		}
	})

	t.Run("ReplaceSnapshot replays across turns without duplicate history and rejects changed payload or session", func(t *testing.T) {
		f := newExternalFixture(t, map[string]string{"b.txt": "base\n"})
		d := f.open(t, "b.txt")
		op := uuid.NewString()
		req := SnapshotReplacement{
			DocumentCommand: DocumentCommand{
				SessionID:        "sess-1",
				Turn:             1,
				ClientID:         "win-1",
				OperationID:      op,
				ExpectedRevision: d.Revision,
			},
			Content: "replaced\n",
			EOL:     "lf",
		}
		first, err := f.service.ReplaceSnapshot(t.Context(), d.ID, f.project.ID, req)
		testutil.FailErr(t, "initial ReplaceSnapshot", err)

		// busy (1) -> idle (0) and busy (1) -> busy (3)
		for _, retryTurn := range []int{0, 3} {
			retry := req
			retry.Turn = retryTurn
			replayed, err := f.service.ReplaceSnapshot(t.Context(), d.ID, f.project.ID, retry)
			testutil.FailErr(t, "ReplaceSnapshot retry across turns", err)
			if replayed.Revision != first.Revision || replayed.Draft != first.Draft {
				t.Fatalf("retry turn=%d diverged: rev=%d draft=%q", retryTurn, replayed.Revision, replayed.Draft)
			}
		}

		// No duplicate history rows in editor_document_changes or editor_replica_updates.
		var changeCount, updateCount int
		testutil.FailErr(t, "count document changes", f.store.db.QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM editor_document_changes WHERE document_id=? AND operation_id=?`, d.ID, op).Scan(&changeCount))
		testutil.FailErr(t, "count replica updates", f.store.db.QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM editor_replica_updates WHERE document_id=? AND operation_id=?`, d.ID, op).Scan(&updateCount))
		if changeCount != 1 || updateCount != 1 {
			t.Fatalf("expected exactly 1 change and 1 update for %s, got change=%d update=%d", op, changeCount, updateCount)
		}

		// Changed payload fails closed.
		badContent := req
		badContent.Turn = 0
		badContent.Content = "different\n"
		if _, err := f.service.ReplaceSnapshot(t.Context(), d.ID, f.project.ID, badContent); !errors.Is(err, ErrOperationConflict) {
			t.Fatalf("changed content error = %v, want ErrOperationConflict", err)
		}

		// Changed session fails closed.
		badSession := req
		badSession.Turn = 0
		badSession.SessionID = "sess-2"
		if _, err := f.service.ReplaceSnapshot(t.Context(), d.ID, f.project.ID, badSession); !errors.Is(err, ErrOperationConflict) {
			t.Fatalf("changed session error = %v, want ErrOperationConflict", err)
		}

		// Wrong project fails closed.
		if _, err := f.service.ReplaceSnapshot(t.Context(), d.ID, "other-project", req); !errors.Is(err, ErrNotFound) {
			t.Fatalf("wrong project error = %v, want ErrNotFound", err)
		}
	})

	t.Run("Revert replays across turns without duplicate history and preserves legacy exact-turn boundary", func(t *testing.T) {
		f := newExternalFixture(t, map[string]string{"c.txt": "base\n"})
		d := f.open(t, "c.txt")
		editOp := uuid.NewString()
		d, err := f.service.ReplaceSnapshot(t.Context(), d.ID, f.project.ID, SnapshotReplacement{
			DocumentCommand: DocumentCommand{
				ClientID:         "win-1",
				OperationID:      editOp,
				ExpectedRevision: d.Revision,
			},
			Content: "changed\n",
			EOL:     "lf",
		})
		testutil.FailErr(t, "seed edit", err)

		revertOp := uuid.NewString()
		req := RevertChange{
			SessionID:         "sess-1",
			Turn:              1,
			ClientID:          "win-1",
			OperationID:       revertOp,
			ChangeOperationID: editOp,
			Epoch:             d.Epoch,
		}
		first, err := f.service.Revert(t.Context(), f.project.ID, d.ID, req)
		testutil.FailErr(t, "initial Revert", err)

		for _, retryTurn := range []int{0, 2} {
			retry := req
			retry.Turn = retryTurn
			replayed, err := f.service.Revert(t.Context(), f.project.ID, d.ID, retry)
			testutil.FailErr(t, "Revert retry across turns", err)
			if replayed.Revision != first.Revision || replayed.Draft != first.Draft {
				t.Fatalf("revert retry turn=%d diverged: rev=%d draft=%q", retryTurn, replayed.Revision, replayed.Draft)
			}
		}

		// Changed target operation fails closed.
		badTarget := req
		badTarget.Turn = 0
		badTarget.ChangeOperationID = uuid.NewString()
		if _, err := f.service.Revert(t.Context(), f.project.ID, d.ID, badTarget); !errors.Is(err, ErrOperationConflict) {
			t.Fatalf("changed target error = %v, want ErrOperationConflict", err)
		}

		// Legacy pre-fix receipt boundary: a receipt stored with a non-zero Turn digest replays
		// on exact same-turn retry and fails closed on cross-turn retry.
		rawLegacy, err := json.Marshal(req)
		testutil.FailErr(t, "marshal legacy revert", err)
		sum := sha256.Sum256(rawLegacy)
		legacyDigest := "revert:" + hex.EncodeToString(sum[:])
		_, err = f.store.db.ExecContext(t.Context(),
			`UPDATE editor_replica_receipts SET input_digest=? WHERE document_id=? AND operation_id=?`,
			legacyDigest, d.ID, revertOp)
		testutil.FailErr(t, "seed legacy receipt digest", err)

		if _, err := f.service.Revert(t.Context(), f.project.ID, d.ID, req); err != nil {
			t.Fatalf("exact same-turn legacy retry failed: %v", err)
		}
		crossTurnLegacy := req
		crossTurnLegacy.Turn = 0
		if _, err := f.service.Revert(t.Context(), f.project.ID, d.ID, crossTurnLegacy); !errors.Is(err, ErrOperationConflict) {
			t.Fatalf("cross-turn legacy retry = %v, want ErrOperationConflict", err)
		}
	})
}
