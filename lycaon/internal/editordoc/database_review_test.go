package editordoc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourceledger"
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
		if yes, settled := f.service.ReviewedEditStatus(ctx, original.ProjectID, original.RootID, original.ID, edit.OperationID); !yes || !settled {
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
	if yes, settled := f.service.ReviewedEditStatus(ctx, clean.ProjectID, clean.RootID, clean.ID, retained.OperationID); yes || !settled {
		t.Fatalf("refused draft without receipt = (%v, %v), want (false, true)", yes, settled)
	}
	edit := agentEdit(clean, "one saved\n")
	result, err := f.service.ApplyAgentEdit(ctx, edit)
	testutil.FailErr(t, "save edit", err)
	if !result.Saved || f.disk(t, "a.txt") != edit.Content {
		t.Fatalf("agent edit not saved: %+v", result)
	}
	for _, c := range []struct {
		name                   string
		project, root, doc, id string
		wantYes                bool
		wantSettled            bool
	}{
		{"matching saved edit", clean.ProjectID, clean.RootID, clean.ID, edit.OperationID, true, true},
		{"wrong project", uuid.NewString(), clean.RootID, clean.ID, edit.OperationID, false, false},
		{"wrong root", clean.ProjectID, uuid.NewString(), clean.ID, edit.OperationID, false, false},
		{"missing document stays unknown", clean.ProjectID, clean.RootID, uuid.NewString(), edit.OperationID, false, false},
		{"missing receipt on live document proves not saved", clean.ProjectID, clean.RootID, clean.ID, uuid.NewString(), false, true},
	} {
		if yes, settled := f.service.ReviewedEditStatus(ctx, c.project, c.root, c.doc, c.id); yes != c.wantYes || settled != c.wantSettled {
			t.Errorf("%s (%+v) = (%v, %v); want (%v, %v)", c.name, c, yes, settled, c.wantYes, c.wantSettled)
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if yes, settled := f.service.ReviewedEditStatus(canceled, clean.ProjectID, clean.RootID, clean.ID, uuid.NewString()); yes || settled {
		t.Fatalf("unreadable status with canceled context = (%v, %v), want (false, false)", yes, settled)
	}
}

func TestReviewedEditStatusAfterSupersedeByRename(t *testing.T) {
	ctx := t.Context()
	f := newAgentFixture(t, map[string]string{
		"target.txt": "before\n",
		"mover.txt":  "replacement\n",
	})
	target := f.open(t, "target.txt")
	mover := f.open(t, "mover.txt")

	edit := agentEdit(target, "after\n")
	result, err := f.service.ApplyAgentEdit(ctx, edit)
	testutil.FailErr(t, "save target edit", err)
	if !result.Saved {
		t.Fatalf("expected saved edit, got %+v", result)
	}
	if yes, settled := f.service.ReviewedEditStatus(ctx, target.ProjectID, target.RootID, target.ID, edit.OperationID); !yes || !settled {
		t.Fatalf("before supersede = (%v, %v), want (true, true)", yes, settled)
	}

	// Remove target.txt on disk while its editor document row remains open, then
	// rename mover.txt onto target.txt so supersedeDocumentAt deletes target and
	// cascade-deletes its editor_agent_receipts row.
	testutil.FailErr(t, "remove target on disk", os.Remove(filepath.Join(f.root, "target.txt")))
	renameOp := uuid.NewString()
	intentID, err := f.service.PrepareRetarget(ctx, f.project, projectsource.SourceRenamePlan{
		OperationID: renameOp, RootID: f.rootID, From: "mover.txt", To: "target.txt",
	})
	testutil.FailErr(t, "prepare retarget", err)
	mutations := projectsource.NewSourceMutationService(f.store.db, nil)
	_, err = mutations.Rename(ctx, renameOp, f.project, projectsource.SourceRenameRequest{
		RootID: f.rootID, From: "mover.txt", To: "target.txt",
	})
	testutil.FailErr(t, "rename mover onto target", err)
	testutil.FailErr(t, "reconcile retarget", f.service.ReconcileRetarget(ctx, intentID))

	// Superseded document's operation must report unsettled (unknown), never not saved.
	if yes, settled := f.service.ReviewedEditStatus(ctx, target.ProjectID, target.RootID, target.ID, edit.OperationID); yes || settled {
		t.Fatalf("after supersede = (%v, %v), want (false, false)", yes, settled)
	}
	// An operation that never began on the surviving document still reports not saved.
	if yes, settled := f.service.ReviewedEditStatus(ctx, mover.ProjectID, mover.RootID, mover.ID, uuid.NewString()); yes || !settled {
		t.Fatalf("never-started op on live document = (%v, %v), want (false, true)", yes, settled)
	}

	// Reopening a fresh Service on the same database preserves the same answers.
	reopenedLedger := sourceledger.New(f.store.db, t.TempDir(), sourceledger.Timing{})
	reopened := New(NewStore(f.store.db), reopenedLedger, reopenedLedger.History, fixedRoots{p: f.project}, documentcore.New)
	closeServiceAtCleanup(t, reopened)
	if yes, settled := reopened.ReviewedEditStatus(ctx, target.ProjectID, target.RootID, target.ID, edit.OperationID); yes || settled {
		t.Fatalf("after reopen superseded = (%v, %v), want (false, false)", yes, settled)
	}
	if yes, settled := reopened.ReviewedEditStatus(ctx, mover.ProjectID, mover.RootID, mover.ID, uuid.NewString()); yes || !settled {
		t.Fatalf("after reopen never-started = (%v, %v), want (false, true)", yes, settled)
	}
}
