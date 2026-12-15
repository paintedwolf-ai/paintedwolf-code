package editordoc

import (
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestReviewedDraftRetainsPersonTextWithoutPublishing(t *testing.T) {
	ctx := t.Context()
	const saved = "one\ntwo\n"
	f := newAgentFixture(t, map[string]string{"a.txt": saved})
	original := f.open(t, "a.txt")
	typed, err := f.service.ReplaceSnapshot(ctx, original.ID, f.project.ID, SnapshotReplacement{DocumentCommand: DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: original.Revision}, Content: "one typed\ntwo\n", EOL: "lf"})
	testutil.FailErr(t, "type", err)
	edit := agentEdit(typed, "one typed\nsecond\n")
	edit.RetainDraft = true
	edit.ReviewedRevision = typed.Revision
	edit.Pin = &ExecutionPin{Revision: typed.Revision, DiskSHA256: typed.BaseSHA256}
	var id string
	for i := 0; i < 2; i++ {
		result, err := f.service.ApplyAgentEdit(ctx, edit)
		testutil.FailErr(t, "accept retained edit", err)
		if result.Saved || !result.Document.Dirty || result.Document.Draft != edit.Content || result.HeldVersionID == "" || result.Document.Revision != typed.Revision+1 || i == 1 && result.HeldVersionID != id || f.disk(t, "a.txt") != saved {
			t.Fatalf("lost draft or repeated effect %+v", result)
		}
		if yes, settled := f.service.ReviewedEditStatus(ctx, original.ProjectID, original.RootID, edit.OperationID); !yes || !settled {
			t.Fatal("draft journal status lost")
		}
		id = result.HeldVersionID
	}
	edit.OperationID = uuid.NewString()
	if _, err := f.service.ApplyAgentEdit(ctx, edit); err == nil {
		t.Fatal("accepted stale draft pin")
	}
}
