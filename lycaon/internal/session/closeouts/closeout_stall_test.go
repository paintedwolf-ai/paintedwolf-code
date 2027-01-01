package closeouts

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/citationmd"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/jsonshape"
	"github.com/lycaon/lycaon/internal/policycode"
)

func draftOf(markdown string) guidance.CloseoutDraft {
	return guidance.ParseCloseoutDraft(markdown, citationmd.Options{})
}

func TestCloseoutStallSeedsAndPersists(t *testing.T) {
	mgr, sess, _ := newSynthesisDelayManager(t)
	ctx := context.Background()

	attempt, prev := mgr.NoteCloseoutGroundingReject(ctx, sess.ID, policycode.InvestCitationsRequired.String(), policycode.InvestCitationsRequired.String(), draftOf("The workflow system routes …"), nil)
	if got := mgr.CloseoutStallState(ctx, sess.ID); !got.CitationRepair || !got.Draft.HasAnswer() {
		t.Fatalf("citation repair did not retain answer: %+v", got)
	}
	if attempt != 1 || prev != "" {
		t.Fatalf("first reject attempt=%d prev=%q, want 1/empty", attempt, prev)
	}
	attempt, prev = mgr.NoteCloseoutGroundingReject(ctx, sess.ID, policycode.InvestCitationsRequired.String(), policycode.InvestCitationsRequired.String(), guidance.CloseoutDraft{}, nil)
	if attempt != 2 {
		t.Fatalf("second reject attempt=%d, want 2 (survives across runs)", attempt)
	}
	if prev != policycode.InvestCitationsRequired.String() {
		t.Fatalf("second reject prevKey=%q, want the first offender key", prev)
	}

	retained := mgr.CloseoutStallState(ctx, sess.ID)
	if !retained.Active || retained.Attempt != 2 {
		t.Fatalf("state active=%v attempt=%d, want true/2", retained.Active, retained.Attempt)
	}
	if retained.Draft.Synthesis != "The workflow system routes …" {
		t.Fatalf("drafted synthesis not retained: %q", retained.Draft.Synthesis)
	}
	if len(retained.ForcedBy) != 1 || retained.ForcedBy[0] != policycode.InvestCitationsRequired.String() {
		t.Fatalf("forcedBy=%v, want the single citation code", retained.ForcedBy)
	}
}

func TestCloseoutWorkRetiresDraftWithoutReplenishingBudgets(t *testing.T) {
	mgr, sess, _ := newSynthesisDelayManager(t)
	ctx := t.Context()
	_, _ = mgr.RecordGroundingFriction(ctx, sess.ID)
	mgr.NoteCloseoutGroundingReject(ctx, sess.ID, policycode.InvestHandleNotObserved.String(), "old", draftOf("old conclusion"), nil)
	mgr.NoteCloseoutGroundingReject(ctx, sess.ID, policycode.ReportClaimUnreported.String(), "document", draftOf("old conclusion"), nil)
	promptBefore, cycleBefore := closeoutState(mgr, sess.ID, sess.ID)
	for i := 0; i < 7; i++ {
		mgr.ResumeWork(ctx, sess.ID)
		got := mgr.CloseoutStallState(ctx, sess.ID)
		if got.Active || got.Draft.Synthesis != "" || got.PrevKey != "" || len(got.ForcedBy) != 0 || len(got.Unread) != 0 {
			t.Fatalf("tool turn %d retained old report eligibility: %+v", i, got)
		}
		promptAfter, cycleAfter := closeoutState(mgr, sess.ID, sess.ID)
		if got.Attempt != 1 || got.DocumentAttempt != 1 || promptAfter != promptBefore || cycleAfter.groundingRejects != cycleBefore.groundingRejects {
			t.Fatalf("tool turn %d replenished repair budgets: %+v", i, got)
		}
	}
	mgr.NoteCloseoutGroundingReject(ctx, sess.ID, policycode.InvestHandleNotObserved.String(), "new", draftOf("fresh conclusion"), nil)
	if got := mgr.CloseoutStallState(ctx, sess.ID); !got.Active || got.Draft.Synthesis != "fresh conclusion" || got.Attempt != 2 {
		t.Fatalf("fresh conclusion did not replace retired draft: %+v", got)
	}
}

