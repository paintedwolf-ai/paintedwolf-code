package sourcebrief

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/messageview"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

var errRead = errors.New("read failed")

// failingReads fails the read numbered at, counted from one in call order.
type failingReads struct{ at, count int }

func (f *failingReads) next() error {
	f.count++
	if f.count == f.at {
		return errRead
	}
	return nil
}

type failingTranscript struct {
	Transcript
	reads *failingReads
}

func (s failingTranscript) ReadSourceTurn(ctx context.Context, id string, number int) (messageview.SourceTurn, error) {
	if err := s.reads.next(); err != nil {
		return messageview.SourceTurn{}, err
	}
	return s.Transcript.ReadSourceTurn(ctx, id, number)
}

type failingEvidence struct {
	Evidence
	reads *failingReads
}

func (s failingEvidence) LoadLedger(ctx context.Context, id string) (evidence.Ledger, error) {
	if err := s.reads.next(); err != nil {
		return evidence.Ledger{}, err
	}
	return s.Evidence.LoadLedger(ctx, id)
}

type failingRoots struct {
	Roots
	reads *failingReads
}

func (s failingRoots) HistoryRoots(ctx context.Context, sess *api.Session) ([]projectroot.RootRef, error) {
	if err := s.reads.next(); err != nil {
		return nil, err
	}
	return s.Roots.HistoryRoots(ctx, sess)
}

type failingCheckpoints struct {
	Checkpoints
	reads *failingReads
}

func (s failingCheckpoints) TurnCheckpoint(ctx context.Context, project, session string, turn int) (sourceledger.Checkpoint, bool, error) {
	if err := s.reads.next(); err != nil {
		return sourceledger.Checkpoint{}, false, err
	}
	return s.Checkpoints.TurnCheckpoint(ctx, project, session, turn)
}

type failingFiles struct {
	tools.SourceFileHistory
	reads *failingReads
}

func (s failingFiles) EffectsForBriefClass(ctx context.Context, project, session string, duringCommand bool, after, through int64, limit int) ([]sourceledger.Effect, error) {
	if err := s.reads.next(); err != nil {
		return nil, err
	}
	return s.SourceFileHistory.EffectsForBriefClass(ctx, project, session, duringCommand, after, through, limit)
}

type failingGit struct {
	tools.SourceGitHistory
	reads *failingReads
}

func (s failingGit) GitTransitionsBetween(ctx context.Context, project string, after, through int64, limit int) ([]sourceledger.GitTransition, error) {
	if err := s.reads.next(); err != nil {
		return nil, err
	}
	return s.SourceGitHistory.GitTransitionsBetween(ctx, project, after, through, limit)
}

type failingAuthorship struct {
	sourceledger.AuthorshipReader
	reads *failingReads
}

func (s failingAuthorship) SessionAuthoredPaths(ctx context.Context, project, session, root string) ([]string, error) {
	if err := s.reads.next(); err != nil {
		return nil, err
	}
	return s.AuthorshipReader.SessionAuthoredPaths(ctx, project, session, root)
}

// Whichever read of the window fails, the brief says what it does not know: a
// change may be missing, or a counted file may be one the session touched.
func TestBriefStatesEveryReadThatFailed(t *testing.T) {
	l := newBriefLedger(t)
	l.checkpoint(1)
	for i := range sourceChangeBriefFileCap + 1 {
		l.person(fmt.Sprintf("edited-%02d.go", i))
	}
	l.ownCommand("built.go")
	l.checkpoint(2)
	store := briefWindowStore{turn: 2}
	build := func(reads *failingReads) (unread, mayBeTouched bool) {
		service := New(failingTranscript{store, reads}, store, failingEvidence{store, reads}, failingRoots{briefRootList(briefRoots()), reads})
		service.SetSources(tools.SourceHistory{
			Files: failingFiles{l.ledger.History, reads}, Git: failingGit{l.ledger.Git, reads},
			Authorship: failingAuthorship{l.ledger.Walk, reads},
		}, failingCheckpoints{l.ledger.Checkpoints, reads})
		brief := service.Build(t.Context(), &api.Session{ID: "s1", ProjectID: "p1"})
		return brief.Unread, brief.OtherMayIncludeWorkingSet()
	}
	whole := &failingReads{}
	if unread, mayBeTouched := build(whole); unread || mayBeTouched || whole.count == 0 {
		t.Fatalf("with every read answered: unread = %v, counted files may be touched = %v, reads = %d", unread, mayBeTouched, whole.count)
	}
	for at := 1; at <= whole.count; at++ {
		if unread, mayBeTouched := build(&failingReads{at: at}); !unread && !mayBeTouched {
			t.Errorf("read %d of %d failed and the brief reads as complete", at, whole.count)
		}
	}
}
