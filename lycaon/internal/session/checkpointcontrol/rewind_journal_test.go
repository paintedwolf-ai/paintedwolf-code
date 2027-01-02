package checkpointcontrol

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/people"
	sessioncheckpoint "github.com/lycaon/lycaon/internal/session/checkpoint"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func prepareJournalFixture(t *testing.T) (*Rewinds, *sessioncheckpoint.Journal, string) {
	t.Helper()
	mgr, repository, ledger, id, root := newRewindControlFixture(t)
	owner, err := repository.People.HostOwner(t.Context())
	testutil.FailErr(t, "host owner", err)
	ctx := people.WithCaller(t.Context(), owner)
	anchor := uuid.NewString()
	testutil.FailErr(t, "append anchor", repository.Transcript.AppendMessages(ctx, id, api.Message{ID: anchor, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Authority: api.ContentAuthorityUser, TrustTier: api.ContentTrustTierTrusted, Content: "change file"}))
	path := filepath.Join(root, "file.txt")
	testutil.FailErr(t, "write turn result", os.WriteFile(path, []byte("after"), 0o640))
	p, err := mgr.rewindProject(ctx, id)
	testutil.FailErr(t, "resolve project", err)
	turnSource, err := repository.Transcript.ReadSourceTurn(ctx, id, 0)
	turn := turnSource.Number
	testutil.FailErr(t, "resolve turn", err)
	testutil.FailErr(t, "record source effect", ledger.Record(ctx, sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: p.Roots[0].ID, Path: "file.txt"}, ProjectID: p.ID, Op: api.SourceChangeOpWrite, Origin: api.SourceChangeOriginAgent, SessionID: id, Turn: turn, Before: []byte("before"), After: []byte("after")}))
	cp := sessioncheckpoint.New(mgr.captures.dataDir, root, repository.Checkpoints)
	man := &sessioncheckpoint.Manifest{SessionID: id, AnchorMessageID: anchor, ProjectDir: root}
	journal, err := mgr.prepareSourceRewindJournal(ctx, cp, man, uuid.NewString(), id, []string{anchor})
	testutil.FailErr(t, "prepare source journal", err)
	return mgr, journal, path
}

func journalPath(t *testing.T, mgr *Rewinds, journal *sessioncheckpoint.Journal) string {
	t.Helper()
	rel, err := sessioncheckpoint.JournalRelPath(journal.ProjectDir, journal.ID)
	testutil.FailErr(t, "locate journal", err)
	return filepath.Join(mgr.captures.dataDir, rel)
}

func TestRewindJournalRollsBackAnInterruptedApply(t *testing.T) {
	mgr, journal, path := prepareJournalFixture(t)
	_, err := journal.Apply()
	testutil.FailErr(t, "apply source journal", err)
	reloaded, err := sessioncheckpoint.LoadJournal(journalPath(t, mgr, journal))
	testutil.FailErr(t, "reload journal", err)
	testutil.FailErr(t, "bind source recovery", mgr.bindSourceRewindJournal(t.Context(), reloaded))
	testutil.FailErr(t, "rollback", reloaded.Rollback())
	raw, err := os.ReadFile(path)
	testutil.FailErr(t, "read compensated file", err)
	if string(raw) != "after" {
		t.Fatalf("file=%q", raw)
	}
	// Repeated recovery reuses the source receipt.
	testutil.FailErr(t, "repeat rollback", reloaded.Rollback())
}

func TestRewindJournalRefusesToOverwriteDivergedUserBytes(t *testing.T) {
	_, journal, path := prepareJournalFixture(t)
	_, err := journal.Apply()
	testutil.FailErr(t, "apply", err)
	testutil.FailErr(t, "human changes restored file", os.WriteFile(path, []byte("human work"), 0o644))
	if err := journal.Rollback(); err == nil {
		t.Fatal("rollback accepted independent human bytes")
	}
	raw, err := os.ReadFile(path)
	testutil.FailErr(t, "read human work", err)
	if string(raw) != "human work" {
		t.Fatalf("file=%q", raw)
	}
}

