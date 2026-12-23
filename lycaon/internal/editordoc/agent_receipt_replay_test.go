package editordoc

import (
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/testutil"
)

// TestReplayAgentEditReturnsOriginalCommittedRevisionAfterInterveningEdit
// verifies that replaying an accepted OperationID after a later intervening
// edit preserves the editor's current-document contract (Document reflects the
// latest revision) while reporting Replayed=true and the original
// CommittedRevision produced by that OperationID.
func TestReplayAgentEditReturnsOriginalCommittedRevisionAfterInterveningEdit(t *testing.T) {
	f := newAgentFixture(t, map[string]string{"a.go": "package a\n"})
	doc := f.open(t, "a.go")

	edit1 := agentEdit(doc, "package a\n\nfunc First() {}\n")
	res1, err := f.service.ApplyAgentEdit(t.Context(), edit1)
	testutil.FailErr(t, "apply edit1", err)
	if res1.Replayed {
		t.Fatalf("initial apply unexpectedly marked Replayed=true")
	}
	origRev := res1.CommittedRevision
	if origRev == 0 || origRev > res1.Document.Revision {
		t.Fatalf("origRev=%d docRev=%d, want 0 < origRev <= docRev", origRev, res1.Document.Revision)
	}

	// Intervening edit advances the document to a newer revision.
	edit2 := agentEdit(res1.Document, "package a\n\nfunc First() {}\nfunc Second() {}\n")
	res2, err := f.service.ApplyAgentEdit(t.Context(), edit2)
	testutil.FailErr(t, "apply intervening edit2", err)
	if res2.Document.Revision <= origRev {
		t.Fatalf("expected intervening edit to advance revision past %d, got %d", origRev, res2.Document.Revision)
	}

	// The document reports that it holds edit1, and a retry that another review
	// fenced at a later revision is still the same operation.
	previews, err := f.service.PreviewAgentEdits(t.Context(), []AgentEdit{edit1})
	testutil.FailErr(t, "preview accepted edit1", err)
	if !previews[0].Accepted {
		t.Fatal("preview of an accepted edit asks for another review")
	}
	edit1.ReviewedRevision = res2.Document.Revision

	// Replaying edit1 returns the current document (rev2) AND the original CommittedRevision (origRev).
	replay, err := f.service.ApplyAgentEdit(t.Context(), edit1)
	testutil.FailErr(t, "replay edit1", err)
	if !replay.Replayed {
		t.Fatalf("expected Replayed=true on replay")
	}
	if replay.CommittedRevision != origRev {
		t.Fatalf("replay.CommittedRevision=%d, want original %d (current=%d)", replay.CommittedRevision, origRev, replay.Document.Revision)
	}
	if replay.Document.Revision != res2.Document.Revision || replay.Document.Draft != res2.Document.Draft {
		t.Fatalf("replay altered current-document contract: got rev=%d draft=%q, want rev=%d draft=%q",
			replay.Document.Revision, replay.Document.Draft, res2.Document.Revision, res2.Document.Draft)
	}

	// Retained (unsaved) draft edit has no editor_mutations row and resolves via editor_replica_updates.
	typed, err := f.service.ReplaceSnapshot(t.Context(), res2.Document.ID, f.project.ID, SnapshotReplacement{
		DocumentCommand: DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: res2.Document.Revision},
		Content:         "package a\n\nfunc First() {}\nfunc Second() {}\n// unsaved\n",
		EOL:             "lf",
	})
	testutil.FailErr(t, "type unsaved draft", err)
	edit3 := agentEdit(typed, "package a\n\nfunc First() {}\nfunc Second() {}\n// unsaved\nfunc Draft() {}\n")
	edit3.RetainDraft = true
	edit3.ReviewedRevision = typed.Revision
	edit3.Pin = &ExecutionPin{Revision: typed.Revision, DiskSHA256: typed.BaseSHA256}
	res3, err := f.service.ApplyAgentEdit(t.Context(), edit3)
	testutil.FailErr(t, "apply retained edit3", err)
	replay3, err := f.service.ApplyAgentEdit(t.Context(), edit3)
	testutil.FailErr(t, "replay retained edit3", err)
	if !replay3.Replayed || replay3.CommittedRevision != res3.CommittedRevision {
		t.Fatalf("retained replay got Replayed=%t rev=%d, want true/%d", replay3.Replayed, replay3.CommittedRevision, res3.CommittedRevision)
	}
}
