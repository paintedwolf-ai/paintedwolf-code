package native

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/tools"
	nativefixture "github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/pkg/api"
)

type publicationRecordingPending struct {
	id         string
	finishSeen bool
	pub        *fseffect.PublicationState
	finishErr  error
}

func (p *publicationRecordingPending) ID() string { return p.id }

func (p *publicationRecordingPending) Finish(_ context.Context, pub *fseffect.PublicationState, err error) error {
	p.finishSeen = true
	if pub != nil {
		v := *pub
		p.pub = &v
	}
	p.finishErr = err
	return err
}

func TestApplyPreparedAgentMutationForwardsPublicationStateToFinish(t *testing.T) {
	t.Run("not_committed_forwarded", func(t *testing.T) {
		journal := &publicationRecordingPending{id: "op-not-committed"}
		sentinel := errors.New("remove conflict")
		err := applyPreparedAgentMutation(t.Context(), tools.ToolContext{}, agentMutation{AbsPath: "/tmp/a.txt"}, journal, func() (writeOutcome, error) {
			return publicationOutcome(fseffect.PublicationNotCommitted, sentinel)
		})
		if !errors.Is(err, sentinel) {
			t.Fatalf("err = %v, want %v", err, sentinel)
		}
		if !journal.finishSeen || journal.pub == nil || *journal.pub != fseffect.PublicationNotCommitted {
			t.Fatalf("Finish publication = %v (seen=%v), want PublicationNotCommitted", journal.pub, journal.finishSeen)
		}
	})

	t.Run("unknown_forwarded", func(t *testing.T) {
		journal := &publicationRecordingPending{id: "op-unknown"}
		sentinel := errors.New("preserve refused removal at .paintedwolf-remove-1")
		err := applyPreparedAgentMutation(t.Context(), tools.ToolContext{}, agentMutation{AbsPath: "/tmp/a.txt"}, journal, func() (writeOutcome, error) {
			return publicationOutcome(fseffect.PublicationUnknown, sentinel)
		})
		if !errors.Is(err, sentinel) {
			t.Fatalf("err = %v, want %v", err, sentinel)
		}
		if !journal.finishSeen || journal.pub == nil || *journal.pub != fseffect.PublicationUnknown {
			t.Fatalf("Finish publication = %v (seen=%v), want PublicationUnknown", journal.pub, journal.finishSeen)
		}
	})

	t.Run("committed_forwarded", func(t *testing.T) {
		journal := &publicationRecordingPending{id: "op-committed"}
		err := applyPreparedAgentMutation(t.Context(), tools.ToolContext{}, agentMutation{AbsPath: "/tmp/a.txt", IsLink: true}, journal, func() (writeOutcome, error) {
			return publicationOutcome(fseffect.PublicationDurable, nil)
		})
		if err != nil {
			t.Fatalf("err = %v, want nil", err)
		}
		if !journal.finishSeen || journal.pub == nil || !journal.pub.Committed() {
			t.Fatalf("Finish publication = %v (seen=%v), want committed", journal.pub, journal.finishSeen)
		}
	})

	t.Run("entryOutcome_extracts_publication_error", func(t *testing.T) {
		journal := &publicationRecordingPending{id: "op-pub-err"}
		syncErr := &fseffect.PublicationError{
			Result: fseffect.Result{Publication: fseffect.PublicationReplaced},
			Cause:  errors.New("dir fsync failed"),
		}
		err := applyPreparedAgentMutation(t.Context(), tools.ToolContext{}, agentMutation{AbsPath: "/tmp/a.txt", IsLink: true}, journal, func() (writeOutcome, error) {
			return entryOutcome(syncErr)
		})
		if !errors.Is(err, syncErr) {
			t.Fatalf("err = %v, want %v", err, syncErr)
		}
		if !journal.finishSeen || journal.pub == nil || *journal.pub != fseffect.PublicationReplaced {
			t.Fatalf("Finish publication = %v (seen=%v), want PublicationReplaced", journal.pub, journal.finishSeen)
		}
	})
}

type failingFinishPending struct {
	id  string
	err error
}

func (p *failingFinishPending) ID() string { return p.id }

