package instructions_test

import (
	"context"
	"testing"
	"time"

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
)

// A turn that a restart runs again opens with the message it already has,
// however many receipts it carries and whichever dispatcher took them.
func TestAnAdmittedPromptIsStoredOnceHoweverOftenItsTurnOpens(t *testing.T) {
	prompt := func(text string) promptinput.Input {
		return promptinput.Input{TurnKind: turnkind.User, SubmissionID: uuid.NewString(), Text: text}
	}
	continuation := prompt("Also the tests.")
	continuation.Continuation = true
	for name, in := range map[string]promptinput.Input{
		"dispatched alone":        prompt("Read main.go."),
		"one from the draft":      promptinput.Coalesce([]promptinput.Input{prompt("Read main.go.")}),
		"several from the draft":  promptinput.Coalesce([]promptinput.Input{prompt("Read main.go."), prompt("Then go.mod.")}),
		"inside the open turn":    continuation,
		"draft inside open turns": promptinput.Coalesce([]promptinput.Input{continuation, prompt("And the docs.")}),
	} {
		t.Run(name, func(t *testing.T) {
			database := testdbfixture.Open(t, "replay.db")
			testdbseed.InsertSession(t, database, "session", testdbseed.DefaultProjectID)
			repos := sessionstore.NewSQL(database)
			messages := transcript.New(repos.Sessions, repos.Transcript, repos.Turns, repos.People, nil)
			service := instructions.New(repos.Sessions, repos.Transcript, messages, nil,
				func(context.Context, string, map[owedresults.Kind][]string) error { return nil })
			var first time.Time
			for opening := range 3 {
				_, err := service.Apply(t.Context(), "session", in)
				testutil.FailErr(t, "open the turn", err)
				stored, err := repos.GetMessages(t.Context(), "session")
				testutil.FailErr(t, "read the messages", err)
				if len(stored) != 1 || stored[0].ID != in.SubmissionMessageID() || stored[0].Content != in.Text {
					t.Fatalf("messages after opening %d = %+v", opening+1, stored)
				}
				if opening == 0 {
					first = stored[0].CreatedAt
				} else if !stored[0].CreatedAt.Equal(first) {
					t.Fatalf("opening %d replaced the message", opening+1)
				}
			}
		})
	}
}
