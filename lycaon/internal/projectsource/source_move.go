package projectsource

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sourceeffect"
)

func (s *SourceEffects) applySourceMove(ctx context.Context, row *sourceMutationRow) error {
	plan := &row.Plan
	if plan.CrossVolume && plan.HoldStarted {
		holdExists, err := sourcePathExists(plan.HoldAbs)
		if err != nil {
			return err
		}
		if !holdExists && !plan.MoveCleanupStarted {
			fromExists, err := sourcePathExists(plan.FromAbs)
			if err != nil {
				return err
			}
			if fromExists {
				if err := requireSourceIdentity(plan.FromAbs, plan.EntryIdentity); err != nil {
					return err
				}
				if err := requireSourceFingerprint(ctx, plan.FromAbs, plan.TreeSHA, row.memory); err != nil {
					return err
				}
				heldRel, err := sourceRelativePath(plan.RootPath, plan.HoldAbs)
				if err != nil {
					return err
				}
				if err := s.startSourceEffect(ctx, row); err != nil {
					return err
				}
				if err := fseffect.RenameGuarded(plan.RootPath, plan.FromPath, heldRel, plan.EntryIdentity); err != nil {
					return err
				}
			}
		}
		return s.publishSourceMove(ctx, row)
	}
	fromExists, err := sourcePathExists(plan.FromAbs)
	if err != nil {
		return err
	}
	toExists, err := sourcePathExists(plan.ToAbs)
	if err != nil {
		return err
	}
	if !fromExists && toExists {
		return verifySourceMutationApplied(ctx, plan, row.memory)
	}
	if err := requireSourceIdentity(plan.FromAbs, plan.EntryIdentity); err != nil {
		return err
	}
	if toExists {
		return ErrSourceExists
	}
	// The rename makes missing folders itself and takes them back if it fails.
	same, err := s.sameFilesystem(plan.FromAbs, nearestExisting(filepath.Dir(plan.ToAbs)))
	if err != nil {
		return err
	}
	if same && !plan.CrossVolume {
		if err := s.startSourceEffect(ctx, row); err != nil {
			return err
		}
		err := applySourceRename(plan)
		if publicationCommitted(err) {
			return &sourceeffect.AppliedError{OperationID: row.ID, Cause: err}
		}
		return err
	}
	plan.CrossVolume = true
	if err := s.prepareSourceCopy(ctx, row); err != nil {
		return err
	}
	plan.DestinationIdentity, err = fspath.EntryIdentity(filepath.Join(plan.StageAbs, "entry"))
	if err != nil {
		return err
	}
	plan.HoldAbs = filepath.Join(filepath.Dir(plan.FromAbs), ".paintedwolf-move-"+row.ID)
	holdExists, err := sourcePathExists(plan.HoldAbs)
	if err != nil {
		return err
	}
	if holdExists {
		return ErrSourceExists
	}
	if err := s.startSourceEffect(ctx, row); err != nil {
		return err
	}
	plan.HoldStarted = true
	if err := s.Journal.update(ctx, row); err != nil {
		return err
	}
	heldRel, err := sourceRelativePath(plan.RootPath, plan.HoldAbs)
	if err != nil {
		return err
	}
	if err := fseffect.RenameGuarded(plan.RootPath, plan.FromPath, heldRel, plan.EntryIdentity); err != nil {
		return err
	}
	return s.publishSourceMove(ctx, row)
}