func (p *failingFinishPending) Finish(context.Context, *fseffect.PublicationState, error) error {
	return p.err
}

// Every landed or uncertain publication reports replaced unseen changes even
// when a post-publication step (such as ledger settlement or directory sync)
// fails; an uncommitted publication reports nothing.
func TestLandedWriteReportsNoticeEvenWhenPostPublicationFails(t *testing.T) {
	// Binary content cannot be diffed line-by-line, so CheckReplaced admits the
	// replacement while attaching an UnseenChange to Checked for Report.
	readBytes := []byte{0x00, 0x01, 0x02}
	personBytes := []byte{0x00, 0x01, 0x03}
	readSHA := textfile.SHA256(readBytes)
	personSHA := textfile.SHA256(personBytes)

	makeContextAndChecked := func(t *testing.T) (string, tools.ToolContext, sourceview.Checked) {
		t.Helper()
		dir := t.TempDir()
		nativefixture.WriteFile(t, dir, "data.bin", string(personBytes))
		abs := filepath.Join(dir, "data.bin")
		tc := nativefixture.LedgerContext(dir, &nativefixture.SourceLedger{
			Heads: map[string]sourceledger.BranchHead{"r1/data.bin": {FileID: "f1", VersionID: "v2", SHA256: personSHA, State: "content"}},
			FileVersions: map[string][]sourceledger.Version{"f1": {
				{ID: "v2", FileID: "f1", RootID: "r1", Path: "data.bin", ContentSHA256: personSHA, Op: api.SourceChangeOpWrite, Origin: api.SourceChangeOriginUser},
				{ID: "v1", FileID: "f1", RootID: "r1", Path: "data.bin", ContentSHA256: readSHA, Op: api.SourceChangeOpCreate, Origin: api.SourceChangeOriginExternal},
			}},
			Versions: map[string]sourceledger.RestorableVersion{
				"v1": {ID: "v1", FileID: "f1", ProjectID: "p1", RootID: "r1", Path: "data.bin", State: "content", Content: readBytes},
			},
		})
		tc.Identity.SessionID = "session"
		tc.Source.History.Reads = readOnce(string(readBytes))
		tc.Effects.Out = &tools.ToolInvocationOut{}
		checked, err := sourceview.CheckReplaced(t.Context(), tc, abs, sourceview.Replaced{
			Abs:     abs,
			SHA256:  personSHA,
			Content: personBytes,
		})
		if err != nil {
			t.Fatalf("CheckReplaced: %v", err)
		}
		if len(checked.Changes()) == 0 {
			t.Fatal("expected CheckReplaced to attach an unseen change for Report")
		}
		return abs, tc, checked
	}

	ledgerErr := errors.New("ledger finish failed")
	for _, tcCase := range []struct {
		name       string
		state      fseffect.PublicationState
		wantNotice bool
	}{
		{"not_committed", fseffect.PublicationNotCommitted, false},
		{"replaced", fseffect.PublicationReplaced, true},
		{"durable", fseffect.PublicationDurable, true},
		{"incomplete", fseffect.PublicationIncomplete, true},
		{"verified", fseffect.PublicationVerified, true},
		{"unknown", fseffect.PublicationUnknown, true},
	} {
		t.Run(tcCase.name, func(t *testing.T) {
			abs, tc, checked := makeContextAndChecked(t)
			mut := agentMutation{Op: api.SourceChangeOpWrite, AbsPath: abs}
			if err := mut.admit(checked, false); err != nil {
				t.Fatalf("admit: %v", err)
			}
			pub := tcCase.state
			err := finishAgentMutation(t.Context(), tc, mut, &failingFinishPending{id: "op-1", err: ledgerErr}, &pub, ledgerErr)
			if !errors.Is(err, ledgerErr) {
				t.Fatalf("err = %v, want %v", err, ledgerErr)
			}
			hasNotice := len(tc.Effects.Out.Facts.Feedback) > 0
			if hasNotice != tcCase.wantNotice {
				t.Fatalf("state %v: feedback=%+v (hasNotice=%v), want %v", tcCase.state, tc.Effects.Out.Facts.Feedback, hasNotice, tcCase.wantNotice)
			}
		})
	}
}
