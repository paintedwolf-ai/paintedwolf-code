package instructions_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/session/checkpointcontrol"
	"github.com/lycaon/lycaon/internal/session/instructions"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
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

func TestReplayAfterFileCapturedPreservesCheckpointManifest(t *testing.T) {
	t.Parallel()
	dataDir := t.TempDir()
	projectDir := t.TempDir()
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(projectDir, "main.go"), []byte("before"), 0o644))

	database := testdbfixture.OpenPath(t, filepath.Join(dataDir, "replay-cp.db"))
	testdbseed.InsertSessionWithRoot(t, database, "session", testdbseed.DefaultProjectID, projectDir)
	repos := sessionstore.NewSQL(database)
	repos.SetDataDir(dataDir)
	workspace := sessionscope.New(repos.Sessions)
	workspace.DataDir = dataDir
	captures := checkpointcontrol.NewCapture(dataDir, repos.Sessions, repos.Checkpoints, workspace)
	messages := transcript.New(repos.Sessions, repos.Transcript, repos.Turns, repos.People, nil)
	service := instructions.New(repos.Sessions, repos.Transcript, messages, captures,
		func(context.Context, string, map[owedresults.Kind][]string) error { return nil })

	in := promptinput.Input{TurnKind: turnkind.User, SubmissionID: uuid.NewString(), Text: "Edit main.go"}
	anchorID, err := service.Apply(t.Context(), "session", in)
	testutil.FailErr(t, "first apply", err)

	// Capture a file during the turn, then mutate it on disk.
	captures.RecordPrimaryMutation(t.Context(), "session", "", "main.go")
	testutil.FailErr(t, "mutate file", os.WriteFile(filepath.Join(projectDir, "main.go"), []byte("after"), 0o644))

	// Replaying the same prompt must resume the existing checkpoint rather than overwriting it with an empty manifest.
	replayID, err := service.Apply(t.Context(), "session", in)
	testutil.FailErr(t, "replay apply", err)
	if replayID != anchorID {
		t.Fatalf("replay anchor = %q, want %q", replayID, anchorID)
	}
	cpStore, err := captures.ForSession(t.Context(), "session")
	testutil.FailErr(t, "checkpoint store", err)
	manifest, err := cpStore.Load(t.Context(), "session", anchorID)
	testutil.FailErr(t, "load manifest", err)
	entry, ok := manifest.Paths["main.go"]
	if !ok {
		t.Fatalf("replay wiped captured file from manifest: %+v", manifest.Paths)
	}
	if entry.Size != int64(len("before")) {
		t.Fatalf("captured size = %d, want %d", entry.Size, len("before"))
	}
}
