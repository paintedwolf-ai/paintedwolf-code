package security

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/secretharvest"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/storedtext"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// refuse stops the sweep at one kind of write until allow.
func (r *recordedResults) refuse(change string) {
	r.t.Helper()
	_, err := r.store.DB().ExecContext(r.t.Context(), `CREATE TRIGGER refuse_change BEFORE `+change+` BEGIN SELECT RAISE(ABORT, 'refused'); END`)
	testutil.FailErr(r.t, "refuse "+change, err)
}

func (r *recordedResults) allow() {
	r.t.Helper()
	_, err := r.store.DB().ExecContext(r.t.Context(), `DROP TRIGGER refuse_change`)
	testutil.FailErr(r.t, "allow the change", err)
}

func (r *recordedResults) findings() []string {
	return r.strings(`SELECT hex(found) FROM stored_text_screenings WHERE found IS NOT NULL`)
}

func (r *recordedResults) vaultPath() string {
	return credentialstore.DefaultVaultPath(db.DataDir(r.runtime.database))
}

// withoutVault makes the device vault unreadable until the returned call.
func (r *recordedResults) withoutVault() func() {
	r.t.Helper()
	path, aside := r.vaultPath(), r.vaultPath()+".aside"
	err := os.Rename(path, aside)
	existed := err == nil
	if err != nil && !os.IsNotExist(err) {
		testutil.FailErr(r.t, "take the vault away", err)
	}
	testutil.FailErr(r.t, "block the vault", os.Mkdir(path, 0o700))
	return func() {
		testutil.FailErr(r.t, "unblock the vault", os.Remove(path))
		if existed {
			testutil.FailErr(r.t, "bring the vault back", os.Rename(aside, path))
		}
	}
}

func (r *recordedResults) leaveUnfinished(token string) {
	r.t.Helper()
	testutil.FailErr(r.t, "store a message", r.store.Transcript.AppendMessages(r.t.Context(), "root-1", wire.Message{ID: "said", Role: wire.MessageRoleUser, Content: "It is " + token}))
	r.find(token)
	r.refuse("UPDATE ON messages")
	r.service.SweepSessionTree(r.t.Context(), "root-1", 1)
	r.allow()
}

func TestAKeptFindingWaitsForTheVault(t *testing.T) {
	const token = "orchard-vault-token-20ce"
	t.Run("gone at the start", func(t *testing.T) {
		r := newRecordedResults(t)
		r.leaveUnfinished(token)
		kept := r.findings()
		r.restart()
		back := r.withoutVault()
		r.resume()
		if len(kept) != 1 || !slices.Equal(r.findings(), kept) {
			t.Fatal("the record changed while no key could be read")
		}
		back()
		r.service.SweepSettled(t.Context(), "root-1")
		r.assertGone(token)
		if len(r.findings()) != 0 {
			t.Error("the record outlived its sweep")
		}
	})
	t.Run("gone at the discovery", func(t *testing.T) {
		r := newRecordedResults(t)
		back := r.withoutVault()
		r.leaveUnfinished(token)
		if len(r.findings()) != 0 {
			t.Fatal("a record was written without a key")
		}
		back()
		r.refuse("UPDATE ON messages")
		r.service.SweepSettled(t.Context(), "root-1")
		r.allow()
		r.restart()
		r.resume()
		r.assertGone(token)
	})
	t.Run("replaced", func(t *testing.T) {
		r := newRecordedResults(t)
		r.leaveUnfinished(token)
		testutil.FailErr(t, "remove the vault", os.Remove(r.vaultPath()))
		r.restart()
		r.resume()
		if len(r.findings()) != 0 {
			t.Error("a record that no key opens is kept")
		}
	})
}

