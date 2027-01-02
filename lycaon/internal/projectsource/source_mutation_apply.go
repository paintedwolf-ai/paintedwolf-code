package projectsource

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
)

func isSourceDivergence(err error) bool {
	return errors.Is(err, ErrSourceWriteConflict) || errors.Is(err, ErrSourceExists) ||
		errors.Is(err, ErrSourceNotFound) || errors.Is(err, ErrSourceMutationDiverged)
}

func applySourceMutation(ctx context.Context, plan *sourceMutationPlan) error {
	switch plan.Kind {
	case "write":
		return applyProjectSourceWrite(ctx, &sourceWritePlan{Result: SourceWriteResult{
			Path: plan.Path, RootID: plan.RootID, AbsPath: plan.AbsPath, SizeBytes: int64(len(plan.After)),
			SHA256: plan.AfterSHA, Before: plan.Before, After: plan.After, Changed: plan.Changed,
		}, BaseSHA256: plan.BaseSHA256, RootPath: plan.RootPath, OutsideParentIdentity: plan.OutsideParentIdentity})
	case "rename":
		return applySourceRename(plan)
	case "batch_write":
		return applySourceBatchWrite(ctx, plan)
	default:
		return fmt.Errorf("unknown source mutation kind %q", plan.Kind)
	}
}

func verifySourceMutationApplied(ctx context.Context, plan *sourceMutationPlan, memory sourceeffect.Memory) error {
	if plan == nil || !plan.Changed {
		return nil
	}
	switch plan.Kind {
	case "write":
		matched, err := planMatchesAfterDigest(ctx, plan)
		if err != nil {
			return err
		}
		if !matched {
			return ErrSourceMutationDiverged
		}
		return nil
	case "batch_write":
		for i := range plan.Writes {
			if err := verifySourceMutationApplied(ctx, &plan.Writes[i], memory); err != nil {
				return fmt.Errorf("verify batch write %s: %w", plan.Writes[i].Path, err)
			}
		}
		return nil
	case "create":
		info, err := os.Lstat(plan.AbsPath)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return ErrSourceMutationDiverged
			}
			return err
		}
		// Rows applied by earlier releases recorded no identity.
		if plan.DestinationIdentity != "" {
			if err := requireSourceIdentity(plan.AbsPath, plan.DestinationIdentity); err != nil {
				return err
			}
		}
		if plan.EntryKind == SourceEntryFolder && info.IsDir() {
			entries, readErr := os.ReadDir(plan.AbsPath)
			if readErr != nil {
				return readErr
			}
			if len(entries) == 0 {
				return nil
			}
		}
		if plan.EntryKind == SourceEntryFile && info.Mode().IsRegular() {
			matched, readErr := planMatchesAfterDigest(ctx, plan)
			if readErr != nil {
				return readErr
			}
			if matched {
				return nil
			}
		}
		return ErrSourceMutationDiverged
	case "rename":
		toExists, err := sourcePathExists(plan.ToAbs)
		if err != nil {
			return err
		}
		if !toExists {
			return ErrSourceMutationDiverged
		}
		fromExists, err := sourcePathExists(plan.FromAbs)
		if err != nil {
			return err
		}
		if fromExists {
			idErr := requireSourceIdentity(plan.FromAbs, plan.EntryIdentity)
			if idErr == nil {
				return ErrSourceMutationDiverged
			}
			if !errors.Is(idErr, ErrSourceMutationDiverged) && !errors.Is(idErr, os.ErrNotExist) {
				return idErr
			}
		}
		identity := plan.EntryIdentity
		if plan.CrossVolume {
			identity = plan.DestinationIdentity
		}
		return requireSourceIdentity(plan.ToAbs, identity)
	case "copy":
		toExists, err := sourcePathExists(plan.ToAbs)
		if err != nil {
			return err
		}
		if !toExists {
			return ErrSourceMutationDiverged
		}
		if err := requireSourceIdentity(plan.ToAbs, plan.DestinationIdentity); err != nil {
			return err
		}
		return requireSourceFingerprint(ctx, plan.ToAbs, plan.TreeSHA, memory)
	case "delete":
		if !plan.DeleteStarted {
			return ErrSourceMutationDiverged
		}
		return nil
	case "restore":
		if plan.NativeTrash != nil {
			err := requireSourceIdentity(plan.AbsPath, plan.DestinationIdentity)
			if usesRecoveryMove(plan) && os.IsNotExist(err) {
				return ErrSourceMutationDiverged
			}
			return err
		}
		if err := requireSourceIdentity(plan.AbsPath, plan.DestinationIdentity); err != nil {
			return err
		}
		return requireSourceFingerprint(ctx, plan.AbsPath, plan.TreeSHA, memory)
	default:
		return fmt.Errorf("verify unknown source mutation kind %q", plan.Kind)
	}
}

func applySourceBatchWrite(ctx context.Context, plan *sourceMutationPlan) error {
	applied := make([]int, 0, len(plan.Writes))
	for i := range plan.Writes {
		write := &plan.Writes[i]
		if !write.Changed {
			continue
		}
		wasApplied, checkErr := planMatchesAfterDigest(ctx, write)
		if checkErr != nil {
			return errors.Join(checkErr, rollbackSourceBatch(ctx, plan, applied))
		}
		if err := applySourceMutation(ctx, write); err != nil {
			return errors.Join(err, rollbackSourceBatch(ctx, plan, applied))
		}
		if !wasApplied {
			applied = append(applied, i)
		}
	}
	return nil
}