func TestRewindRecoveryFinishesWithoutReplacingLaterHumanBytes(t *testing.T) {
	mgr, journal, path := prepareJournalFixture(t)
	_, err := journal.Apply()
	testutil.FailErr(t, "apply before interruption", err)
	testutil.FailErr(t, "later human edit", os.WriteFile(path, []byte("human after rewind"), 0o644))
	reloaded, err := sessioncheckpoint.LoadJournal(journalPath(t, mgr, journal))
	testutil.FailErr(t, "load completed source journal", err)
	testutil.FailErr(t, "bind completed journal", mgr.bindSourceRewindJournal(t.Context(), reloaded))
	_, err = reloaded.Apply()
	testutil.FailErr(t, "recover completed source effects", err)
	testutil.FailErr(t, "verify completion marker", reloaded.VerifyTargets())
	raw, err := os.ReadFile(path)
	testutil.FailErr(t, "read later human edit", err)
	if string(raw) != "human after rewind" {
		t.Fatalf("file=%q", raw)
	}
}

type failNthGetMessagesTranscript struct {
	Transcript
	failAt int
	calls  int
	err    error
}

func (f *failNthGetMessagesTranscript) GetMessages(ctx context.Context, sessionID string) ([]api.Message, error) {
	f.calls++
	if f.calls == f.failAt {
		return nil, f.err
	}
	return f.Transcript.GetMessages(ctx, sessionID)
}

func TestExecuteRewindCleansUpJournalWhenSecondMessageReadFails(t *testing.T) {
	mgr, repository, ledger, id, root := newRewindControlFixture(t)
	owner, err := repository.People.HostOwner(t.Context())
	testutil.FailErr(t, "host owner", err)
	ctx := people.WithCaller(t.Context(), owner)
	anchor := uuid.NewString()
	testutil.FailErr(t, "append anchor", repository.Transcript.AppendMessages(ctx, id, api.Message{
		ID: anchor, Role: api.MessageRoleUser, Origin: api.MessageOriginUser,
		Authority: api.ContentAuthorityUser, TrustTier: api.ContentTrustTierTrusted, Content: "change file",
	}))
	path := filepath.Join(root, "file.txt")
	testutil.FailErr(t, "write turn result", os.WriteFile(path, []byte("after"), 0o640))
	p, err := mgr.rewindProject(ctx, id)
	testutil.FailErr(t, "resolve project", err)
	turnSource, err := repository.Transcript.ReadSourceTurn(ctx, id, 0)
	testutil.FailErr(t, "resolve turn", err)
	testutil.FailErr(t, "record source effect", ledger.Record(ctx, sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: p.Roots[0].ID, Path: "file.txt"},
		ProjectID:      p.ID, Op: api.SourceChangeOpWrite, Origin: api.SourceChangeOriginAgent,
		SessionID: id, Turn: turnSource.Number, Before: []byte("before"), After: []byte("after"),
	}))

	preview, err := mgr.PreviewRewind(ctx, id, anchor)
	testutil.FailErr(t, "preview rewind", err)

	injected := errors.New("injected second message read failure")
	mgr.transcriptStore = &failNthGetMessagesTranscript{
		Transcript: mgr.transcriptStore,
		failAt:     2,
		err:        injected,
	}

	opID := uuid.NewString()
	_, err = mgr.RewindToPrompt(ctx, opID, id, anchor, preview.PlanDigest)
	if !errors.Is(err, injected) {
		t.Fatalf("RewindToPrompt error = %v, want %v", err, injected)
	}

	relPath, err := sessioncheckpoint.JournalRelPath(root, opID)
	testutil.FailErr(t, "journal rel path", err)
	journalPath := filepath.Join(mgr.captures.dataDir, relPath)
	if _, statErr := os.Stat(journalPath); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("journal file %s was left on disk after second message read failure (stat err=%v)", journalPath, statErr)
	}
}