// A value found after the last text was screened needs a pass of its own. The
// pass that ends must not take its record along.
func TestAFindingDuringTheLastStepKeepsTheChatOwed(t *testing.T) {
	r := newRecordedResults(t)
	const first, second = "orchard-first-token-a1f0", "orchard-second-token-b2e9"
	testutil.FailErr(t, "store a message", r.store.Transcript.AppendMessages(t.Context(), "root-1", wire.Message{ID: "said", Role: wire.MessageRoleUser, Content: first + " and " + second}))
	r.find(first)
	r.store.StoredText.Bind("command outputs", func(context.Context, storedtext.Pass) (int, error) {
		r.find(second)
		return 0, nil
	})
	r.service.SweepSessionTree(t.Context(), "root-1", 1)
	if len(r.copiesOf(second)) == 0 {
		t.Fatal("the fixture found the second value too early")
	}
	r.restart()
	r.resume()
	r.assertGone(first, second)
}

// Opening a chat before its announced sweep has run shows the swept text.
func TestAnOpenedChatIsSweptFirst(t *testing.T) {
	r := newRecordedResults(t)
	const token = "orchard-opened-token-3c55"
	testutil.FailErr(t, "store a message", r.store.Transcript.AppendMessages(t.Context(), "root-1", wire.Message{ID: "said", Role: wire.MessageRoleUser, Content: "It is " + token}))
	r.learn("Opened token", token)
	r.restart()
	testutil.FailErr(t, "announce the sweeps", r.runtime.ResumeSweeps(t.Context()))
	page, err := r.service.GetTranscriptPage(t.Context(), "root-1", wire.TranscriptPageQuery{})
	testutil.FailErr(t, "open the chat", err)
	if shown := jsonText(t, page); strings.Contains(shown, token) || !strings.Contains(shown, "It is ") {
		t.Fatalf("the chat opened as %s", shown)
	}
}

// A project's file value reaches the chats nobody has opened.
func TestAFileValueReachesAChatThatIsNotOpen(t *testing.T) {
	r := newRecordedResults(t)
	const token = "orchard-file-token-6b7a"
	testutil.FailErr(t, "store a message", r.store.Transcript.AppendMessages(t.Context(), "root-1", wire.Message{ID: "said", Role: wire.MessageRoleUser, Content: "It is " + token}))
	r.restart()
	r.runtime.Harvest.OnFilesChanged(r.runtime.announceSweeps)
	running, stop := context.WithCancel(t.Context())
	ended := make(chan error, 1)
	go func() { ended <- r.runtime.RunSweeps(running) }()
	defer func() {
		stop()
		if err := <-ended; !errors.Is(err, context.Canceled) {
			t.Errorf("the sweeps ended with %v", err)
		}
	}()
	capture := r.runtime.Harvest.CaptureFiles(testdbseed.DefaultProjectID)
	testutil.FailErr(t, "read a credential file", capture.Observe(secretharvest.FileContent{ProjectID: testdbseed.DefaultProjectID, RootID: "root", Path: ".env", Content: []byte("TOKEN=" + token)}))
	testutil.FailErr(t, "publish its values", capture.Commit())
	testutil.WaitFor(t, "the chat to lose the value", func() bool { return len(r.copiesOf(token)) == 0 })
}

// What a restart loses is no reason to read every chat again at every start.
func TestAFinishedChatIsNotScreenedAgainAfterARestart(t *testing.T) {
	r := newRecordedResults(t)
	r.find("orchard-forgotten-token-44aa")
	r.learn("Lasting token", "orchard-lasting-token-55bb")
	r.service.SweepSessionTree(t.Context(), "root-1", 1)
	r.restart()
	testutil.FailErr(t, "announce the sweeps", r.runtime.ResumeSweeps(t.Context()))
	if owed, err := r.store.StoredText.Unscreened(t.Context(), testdbseed.DefaultProjectID); err != nil || len(owed) != 0 {
		t.Fatalf("a start with nothing new screens %q: %v", owed, err)
	}
	if values := r.runtime.Harvest.ValuesFor("root-1"); slices.ContainsFunc(values, func(value secretharvest.Value) bool { return !secretmatch.IsManagedRule(value.RuleID) }) {
		t.Fatal("a finding outlived its sweep")
	}
}
