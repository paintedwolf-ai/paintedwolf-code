package store_test

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbfixture"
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
		EvidenceBoundaryJSON: `{"handle_digests":{"read#1":"deadbeef"}}`,
	})
	testutil.FailErr(t, "create first pending repair", err)
	if first.Token == "" || first.DraftRevision != 1 || first.Status != store.MidTurnNoteRepairPending {
		t.Fatalf("unexpected first repair: %+v", first)
	}

	// Creating a second pending repair retires the first AND clears its obsolete draft/boundary payloads.
	second, err := repos.MidTurnNoteRepairs.CreatePendingMidTurnNoteRepair(ctx, store.MidTurnNoteRepair{
		SessionID:            sess1.ID,
		CarrierID:            "carrier-2",
		IntentID:             "intent-1",
		SurfaceID:            "implement_routing",
		ScreenedDraftRef:     "carrier-2",
		ScreenedDraftText:    "Running tests now.",
		EvidenceBoundaryJSON: `{"handle_digests":{"read#1":"deadbeef"}}`,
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
	if reloadedFirst.ScreenedDraftText != "" || reloadedFirst.EvidenceBoundaryJSON != "{}" {
		t.Fatalf("retired row must clear draft text and boundary, got draft=%q boundary=%q", reloadedFirst.ScreenedDraftText, reloadedFirst.EvidenceBoundaryJSON)
	}

	// Session isolation: sess2 cannot see sess1's token.
	cross, err := repos.MidTurnNoteRepairs.GetMidTurnNoteRepairByToken(ctx, sess2.ID, second.Token)
	testutil.FailErr(t, "cross-session lookup", err)
	if cross != nil {
		t.Fatalf("expected nil for cross-session token lookup, got %+v", cross)
	}

	// Commit-time intent mismatch fails cleanly without appending a note.
	note := api.Message{
		ID:            api.MidTurnNoteID("carrier-2"),
		Role:          api.MessageRoleAssistant,
		Kind:          api.MessageKindAgentNote,
		NoteCarrierID: "carrier-2",
		Visibility:    api.MessageVisibilityTranscript,
		Content:       "Running tests now [read#1].",
	}
	err = repos.MidTurnNoteRepairs.PublishMidTurnNoteRepairTx(ctx, sess1.ID, second.Token, "wrong-intent", note, "sha-abc", "body-sha-1")
	if !errors.Is(err, store.ErrMidTurnNoteRepairNotPending) {
		t.Fatalf("expected ErrMidTurnNoteRepairNotPending on intent mismatch, got %v", err)
	}

	// Atomic publish appends note, clears draft/boundary payloads, and retains minimal idempotency metadata.
	testutil.FailErr(t, "publish repair tx", repos.MidTurnNoteRepairs.PublishMidTurnNoteRepairTx(ctx, sess1.ID, second.Token, "intent-1", note, "sha-abc", "body-sha-1"))

	published, err := repos.MidTurnNoteRepairs.GetMidTurnNoteRepairByToken(ctx, sess1.ID, second.Token)
	testutil.FailErr(t, "get published", err)
	if published == nil || published.Status != store.MidTurnNoteRepairPublished ||
		published.PublishedNoteID != note.ID ||
		published.PublishedContentSHA256 != "sha-abc" ||
		published.AcceptedBodySHA256 != "body-sha-1" {
		t.Fatalf("unexpected published row: %+v", published)
	}
	if published.ScreenedDraftText != "" || published.EvidenceBoundaryJSON != "{}" {
		t.Fatalf("published row must clear draft text and boundary, got draft=%q boundary=%q", published.ScreenedDraftText, published.EvidenceBoundaryJSON)
	}

	// Second publish attempt fails with ErrMidTurnNoteRepairNotPending and does not duplicate note.
	err = repos.MidTurnNoteRepairs.PublishMidTurnNoteRepairTx(ctx, sess1.ID, second.Token, "intent-1", note, "sha-abc", "body-sha-1")
	if !errors.Is(err, store.ErrMidTurnNoteRepairNotPending) {
		t.Fatalf("expected ErrMidTurnNoteRepairNotPending, got %v", err)
	}

	// Exhausting a pending row also clears its draft text and boundary payload.
	third, err := repos.MidTurnNoteRepairs.CreatePendingMidTurnNoteRepair(ctx, store.MidTurnNoteRepair{
		SessionID:            sess1.ID,
		CarrierID:            "carrier-3",
		IntentID:             "intent-1",
		SurfaceID:            "implement_routing",
		ScreenedDraftRef:     "carrier-3",
		ScreenedDraftText:    "Sensitive draft text.",
		EvidenceBoundaryJSON: `{"handle_digests":{"read#1":"deadbeef"}}`,
	})
	testutil.FailErr(t, "create third pending repair", err)
	testutil.FailErr(t, "exhaust third repair", repos.MidTurnNoteRepairs.ExhaustPendingMidTurnNoteRepair(ctx, sess1.ID, third.Token))
	exhausted, err := repos.MidTurnNoteRepairs.GetMidTurnNoteRepairByToken(ctx, sess1.ID, third.Token)
	testutil.FailErr(t, "get exhausted", err)
	if exhausted == nil || exhausted.Status != store.MidTurnNoteRepairExhausted ||
		exhausted.ScreenedDraftText != "" || exhausted.EvidenceBoundaryJSON != "{}" {
		t.Fatalf("exhausted row must clear draft text and boundary: %+v", exhausted)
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

func TestMidTurnNoteRepairOutboxEventsPublishReplayRollback(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "store.db")
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, t.TempDir())
	repos := store.NewSQL(database)
	repos.SetEventOutbox(eventoutbox.New(database, events.NewMemoryHub()), &events.Publisher{})

	sess, err := repos.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)

	countMessageEvents := func() int {
		t.Helper()
		var n int
		testutil.FailErr(t, "count message outbox events", database.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM event_outbox WHERE topic = ? AND session_id = ?`,
			string(api.EventTopicMessage), sess.ID).Scan(&n))
		return n
	}

	// Private repair bookkeeping (create, retire, exhaust) emits zero message events.
	first, err := repos.MidTurnNoteRepairs.CreatePendingMidTurnNoteRepair(ctx, store.MidTurnNoteRepair{
		SessionID:            sess.ID,
		CarrierID:            "carrier-ob-1",
		IntentID:             "intent-1",
		SurfaceID:            "implement_routing",
		ScreenedDraftRef:     "carrier-ob-1",
		ScreenedDraftText:    "Draft 1.",
		EvidenceBoundaryJSON: `{"handle_digests":{"read#1":"deadbeef"}}`,
	})
	testutil.FailErr(t, "create first", err)
	testutil.FailErr(t, "retire first", repos.MidTurnNoteRepairs.RetirePendingMidTurnNoteRepair(ctx, sess.ID))

	second, err := repos.MidTurnNoteRepairs.CreatePendingMidTurnNoteRepair(ctx, store.MidTurnNoteRepair{
		SessionID:            sess.ID,
		CarrierID:            "carrier-ob-2",
		IntentID:             "intent-1",
		SurfaceID:            "implement_routing",
		ScreenedDraftRef:     "carrier-ob-2",
		ScreenedDraftText:    "Draft 2.",
		EvidenceBoundaryJSON: `{"handle_digests":{"read#1":"deadbeef"}}`,
	})
	testutil.FailErr(t, "create second", err)
	testutil.FailErr(t, "exhaust second", repos.MidTurnNoteRepairs.ExhaustPendingMidTurnNoteRepair(ctx, sess.ID, second.Token))
	if got := countMessageEvents(); got != 0 {
		t.Fatalf("private repair bookkeeping emitted %d message events, want 0 (first=%s)", got, first.Token)
	}

	// Rollback on ineligible publish leaves 0 message rows and 0 outbox message events.
	third, err := repos.MidTurnNoteRepairs.CreatePendingMidTurnNoteRepair(ctx, store.MidTurnNoteRepair{
		SessionID:            sess.ID,
		CarrierID:            "carrier-ob-3",
		IntentID:             "intent-1",
		SurfaceID:            "implement_routing",
		ScreenedDraftRef:     "carrier-ob-3",
		ScreenedDraftText:    "Draft 3.",
		EvidenceBoundaryJSON: `{"handle_digests":{"read#1":"deadbeef"}}`,
	})
	testutil.FailErr(t, "create third", err)
	note := api.Message{
		ID:            api.MidTurnNoteID("carrier-ob-3"),
		Role:          api.MessageRoleAssistant,
		Kind:          api.MessageKindAgentNote,
		NoteCarrierID: "carrier-ob-3",
		Visibility:    api.MessageVisibilityTranscript,
		Content:       "Draft 3 [read#1].",
	}
	err = repos.MidTurnNoteRepairs.PublishMidTurnNoteRepairTx(ctx, sess.ID, third.Token, "wrong-intent", note, "sha-3", "body-sha-3")
	if !errors.Is(err, store.ErrMidTurnNoteRepairNotPending) {
		t.Fatalf("expected ErrMidTurnNoteRepairNotPending on rollback, got %v", err)
	}
	if got := countMessageEvents(); got != 0 {
		t.Fatalf("rolled-back publish left %d outbox message events, want 0", got)
	}
	msgs, err := repos.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "get messages after rollback", err)
	if len(msgs) != 0 {
		t.Fatalf("rolled-back publish left %d message rows, want 0", len(msgs))
	}

	// Actual publication emits exactly 1 outbox message event and 1 message row.
	testutil.FailErr(t, "publish third", repos.MidTurnNoteRepairs.PublishMidTurnNoteRepairTx(ctx, sess.ID, third.Token, "intent-1", note, "sha-3", "body-sha-3"))
	if got := countMessageEvents(); got != 1 {
		t.Fatalf("actual publication emitted %d outbox message events, want 1", got)
	}
	msgs, err = repos.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "get messages after publish", err)
	if len(msgs) != 1 || msgs[0].ID != note.ID {
		t.Fatalf("expected 1 published note row, got %+v", msgs)
	}

	// Duplicate replay adds 0 new outbox message events and 0 new message rows.
	err = repos.MidTurnNoteRepairs.PublishMidTurnNoteRepairTx(ctx, sess.ID, third.Token, "intent-1", note, "sha-3", "body-sha-3")
	if !errors.Is(err, store.ErrMidTurnNoteRepairNotPending) {
		t.Fatalf("expected ErrMidTurnNoteRepairNotPending on replay, got %v", err)
	}
	if got := countMessageEvents(); got != 1 {
		t.Fatalf("duplicate replay changed outbox message events to %d, want 1", got)
	}
	msgs, err = repos.Transcript.GetMessages(ctx, sess.ID)
	testutil.FailErr(t, "get messages after replay", err)
	if len(msgs) != 1 {
		t.Fatalf("duplicate replay changed message row count to %d, want 1", len(msgs))
	}
}
