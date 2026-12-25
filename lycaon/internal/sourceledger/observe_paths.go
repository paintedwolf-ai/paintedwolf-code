package sourceledger

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sourcefeed"
)

// PathRef addresses one root-relative file or subtree.
type PathRef struct {
	RootID string
	Path   string
}

// pathDrift is one tracked head whose file no longer holds its bytes, or is at
// another place.
type pathDrift struct {
	head     db.SourceBranchHeads
	observed *observedFile
	rootID   string
	movedTo  *MovedTo
}

// ObservePaths records tracked-path drift in one transaction, after observing
// ref movements. It excludes untracked files and avoids a tree walk.
func (s *Inventory) ObservePaths(ctx context.Context, projectID string, roots []RootSpec, refs []PathRef) (int, error) {
	if s == nil || s.sqlDB == nil || len(refs) == 0 {
		return 0, nil
	}
	release, err := s.git.lockObservations(ctx, projectID, roots)
	if err != nil {
		return 0, err
	}
	defer release()
	transitionByRoot, gitErr := s.git.observeGitState(ctx, projectID, roots)
	recorded, err := s.observePaths(ctx, projectID, roots, refs, transitionByRoot, nil)
	return recorded, errors.Join(gitErr, err)
}

func (s *Inventory) observePaths(ctx context.Context, projectID string, roots []RootSpec, refs []PathRef, transitionByRoot map[string]string, actor *Contributor) (int, error) {
	if len(refs) == 0 {
		return 0, nil
	}
	rootPaths := make(map[string]string, len(roots))
	for _, root := range roots {
		rootPaths[root.ID] = cleanRootPath(root.Path)
	}
	var failures []error
	// A file that moved is no longer a deletion at the path it left.
	moved, err := s.observeMoves(ctx, projectID, roots, placesAmong(refs), transitionByRoot, actor)
	if err != nil {
		failures = append(failures, err)
	}
	heads, err := s.observedPathHeads(ctx, projectID, roots, refs)
	if err != nil {
		failures = append(failures, err)
	}
	drifts := make([]pathDrift, 0, len(heads))
	for _, head := range heads {
		rootPath := rootPaths[head.RootID]
		entry, present, err := s.snapshots.Identify(ctx, rootPath, head.Path)
		if err != nil {
			failures = append(failures, fmt.Errorf("identify %s: %w", head.Path, err))
			continue
		}
		var observed *observedFile
		if present {
			same, err := s.headHoldsEntry(ctx, head, entry)
			if err != nil {
				failures = append(failures, fmt.Errorf("compare %s: %w", head.Path, err))
				continue
			}
			if same {
				continue
			}
			observed, err = s.observedVersion(ctx, head.RootID, entry)
			if errors.Is(err, errVersionMovedOn) {
				continue
			}
			if err != nil {
				failures = append(failures, fmt.Errorf("read %s: %w", head.Path, err))
				continue
			}
		}
		drifts = append(drifts, pathDrift{head: head, observed: observed, rootID: head.RootID})
	}
	landed, err := s.recordPathDrift(ctx, projectID, roots, drifts, transitionByRoot, actor)
	if err != nil {
		failures = append(failures, err)
	}
	recorded := moved + landed
	// History moved without a path batch of its own; projections re-read.
	if recorded > 0 {
		if err := sourcefeed.EmitProjectSignal(ctx, projectID, rootRefsOf(roots)); err != nil {
			failures = append(failures, fmt.Errorf("signal: %w", err))
		}
	}
	return recorded, errors.Join(failures...)
}

// recordPathDrift lands one batch of observations in one transaction, with
// the event about those that moved. It returns how many still held.
func (s *Inventory) recordPathDrift(ctx context.Context, projectID string, roots []RootSpec, drifts []pathDrift, transitionByRoot map[string]string, actor *Contributor) (int, error) {
	if len(drifts) == 0 {
		return 0, nil
	}
	cause := observationCause{actor: actor, batchID: newID(), window: s.commands.attributionWindow(projectID, roots)}
	type preparedDrift struct {
		*preparedObservation
		drift pathDrift
	}
	prepared := make([]preparedDrift, 0, len(drifts))
	defer func() {
		for _, item := range prepared {
			item.recording.Close()
		}
	}()
	for _, drift := range drifts {
		cause.gitTransitionID = transitionByRoot[drift.rootID]
		item, err := s.prepareObservation(ctx, projectID, drift, newID(), cause)
		if err != nil {
			return 0, fmt.Errorf("prepare %s: %w", drift.head.Path, err)
		}
		prepared = append(prepared, preparedDrift{preparedObservation: item, drift: drift})
	}
	s.recordMu.Lock()
	defer s.recordMu.Unlock()
	tx, err := s.sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	scope, err := s.writer.mutationObservationScope(ctx, tx, projectID)
	if err != nil {
		return 0, err
	}
	// Files can change places with each other, so every head is compared before
	// the first record changes one.
	holds := make([]bool, len(prepared))
	for i, item := range prepared {
		if holds[i], err = item.holds(ctx, tx, scope); err != nil {
			return 0, fmt.Errorf("compare %s: %w", item.head.Path, err)
		}
	}
	cache := NewTxBatchCache(false)
	cache.BindTx(tx)
	var recorded []pathDrift
	for i, item := range prepared {
		if !holds[i] {
			continue
		}
		if _, err := item.recording.CommitTxWithCache(ctx, tx, cache); err != nil {
			return 0, fmt.Errorf("record %s: %w", item.head.Path, err)
		}
		recorded = append(recorded, item.drift)
	}
	if err := cache.Flush(ctx, tx); err != nil {
		return 0, fmt.Errorf("move documents: %w", err)
	}
	delivery, err := sourcefeed.EmitProjectBatchTx(ctx, tx, projectID, rootRefsOf(roots), observedMoves(recorded))
	if err != nil {
		return 0, fmt.Errorf("announce moves: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	delivery.DeliverCommitted()
	return len(recorded), nil
}