func rollbackSourceBatch(ctx context.Context, plan *sourceMutationPlan, applied []int) error {
	rollbackCtx := context.WithoutCancel(ctx)
	var rollbackErr error
	for i := len(applied) - 1; i >= 0; i-- {
		write := plan.Writes[applied[i]]
		rollback := sourceWritePlan{Result: SourceWriteResult{
			Path: write.Path, RootID: write.RootID, AbsPath: write.AbsPath,
			SizeBytes: int64(len(write.Before)), SHA256: write.BaseSHA256,
			Before: write.After, After: write.Before, Changed: true,
		}, BaseSHA256: write.AfterSHA, RootPath: write.RootPath, OutsideParentIdentity: write.OutsideParentIdentity}
		if err := applyProjectSourceWrite(rollbackCtx, &rollback); err != nil {
			rollbackErr = errors.Join(rollbackErr, fmt.Errorf("rollback %s: %w", write.Path, err))
		}
	}
	return rollbackErr
}

// applySourceCreate publishes a new entry built in a private stage. Its journaled
// identity is the only proof that an entry at the path is this operation's own.
func applySourceCreate(ctx context.Context, effects *SourceEffects, row *sourceMutationRow) error {
	plan := &row.Plan
	switch _, err := os.Lstat(plan.AbsPath); {
	case err == nil:
		if plan.DestinationIdentity == "" {
			return ErrSourceExists
		}
		err := verifySourceMutationApplied(ctx, plan, row.memory)
		if errors.Is(err, ErrSourceMutationDiverged) {
			return ErrSourceExists
		}
		return err
	case !os.IsNotExist(err):
		return err
	case row.Status == SourceMutationFileApplied:
		// The created entry was removed afterwards; that removal stands.
		return ErrSourceMutationDiverged
	}
	stage, err := effects.openSourceStage(ctx, row, plan.AbsPath)
	if err != nil {
		return err
	}
	if err := stage.Close(); err != nil {
		return err
	}
	entry := fseffect.Location{Root: plan.StageAbs, Rel: "entry"}
	if plan.EntryKind == SourceEntryFolder {
		_, err = fseffect.MkdirAll(entry, sourceCreateDirMode)
	} else {
		_, err = fseffect.CreateExclusive(fseffect.ReplaceRequest{Location: entry, Source: bytes.NewReader(plan.After), Mode: sourceCreateFileMode})
	}
	if err != nil {
		return err
	}
	staged := filepath.Join(plan.StageAbs, "entry")
	if plan.DestinationIdentity, err = fspath.EntryIdentity(staged); err != nil {
		return err
	}
	err = publishAndRemoveStage(ctx, effects, row, filepath.FromSlash(plan.Path))
	if err == nil {
		return nil
	}
	stagedExists, statErr := sourcePathExists(staged)
	if statErr != nil {
		return errors.Join(err, statErr)
	}
	if !stagedExists {
		return err
	}
	if errors.Is(err, os.ErrExist) {
		err = ErrSourceExists
	}
	plan.DestinationIdentity = ""
	return errors.Join(err, clearSourceStage(plan))
}

func applySourceRename(plan *sourceMutationPlan) error {
	fromExists, err := sourcePathExists(plan.FromAbs)
	if err != nil {
		return err
	}
	toExists, err := sourcePathExists(plan.ToAbs)
	if err != nil {
		return err
	}
	if toExists {
		sameFrom := false
		if fromExists {
			idErr := requireSourceIdentity(plan.FromAbs, plan.EntryIdentity)
			if idErr == nil {
				sameFrom = true
			} else if !errors.Is(idErr, ErrSourceMutationDiverged) && !errors.Is(idErr, os.ErrNotExist) {
				return idErr
			}
		}
		if !sameFrom {
			return requireSourceIdentity(plan.ToAbs, plan.EntryIdentity)
		}
	}
	if !fromExists || toExists {
		return ErrSourceMutationDiverged
	}
	if err := requireSourceIdentity(plan.FromAbs, plan.EntryIdentity); err != nil {
		return err
	}
	return fseffect.RenameGuarded(plan.RootPath, filepath.FromSlash(plan.FromPath), filepath.FromSlash(plan.ToPath), plan.EntryIdentity)
}

func requireSourceIdentity(path, want string) error {
	got, err := fspath.EntryIdentity(path)
	if err != nil {
		return err
	}
	if !fspath.SameEntryAcrossRestart(want, got) {
		return ErrSourceMutationDiverged
	}
	return nil
}

func requireSourceFingerprint(ctx context.Context, path, want string, memory sourceeffect.Memory) error {
	got, _, err := sourceTreeFingerprint(ctx, path, memory)
	if err != nil {
		return err
	}
	if got != want {
		return ErrSourceMutationDiverged
	}
	return nil
}

func sourcePathExists(path string) (bool, error) {
	_, err := os.Lstat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}