// A validated destination protects the held source during cleanup.
func (s *SourceEffects) publishSourceMove(ctx context.Context, row *sourceMutationRow) error {
	plan := &row.Plan
	fromExists, err := sourcePathExists(plan.FromAbs)
	if err != nil {
		return err
	}
	if fromExists {
		return ErrSourceMutationDiverged
	}
	heldExists, err := sourcePathExists(plan.HoldAbs)
	if err != nil {
		return err
	}
	published, err := sourcePathExists(plan.ToAbs)
	if err != nil {
		return err
	}
	target := plan.ToAbs
	if !published {
		if !heldExists || plan.MoveCleanupStarted {
			return ErrSourceMutationDiverged
		}
		if err := requireSourceIdentity(plan.StageAbs, plan.StageIdentity); err != nil {
			return err
		}
		target = filepath.Join(plan.StageAbs, "entry")
	}
	if err := requireSourceIdentity(target, plan.DestinationIdentity); err != nil {
		return err
	}
	// Partial cleanup leaves only the destination available for full validation.
	if err := requireSourceFingerprint(ctx, target, plan.TreeSHA, row.memory); err != nil {
		return err
	}
	if heldExists {
		if err := requireSourceIdentity(plan.HoldAbs, plan.EntryIdentity); err != nil {
			return err
		}
		if !plan.MoveCleanupStarted {
			if err := requireSourceFingerprint(ctx, plan.HoldAbs, plan.TreeSHA, row.memory); err != nil {
				return err
			}
		}
	}
	if !published {
		if err := s.publishSourceStage(ctx, row, plan.ToPath); err != nil {
			return err
		}
	}
	if err := requireSourceIdentity(plan.ToAbs, plan.DestinationIdentity); err != nil {
		return err
	}
	if heldExists {
		if !plan.MoveCleanupStarted {
			plan.MoveCleanupStarted = true
			if err := s.Journal.update(ctx, row); err != nil {
				return err
			}
		}
		heldRel, err := sourceRelativePath(plan.RootPath, plan.HoldAbs)
		if err != nil {
			return err
		}
		if err := fseffect.RemoveTreeGuarded(fseffect.Location{Root: plan.RootPath, Rel: heldRel}, plan.EntryIdentity); err != nil {
			return err
		}
	}
	if plan.StageAbs != "" {
		if err := s.removeSourceStage(plan); err != nil && !os.IsNotExist(err) {
			return &sourceeffect.AppliedError{OperationID: row.ID, Cause: err}
		}
	}
	return nil
}

// SourceMoveIncompleteError keeps an interrupted cross-volume move reviewable.
type SourceMoveIncompleteError struct {
	Cause    error
	HeldPath string
}

func (e *SourceMoveIncompleteError) Error() string {
	return fmt.Sprintf("the move needs recovery; retained source: %s: %v", e.HeldPath, e.Cause)
}
func (e *SourceMoveIncompleteError) Unwrap() error { return e.Cause }

func (s *SourceEffects) publishSourceStage(ctx context.Context, row *sourceMutationRow, to string) error {
	plan := &row.Plan
	entry := filepath.Join(plan.StageAbs, "entry")
	from, err := sourceRelativePath(plan.RootPath, entry)
	if err != nil {
		return err
	}
	if plan.EntryKind == SourceEntryFolder && plan.PublicationMode == 0 {
		info, err := os.Lstat(entry)
		if err != nil {
			return err
		}
		plan.PublicationMode = uint32(info.Mode())
		if err := s.Journal.update(ctx, row); err != nil {
			return err
		}
	}
	if err := s.startSourceEffect(ctx, row); err != nil {
		return err
	}
	if plan.EntryKind == SourceEntryFolder {
		return fseffect.PublishDirectory(plan.RootPath, from, to, plan.DestinationIdentity, os.FileMode(plan.PublicationMode))
	}
	return fseffect.RenameGuarded(plan.RootPath, from, to, plan.DestinationIdentity)
}

// publishAndRemoveStage gives a complete staged entry its name. Once the entry
// has it, a failed sync or cleanup is reported without denying the effect. A
// move between volumes does not use it: it keeps its source until the published
// entry is durable.
func publishAndRemoveStage(ctx context.Context, effects *SourceEffects, row *sourceMutationRow, to string) error {
	err := effects.publishSourceStage(ctx, row, to)
	if err != nil && !publicationCommitted(err) {
		return err
	}
	if err = errors.Join(err, effects.removeSourceStage(&row.Plan)); err != nil {
		return &sourceeffect.AppliedError{OperationID: row.ID, Cause: err}
	}
	return nil
}

// publicationCommitted reports an error that followed a completed rename.
func publicationCommitted(err error) bool {
	var published *fseffect.PublicationError
	return errors.As(err, &published) && published.Publication.Committed()
}

func restoreSourcePublicationMode(plan *sourceMutationPlan) error {
	if plan.PublicationMode == 0 {
		return nil
	}
	entry := plan.ToAbs
	if plan.Kind == "restore" || plan.Kind == "create" {
		entry = plan.AbsPath
	}
	// Another writer may hold the name; its folder keeps its own mode.
	if err := requireSourceIdentity(entry, plan.DestinationIdentity); err != nil {
		if !errors.Is(err, ErrSourceMutationDiverged) && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		entry = filepath.Join(plan.StageAbs, "entry")
		stageExists, statErr := sourcePathExists(entry)
		if statErr != nil {
			return statErr
		}
		if !stageExists {
			return nil
		}
	}
	rel, err := sourceRelativePath(plan.RootPath, entry)
	if err != nil {
		return err
	}
	return fseffect.RestoreDirectoryMode(fseffect.Location{Root: plan.RootPath, Rel: rel}, plan.DestinationIdentity, os.FileMode(plan.PublicationMode))
}
