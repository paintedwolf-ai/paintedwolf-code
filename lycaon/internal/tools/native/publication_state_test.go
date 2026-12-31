package native

import (
	"context"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/tools"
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
