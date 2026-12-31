package transcript_test

import (
	"database/sql"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestAppendOnceAcceptsOnlyTheStoredMessageAgain(t *testing.T) {
	repos := storetest.New(t, testdbseed.DefaultProjectID)
	svc := transcript.New(repos.Sessions, repos.Transcript, repos.Turns, repos.People, nil)
	sess, err := repos.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	msg := api.Message{
		ID: "wait", Role: api.MessageRoleUser, Content: "result", Kind: api.MessageKindHostLoopWake,
		Origin: api.MessageOriginHost, Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted,
	}
	for range 2 {
		testutil.FailErr(t, "append the message", svc.AppendOnce(t.Context(), sess.ID, msg, nil))
	}
	msg.Content = "another result"
	if err := svc.AppendOnce(t.Context(), sess.ID, msg, nil); !errors.Is(err, store.ErrDuplicateMessageID) {
		t.Fatalf("another message under the same ID: %v", err)
	}
	stored, err := repos.Transcript.GetMessages(t.Context(), sess.ID)
	testutil.FailErr(t, "read the chat", err)
	if len(stored) != 1 || stored[0].Content != "result" {
		t.Fatalf("the chat holds %+v", stored)
	}
}

// What settles with a kept prompt settles once, whether or not the chat has the
// prompt already, and a failure to settle is an error both times.
func TestAKeptPromptSettlesAlsoWhenTheChatHasIt(t *testing.T) {
	repos := storetest.New(t, testdbseed.DefaultProjectID)
	svc := transcript.New(repos.Sessions, repos.Transcript, repos.Turns, repos.People, nil)
	sess, err := repos.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	_, err = repos.DB().ExecContext(t.Context(), `CREATE TABLE settled (n INTEGER)`)
	testutil.FailErr(t, "create the record", err)
	prompt := promptinput.Input{Text: "Review the project.", SubmissionID: "prompt"}
	settle := func(tx *sql.Tx) error {
		_, err := tx.ExecContext(t.Context(), `INSERT INTO settled VALUES (1)`)
		return err
	}
	for want := 1; want <= 2; want++ {
		refused := errors.New("not settled")
		if err := svc.KeepUserMessage(t.Context(), sess.ID, prompt, func(*sql.Tx) error { return refused }); !errors.Is(err, refused) {
			t.Fatalf("a prompt that did not settle was kept: %v", err)
		}
		testutil.FailErr(t, "keep the prompt", svc.KeepUserMessage(t.Context(), sess.ID, prompt, settle))
		var settled int
		testutil.FailErr(t, "read the record", repos.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM settled`).Scan(&settled))
		stored, err := repos.Transcript.GetMessages(t.Context(), sess.ID)
		testutil.FailErr(t, "read the chat", err)
		if settled != want || len(stored) != 1 {
			t.Fatalf("after keeping it %d times: settled %d times, %d messages", want, settled, len(stored))
		}
	}
}
