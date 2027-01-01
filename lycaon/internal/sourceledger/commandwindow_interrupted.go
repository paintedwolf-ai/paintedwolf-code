package sourceledger

import (
	"context"
	"errors"
	"log/slog"
	"sync"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/pkg/api"
)

// interruptedFolders orders the comparison of folders beyond the project whose
// command ended with the app. Each start is compared once per process, and a
// command waits only for the starts it concerns.
type interruptedFolders struct {
	// turns holds a channel per start: its one token admits a comparison, and it
	// is closed once the start has been tried.
	turns sync.Map
}

func (f *interruptedFolders) turn(start db.ListInterruptedSourceCommandWindowStartsRow) chan struct{} {
	fresh := make(chan struct{}, 1)
	fresh <- struct{}{}
	turn, _ := f.turns.LoadOrStore([2]string{start.WindowID, start.Path}, fresh)
	return turn.(chan struct{})
}

// cause names the window a change belongs to. Others may have written after an
// interrupted one, so its changes name nobody.
func (w *openCommandWindow) cause() observationCause {
	if w.interrupted {
		return observationCause{batchID: newID()}
	}
	return observationCause{batchID: newID(), window: w}
}

// RecordInterruptedFolders records what changed beyond the project since the
// commands that the last stop of the app interrupted began there.
func (s *Commands) RecordInterruptedFolders(ctx context.Context) error {
	if err := s.RecoverInterruptedWindows(ctx); err != nil {
		return err
	}
	return s.recordInterrupted(ctx, func(string) bool { return true })
}

// recordInterruptedNear keeps earlier changes at path apart from those of a
// command that is about to start there.
func (s *Commands) recordInterruptedNear(ctx context.Context, path string) {
	err := s.recordInterrupted(ctx, func(start string) bool {
		return confine.PathAtOrUnder(path, start) || confine.PathAtOrUnder(start, path)
	})
	if err != nil {
		slog.WarnContext(ctx, "record interrupted folders", "path", path, "err", err)
	}
}

func (s *Commands) recordInterrupted(ctx context.Context, concerns func(path string) bool) error {
	starts, err := s.queries.ListInterruptedSourceCommandWindowStarts(ctx)
	if err != nil {
		return err
	}
	var failed error
	for _, start := range starts {
		if !concerns(start.Path) {
			continue
		}
		failed = errors.Join(failed, s.recordInterruptedStart(ctx, start))
	}
	return failed
}

func (s *Commands) recordInterruptedStart(ctx context.Context, start db.ListInterruptedSourceCommandWindowStartsRow) error {
	turn := s.interrupted.turn(start)
	select {
	case _, untried := <-turn:
		if !untried {
			return nil
		}
	case <-ctx.Done():
		return ctx.Err()
	}
	err := s.compareInterrupted(ctx, start)
	if ctx.Err() != nil {
		turn <- struct{}{}
		return err
	}
	close(turn)
	return err
}

// compareInterrupted drops a start once its folder has been compared. One that
// could not be read keeps its start for the next launch and says so.
func (s *Commands) compareInterrupted(ctx context.Context, start db.ListInterruptedSourceCommandWindowStartsRow) error {
	rootID, err := s.outsideNamespace(ctx, start.ProjectID)
	if err != nil || rootID == "" {
		return err
	}
	rel, ok := projectroot.OutsideRel(start.Path)
	if !ok {
		return nil
	}
	w := &openCommandWindow{
		id: start.WindowID, projectID: start.ProjectID, sessionScratch: start.SessionScratch, interrupted: true,
		outside: &outsideObservation{rootID: rootID},
	}
	folder := &outsideFolder{spec: OutsideRootSpec{Path: start.Path, ExactFile: start.ExactFile != 0, Explicit: start.ExactFile != 0}, rel: rel}
	switch {
	case start.ExactFile != 0:
		folder.exactStart = outsideExactState{exists: start.FileSha256 != "", sha256: start.FileSha256, size: start.FileSize}
	case start.SnapshotID.Valid:
		if folder.start, err = s.outsideSnapshots.Get(ctx, start.SnapshotID.String); err != nil {
			return err
		}
	default:
		folder.absentStart = true
	}
	budget, cancel := context.WithTimeout(ctx, windowSettlePassBudget)
	defer cancel()
	verdict := s.compareOutside(budget, w, folder, linkedCheckoutResolver(nil))
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.storeWindowCoverage(ctx, w.id, []FolderCoverage{verdict}); err != nil {
		return err
	}
	if verdict.State != api.SourceWindowCoverageNotObserved {
		if err := s.queries.DeleteSourceCommandWindowStart(ctx, db.DeleteSourceCommandWindowStartParams{WindowID: start.WindowID, Path: start.Path}); err != nil {
			return err
		}
	}
	if roots := projectSignalRoots(ctx, s.queries, w); len(roots) > 0 {
		return sourcefeed.EmitProjectSignal(ctx, w.projectID, roots)
	}
	return nil
}
