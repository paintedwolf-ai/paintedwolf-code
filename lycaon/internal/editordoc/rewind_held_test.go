package editordoc

import (
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSourceRewindBlocksOnlyTheActiveHeldEditInTheSelectedTurn(t *testing.T) {
	ctx := t.Context()
	f, ledger := newLedgerAgentFixture(t, map[string]string{"a.txt": "base\n", "b.txt": "base\n"})
	testdbseed.InsertSession(t, f.store.db, "chat-1", f.project.ID)
	_, err := f.store.db.ExecContext(ctx, `INSERT INTO session_source_turns(session_id,opening_message_id,turn)
VALUES ('chat-1','opening',4), ('chat-1','later-opening',5)`)
	testutil.FailErr(t, "record opener identities", err)

	held := divergedDocumentHoldingAnAgentEdit(t, f, "a.txt", "typed agent\n")
	if held.Saved || held.HeldVersionID == "" {
		t.Fatalf("expected a retained edit, got %+v", held)
	}
	other := agentEdit(f.open(t, "b.txt"), "ordinary saved edit\n")
	saved, err := f.service.ApplyAgentEdit(ctx, other)
	testutil.FailErr(t, "publish the other edit", err)
	if !saved.Saved {
		t.Fatal("ordinary edit did not publish")
	}

	check := func(anchor string, wantHeld, wantDisk bool) {
		t.Helper()
		anchors := []string{anchor}
		plan, err := ledger.Comparisons.PlanRewind(ctx, f.project.ID, "chat-1", anchors)
		testutil.FailErr(t, "plan working file effects", err)
		testutil.FailErr(t, "resolve editor rewind", f.service.ResolveSourceRewind(ctx, f.project, "chat-1", anchors, &plan))
		if wantHeld {
			want := sourceledger.RewindIssue{RootID: f.rootID, Path: "a.txt", Code: "unsaved_agent_change"}
			if len(plan.Issues) != 1 || plan.Issues[0] != want {
				t.Fatalf("editor blockers = %+v, want %+v", plan.Issues, want)
			}
		} else if len(plan.Issues) != 0 {
			t.Fatalf("unexpected historical editor blockers: %+v", plan.Issues)
		}
		if wantDisk {
			if len(plan.Files) != 1 || plan.Files[0].Expected.Path != "b.txt" || string(plan.Files[0].Target.Content) != "base\n" {
				t.Fatalf("ordinary disk rewind changed: %+v", plan.Files)
			}
		} else if len(plan.Files) != 0 {
			t.Fatalf("unexpected physical rewind effects: %+v", plan.Files)
		}
	}
	check("opening", true, true)
	check("later-opening", false, false)

	next := agentEdit(held.Document, "another held edit\n")
	next.Turn = 5
	replacement, err := f.service.ApplyAgentEdit(ctx, next)
	testutil.FailErr(t, "accept the replacement held edit", err)
	if replacement.HeldVersionID == "" || replacement.HeldVersionID == held.HeldVersionID {
		t.Fatalf("replacement did not update the live held version: %+v", replacement)
	}
	check("opening", false, true)
	check("later-opening", true, false)

	_, err = f.service.Discard(ctx, replacement.Document.ID, f.project.ID, DocumentCommand{
		ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: replacement.Document.Revision,
	})
	testutil.FailErr(t, "discard the held draft", err)
	check("later-opening", false, false)
	_, err = ledger.History.ReadRestorableVersion(ctx, f.project.ID, held.HeldVersionID)
	testutil.FailErr(t, "read historical held text after discard", err)
	if got := f.disk(t, "a.txt"); got != "outside\xff\n" {
		t.Fatalf("rewind planning or draft discard modified the working file: %q", got)
	}
}