func TestCloseoutStallClearedOnCommitAndCycle(t *testing.T) {
	mgr, sess, _ := newSynthesisDelayManager(t)
	ctx := context.Background()

	mgr.NoteCloseoutGroundingReject(ctx, sess.ID, policycode.InvestCitationsRequired.String(), policycode.InvestCitationsRequired.String(), draftOf("draft"), nil)
	mgr.ClearCloseoutStall(ctx, sess.ID)
	if mgr.CloseoutStallState(ctx, sess.ID).Active {
		t.Fatal("ClearCloseoutStall left the record active")
	}

	mgr.NoteCloseoutGroundingReject(ctx, sess.ID, policycode.InvestCitationsRequired.String(), policycode.InvestCitationsRequired.String(), draftOf("draft"), nil)
	mgr.BeginIntent(ctx, sess.ID)
	if mgr.CloseoutStallState(ctx, sess.ID).Active {
		t.Fatal("cycle boundary did not drop the stall record")
	}
}

// Document refusals keep their own count, and the latest refused draft's
// unread members stay with the cycle until a refusal without them.
func TestCloseoutStallKeepsDocumentRepairApart(t *testing.T) {
	mgr, sess, _ := newSynthesisDelayManager(t)
	ctx := context.Background()
	unread := []jsonshape.Issue{{Path: "findings[0].ask", Pattern: "findings[].ask", Parent: "findings[]", Name: "ask", Kind: jsonshape.Unknown}}

	mgr.NoteCloseoutGroundingReject(ctx, sess.ID, policycode.ReportFenceUnreadable.String(), "k1", draftOf("Body."), unread)
	mgr.NoteCloseoutGroundingReject(ctx, sess.ID, policycode.InvestCitationsRequired.String(), "k2", guidance.CloseoutDraft{}, nil)
	retained := mgr.CloseoutStallState(ctx, sess.ID)
	if retained.Attempt != 1 || retained.DocumentAttempt != 1 {
		t.Fatalf("attempts = %d citation, %d document; want 1 each", retained.Attempt, retained.DocumentAttempt)
	}
	if len(retained.Unread) != 0 {
		t.Fatalf("unread = %+v, want the latest refusal's (none)", retained.Unread)
	}
	mgr.NoteCloseoutGroundingReject(ctx, sess.ID, policycode.ReportFenceUnreadable.String(), "k3", guidance.CloseoutDraft{}, unread)
	if got := mgr.CloseoutStallState(ctx, sess.ID); got.DocumentAttempt != 2 || len(got.Unread) != 1 {
		t.Fatalf("state = %+v, want the second document refusal and its unread member", got)
	}
}

// A presentation refusal asks for the body back: only the draft answering it may
// replace the pinned narrative, and any later refusal pins again.
func TestCloseoutStallReplacesBodyAfterPresentationRepair(t *testing.T) {
	mgr, sess, _ := newSynthesisDelayManager(t)
	ctx := context.Background()
	opts := citationmd.Options{}
	mgr.NoteCloseoutGroundingReject(ctx, sess.ID, policycode.PresentImageUnobserved.String(), "k1", guidance.ParseCloseoutDraft("![x](https://placeholder.example/1.png)\n\nBody.", opts), nil)
	retained := mgr.CloseoutStallState(ctx, sess.ID)
	if !retained.BodyRepair || retained.Attempt != 1 {
		t.Fatalf("state after a presentation refusal = %+v, want a body repair on the citation budget", retained)
	}
	repaired := guidance.ReadCloseoutReport("Body, described.", retained, false, opts, nil)
	if len(repaired.RepairDefects) != 0 || repaired.Draft.Synthesis != "Body, described." {
		t.Fatalf("the retry must replace the body: %+v", repaired)
	}
	mgr.NoteCloseoutGroundingReject(ctx, sess.ID, policycode.InvestHandleNotObserved.String(), "k2", repaired.Draft, nil)
	retained = mgr.CloseoutStallState(ctx, sess.ID)
	if retained.BodyRepair || retained.Draft.Synthesis != "Body, described." {
		t.Fatalf("state after the repaired body = %+v, want it pinned for citation repair", retained)
	}
	if again := guidance.ReadCloseoutReport("Rewritten again.", retained, false, opts, nil); len(again.RepairDefects) == 0 || again.Draft.Synthesis != "Body, described." {
		t.Fatalf("a citation retry must not rewrite the body: %+v", again)
	}
}
