package instructions_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/session/instructions"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/transcript"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type failOnceOnNthAppendTranscript struct {
	transcript.Transcript
	failAt int
	calls  int
	err    error
}

func (f *failOnceOnNthAppendTranscript) AppendMessages(ctx context.Context, id string, msgs ...api.Message) error {
	f.calls++
	if f.calls == f.failAt {
		return f.err
	}
	return f.Transcript.AppendMessages(ctx, id, msgs...)
}

func TestWaitEndsPersistEachWaitOnceAcrossMidDeliveryFailure(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "wait-ends.db")
	testdbseed.InsertSession(t, database, "session", testdbseed.DefaultProjectID)
	repos := sessionstore.NewSQL(database)

	appendErr := errors.New("save second wait failed")
	flaky := &failOnceOnNthAppendTranscript{
		Transcript: repos.Transcript,
		failAt:     2,
		err:        appendErr,
	}
	messages := transcript.New(repos.Sessions, flaky, repos.Turns, repos.People, nil)
	service := instructions.New(repos.Sessions, repos.Transcript, messages, nil,
		func(context.Context, string, map[owedresults.Kind][]string) error { return nil })

	queued := []struct{ id, text string }{
		{uuid.NewString(), "wait-1 ended"},
		{uuid.NewString(), "wait-2 ended"},
		{uuid.NewString(), "wait-3 ended"},
	}
	service.SetWaitEnds(func(_ context.Context, _ string, show func(instructions.WaitEnd) error) error {
		for len(queued) > 0 {
			if err := show(instructions.WaitEnd{MessageID: queued[0].id, Text: queued[0].text}); err != nil {
				return err
			}
			queued = queued[1:]
		}
		return nil
	}, nil)

	in := promptinput.Input{TurnKind: turnkind.User, SubmissionID: uuid.NewString(), Text: "Continue after waits."}
	if _, err := service.Apply(ctx, "session", in); !errors.Is(err, appendErr) {
		t.Fatalf("first Apply error = %v, want %v", err, appendErr)
	}
	if len(queued) != 2 || queued[0].text != "wait-2 ended" || queued[1].text != "wait-3 ended" {
		t.Fatalf("queued waits after failure on second = %v, want [wait-2 ended wait-3 ended]", queued)
	}

	_, err := service.Apply(ctx, "session", in)
	testutil.FailErr(t, "retry Apply after transient wait save failure", err)
	if len(queued) != 0 {
		t.Fatalf("remaining queued waits after retry = %v, want empty", queued)
	}

	stored, err := repos.GetMessages(ctx, "session")
	testutil.FailErr(t, "read persisted messages", err)
	var wakeContents []string
	for _, msg := range stored {
		if msg.Kind == api.MessageKindHostLoopWake {
			wakeContents = append(wakeContents, strings.TrimSpace(msg.Content))
		}
	}
	if !slices.Equal(wakeContents, []string{"wait-1 ended", "wait-2 ended", "wait-3 ended"}) {
		t.Fatalf("persisted wait-end wakes = %v, want [wait-1 ended wait-2 ended wait-3 ended]", wakeContents)
	}
}
