package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestMidTurnNoteRepairsLifecycleAndAtomicPublish(t *testing.T) {
	ctx := context.Background()
	repos := storetest.New(t, testdbseed.DefaultProjectID)
	sess1, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session 1", err)
	sess2, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session 2", err)

	// Create first pending repair target.
	first, err := repos.MidTurnNoteRepairs.CreatePendingMidTurnNoteRepair(ctx, store.MidTurnNoteRepair{
		SessionID:            sess1.ID,
		CarrierID:            "carrier-1",
		IntentID:             "intent-1",
		SurfaceID:            "implement_routing",
		ScreenedDraftRef:     "carrier-1",
		ScreenedDraftText:    "Checking the build.",
		EvidenceBoundaryJSON: `{"handles":["read#1"]}`,
	})
	testutil.FailErr(t, "create first pending repair", err)
	if first.Token == "" || first.DraftRevision != 1 || first.Status != store.MidTurnNoteRepairPending {
		t.Fatalf("unexpected first repair: %+v", first)
	}

	// Creating a second pending repair for the same session retires the first.
	second, err := repos.MidTurnNoteRepairs.CreatePendingMidTurnNoteRepair(ctx, store.MidTurnNoteRepair{
		SessionID:            sess1.ID,
		CarrierID:            "carrier-2",
		IntentID:             "intent-1",
		SurfaceID:            "implement_routing",
		ScreenedDraftRef:     "carrier-2",
		ScreenedDraftText:    "Running tests now.",
		EvidenceBoundaryJSON: `{"handles":["read#1"]}`,
	})
	testutil.FailErr(t, "create second pending repair", err)
	if second.Token == "" || second.Token == first.Token {
		t.Fatalf("expected fresh opaque token, got %q vs %q", second.Token, first.Token)
	}

	reloadedFirst, err := repos.MidTurnNoteRepairs.GetMidTurnNoteRepairByToken(ctx, sess1.ID, first.Token)
	testutil.FailErr(t, "get first by token", err)
	if reloadedFirst == nil || reloadedFirst.Status != store.MidTurnNoteRepairRetired {
		t.Fatalf("expected first repair retired, got %+v", reloadedFirst)
	}

	// Session isolation: sess2 cannot see sess1's token.
	cross, err := repos.MidTurnNoteRepairs.GetMidTurnNoteRepairByToken(ctx, sess2.ID, second.Token)
	testutil.FailErr(t, "cross-session lookup", err)
	if cross != nil {
		t.Fatalf("expected nil for cross-session token lookup, got %+v", cross)
	}

	// Atomic publish appends note and marks row published in one transaction.
	note := api.Message{
		ID:            api.MidTurnNoteID("carrier-2"),
		Role:          api.MessageRoleAssistant,
		Kind:          api.MessageKindAgentNote,
		NoteCarrierID: "carrier-2",
		Visibility:    api.MessageVisibilityTranscript,
		Content:       "Running tests now [read#1].",
	}
	testutil.FailErr(t, "publish repair tx", repos.MidTurnNoteRepairs.PublishMidTurnNoteRepairTx(ctx, sess1.ID, second.Token, note, "sha-abc"))

	published, err := repos.MidTurnNoteRepairs.GetMidTurnNoteRepairByToken(ctx, sess1.ID, second.Token)
	testutil.FailErr(t, "get published", err)
	if published == nil || published.Status != store.MidTurnNoteRepairPublished || published.PublishedNoteID != note.ID || published.PublishedContentSHA256 != "sha-abc" {
		t.Fatalf("unexpected published row: %+v", published)
	}

	// Second publish attempt fails with ErrMidTurnNoteRepairNotPending and does not duplicate note.
	err = repos.MidTurnNoteRepairs.PublishMidTurnNoteRepairTx(ctx, sess1.ID, second.Token, note, "sha-abc")
	if !errors.Is(err, store.ErrMidTurnNoteRepairNotPending) {
		t.Fatalf("expected ErrMidTurnNoteRepairNotPending, got %v", err)
	}

	msgs, err := repos.Transcript.GetMessages(ctx, sess1.ID)
	testutil.FailErr(t, "get messages", err)
	noteCount := 0
	for _, msg := range msgs {
		if msg.ID == note.ID {
			noteCount++
		}
	}
	if noteCount != 1 {
		t.Fatalf("expected exactly 1 published note in transcript, got %d", noteCount)
	}
}
