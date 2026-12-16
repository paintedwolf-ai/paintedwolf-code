package editordoc

import (
	"errors"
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

// Review status answers only for the operation's own project and root, after
// its save completed or its draft was held; a retained draft needs a dirty,
// pinned document at the reviewed revision.
func TestReviewedEditStatusAnswersForItsOwnSettledOperation(t *testing.T) {
	ctx := t.Context()
	const saved = "one\n"
	f := newAgentFixture(t, map[string]string{"a.txt": saved})
	clean := f.open(t, "a.txt")
	retained := agentEdit(clean, "one retained\n")
	retained.RetainDraft, retained.ReviewedRevision = true, clean.Revision
	retained.Pin = &ExecutionPin{Revision: clean.Revision, DiskSHA256: clean.BaseSHA256}
	if _, err := f.service.ApplyAgentEdit(ctx, retained); !errors.Is(err, ErrRevisionConflict) || f.disk(t, "a.txt") != saved {
		t.Fatalf("retained a draft over a clean document: %v", err)
	}
	if yes, settled := f.service.ReviewedEditStatus(ctx, clean.ProjectID, clean.RootID, retained.OperationID); yes || settled {
		t.Fatal("refused draft reported as reviewed")
	}
	edit := agentEdit(clean, "one saved\n")
	result, err := f.service.ApplyAgentEdit(ctx, edit)
	testutil.FailErr(t, "save edit", err)
	if !result.Saved || f.disk(t, "a.txt") != edit.Content {
		t.Fatalf("agent edit not saved: %+v", result)
	}
	for _, c := range []struct {
		project, root, id string
		want              bool
	}{
		{clean.ProjectID, clean.RootID, edit.OperationID, true},
		{uuid.NewString(), clean.RootID, edit.OperationID, false},
		{clean.ProjectID, uuid.NewString(), edit.OperationID, false},
		{clean.ProjectID, clean.RootID, uuid.NewString(), false},
	} {
		if yes, settled := f.service.ReviewedEditStatus(ctx, c.project, c.root, c.id); yes != c.want || settled != c.want {
			t.Errorf("status for %+v = %v, %v; want %v", c, yes, settled, c.want)
		}
	}
}
