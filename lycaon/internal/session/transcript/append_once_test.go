package transcript_test

import (
	"errors"
	"testing"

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
