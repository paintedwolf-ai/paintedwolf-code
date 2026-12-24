package sourceledger

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/sourcefeed"
)

// PathRef addresses one root-relative file or subtree.
type PathRef struct {
	RootID string
	Path   string
}

// pathDrift is one tracked head whose file no longer holds its bytes.
type pathDrift struct {
	head     db.SourceBranchHeads
	observed *observedFile
	rootID   string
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
	recorded, err := s.recordPathDrift(ctx, projectID, roots, drifts, transitionByRoot, actor)
	if err != nil {
		failures = append(failures, err)
	}
	// History moved without a path batch of its own; projections re-read.
	if recorded > 0 {
		if err := sourcefeed.EmitProjectSignal(ctx, projectID, rootRefsOf(roots)); err != nil {
			failures = append(failures, fmt.Errorf("signal: %w", err))
		}
	}
	return recorded, errors.Join(failures...)
}

// followedFileBatch bounds the contents held for one transaction.
const followedFileBatch = 64

// followPaths starts tracking files no history follows yet, so the text they
// hold now survives the change that comes next.
func (s *Inventory) followPaths(ctx context.Context, projectID string, roots []RootSpec, refs []PathRef) error {
	rootPaths := make(map[string]string, len(roots))
	for _, root := range roots {
		rootPaths[root.ID] = cleanRootPath(root.Path)
	}
	for batch := range slices.Chunk(refs, followedFileBatch) {
		files := make([]TrackInput, 0, len(batch))
		for _, ref := range batch {
			branch := branchForObservedRoot(roots, ref.RootID)
			_, err := s.queries.GetSourceBranchHeadByPath(ctx, db.GetSourceBranchHeadByPathParams{
				ProjectID: projectID, BranchID: branch.String(), RootID: ref.RootID, Path: ref.Path,
			})
			if err == nil {
				continue
			}
			if !errors.Is(err, sql.ErrNoRows) {
				return err
			}
			observed, kind, err := s.observedNow(ctx, rootPaths[ref.RootID], ref)
			if err != nil {
				return fmt.Errorf("read %s: %w", ref.Path, err)
			}
			if observed != nil {
				files = append(files, TrackInput{ProjectID: projectID, BranchID: branch, RootID: ref.RootID, Path: ref.Path,
					EntryKind: kind, SHA256: observed.sha, Content: observed.bytes, Size: observed.size})
			}
		}
		if err := s.writer.trackFiles(ctx, files); err != nil {
			return err
		}
	}
	return nil
}

// keepsText reports whether a version of this file would hold its content.
func (s *Inventory) keepsText(ctx context.Context, projectID string, ref PathRef, size int64) bool {
	return size <= sourceblob.MaxRevisionContentBytes && !s.writer.contentWithheld(ctx, projectID, ref.RootID, ref.Path)
}

// observedNow reads the file or link at a path; nil when there is neither.
func (s *Inventory) observedNow(ctx context.Context, rootPath string, ref PathRef) (*observedFile, string, error) {
	entry, present, err := s.snapshots.Identify(ctx, rootPath, ref.Path)
	if err != nil {
		return nil, "", err
	}
	if !present {
		link, err := observedLink(rootPath, ref.Path)
		return link, EntryKindLink, err
	}
	file, err := s.observedVersion(ctx, ref.RootID, entry)
	return file, EntryKindFile, err
}

// recordPathDrift lands one batch of observations in one transaction.
func (s *Inventory) recordPathDrift(ctx context.Context, projectID string, roots []RootSpec, drifts []pathDrift, transitionByRoot map[string]string, actor *Contributor) (int, error) {
	if len(drifts) == 0 {
		return 0, nil
	}
	cause := observationCause{actor: actor, batchID: newID(), window: s.commands.attributionWindow(projectID, roots)}
	prepared := make([]*preparedObservation, 0, len(drifts))
	defer func() {
		for _, item := range prepared {
			item.recording.Close()
		}
	}()
	for _, drift := range drifts {
		cause.gitTransitionID = transitionByRoot[drift.rootID]
		item, err := s.prepareObservation(ctx, projectID, drift.head, drift.observed, newID(), cause)
		if err != nil {
			return 0, fmt.Errorf("prepare %s: %w", drift.head.Path, err)
		}
		prepared = append(prepared, item)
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
	recorded := 0
	for _, item := range prepared {
		landed, err := item.commit(ctx, tx, scope)
		if err != nil {
			return 0, fmt.Errorf("record %s: %w", item.head.Path, err)
		}
		if landed {
			recorded++
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return recorded, nil
}
