package execution

import (
	"context"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bootrecovery"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/timelayout"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestRecoverOrphanedTurnsDrainsMultiplePages(t *testing.T) {
	ctx := context.Background()
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	recovery := NewRecovery(sessionStore.Sessions, sessionStore.Turns, transcript.New(sessionStore.Sessions, sessionStore.Transcript, sessionStore.Turns, sessionStore.People, nil), NewStatus(sessionStore.Sessions, sessionStore.Transcript), nil, nil)
	for i := 0; i < sessionRecoveryPageSize+7; i++ {
		sess, err := sessionStore.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "Create", err)
		testutil.FailErr(t, "set busy", sessionStore.Sessions.SetSessionStatus(ctx, sess.ID, api.SessionStatusBusy))
	}

	testutil.FailErr(t, "RecoverOrphanedTurns", recovery.RecoverOrphanedTurns(ctx))
	remaining, err := sessionStore.Sessions.ListSessionsLeftBusy(ctx, "", 1)
	testutil.FailErr(t, "ListSessionsLeftBusy", err)
	if len(remaining) != 0 {
		t.Fatalf("busy sessions remain after paged recovery: %v", remaining)
	}
}

// A start frees every chat that process death left busy, unless a turn of it
// still runs in the record because its recovery failed.
func TestAStartFreesAChatOnlyWhenNothingOfItRuns(t *testing.T) {
	ctx := t.Context()
	st := storetest.New(t, testdbseed.DefaultProjectID)
	recovery := NewRecovery(st.Sessions, st.Turns, transcript.New(st.Sessions, st.Transcript, st.Turns, st.People, nil), NewStatus(st.Sessions, st.Transcript), nil, nil)
	chat := func(turn bool) string {
		sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "create chat", err)
		if turn {
			_, err = st.Turns.BeginTurn(ctx, store.TurnStart{
				SessionID: sess.ID, ProjectID: testdbseed.DefaultProjectID, Origin: store.TurnOriginUser, InputJSON: "{}",
				SubmissionIDs: []string{testdbseed.InsertPromptReceipt(t, st.DB(), sess.ID, string(store.TurnOriginUser))},
			})
			testutil.FailErr(t, "begin turn", err)
		}
		testutil.FailErr(t, "mark busy", st.Sessions.SetSessionStatus(ctx, sess.ID, api.SessionStatusBusy))
		return sess.ID
	}
	started := func(chat, value string) {
		t.Helper()
		_, err := st.DB().ExecContext(ctx, `UPDATE turns SET created_at = ? WHERE session_id = ?`, value, chat)
		testutil.FailErr(t, "set the start of the turn", err)
	}
	want := func(chat string, status api.SessionStatus, turn store.TurnStatus) {
		t.Helper()
		sess, err := st.Sessions.Get(ctx, chat)
		testutil.FailErr(t, "read chat", err)
		var got string
		testutil.FailErr(t, "read turn", st.DB().QueryRowContext(ctx, `SELECT COALESCE((SELECT status FROM turns WHERE session_id = ?), '')`, chat).Scan(&got))
		if sess.Status != status || got != string(turn) {
			t.Errorf("chat is %s with a turn %q, want %s with %q", sess.Status, got, status, turn)
		}
	}
	none, healthy, unread := chat(false), chat(true), chat(true)
	started(unread, "unreadable")

	err := recovery.RecoverOrphanedTurns(ctx)
	if items, fault := bootrecovery.SplitItems(err); len(items) != 1 || items[0].ID != unread || fault != nil {
		t.Fatalf("recovery reported %v, want only the unreadable chat", err)
	}
	want(none, api.SessionStatusIdle, "")
	want(healthy, api.SessionStatusIdle, store.TurnStatusRecovering)
	want(unread, api.SessionStatusBusy, store.TurnStatusRunning)

	started(unread, timelayout.Format(time.Now().UTC()))
	testutil.FailErr(t, "recover the readable chat", recovery.RecoverOrphanedTurns(ctx))
	want(unread, api.SessionStatusIdle, store.TurnStatusRecovering)
}
