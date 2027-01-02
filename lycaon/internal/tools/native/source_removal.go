package native

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"syscall"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

func (m agentMutation) removalKind() fseffect.RemovalKind {
	switch {
	case m.IsDir:
		return fseffect.RemoveFolder
	case m.IsLink:
		return fseffect.RemoveLink
	default:
		return fseffect.RemoveFile
	}
}

// Capture the directory before review. A later identity cannot authorize a replacement tree.
func selectedFolder(abs string) (string, error) {
	id, err := fspath.EntryIdentity(abs)
	if err != nil {
		return "", err
	}
	info, err := os.Lstat(abs)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", errMutationSnapshotMoved
	}
	return id, nil
}

func measureAgentRemoval(ctx context.Context, tc tools.ToolContext, target mutationTarget, mutation *agentMutation, display string) error {
	if mutation.IsDir && mutation.RemovalIdentity == "" {
		id, err := selectedFolder(target.Abs)
		if err != nil {
			return err
		}
		mutation.RemovalIdentity = id
	}
	if _, ok := recoverableRemoval(tc, *mutation); !ok {
		return nil
	}
	canMoveAside, err := tc.Source.SourceMutations.CanMoveAside(ctx, target.Location)
	if err != nil {
		return err
	}
	if canMoveAside {
		if mutation.RemovalSnapshot != nil || mutation.Unrecoverable {
			return projectsource.ErrSourceMutationDiverged
		}
		return nil
	}
	snapshot, err := tc.Source.SourceMutations.InspectRemoval(ctx, target.Location, mutation.Memory)
	if err != nil {
		return err
	}
	if err := verifyEntrySnapshot(ctx, target.Location, mutation.BeforeSHA256, mutation.IsDir); err != nil {
		return err
	}
	mutation.RemovalSnapshot, mutation.BeforeSize = &snapshot, snapshot.Bytes
	mutation.Unrecoverable = true
	mutation.MetadataChange, err = permanentRemovalNote(ctx, display, mutation)
	return err
}

func permanentRemovalNote(ctx context.Context, display string, mutation *agentMutation) (string, error) {
	snapshot := mutation.RemovalSnapshot
	return guidance.RenderGuidance(ctx, "utility/source-remove-permanent", map[string]any{"path": display, "size": formatDeleteByteSize(snapshot.Bytes), "files": snapshot.Files, "content_bytes": snapshot.Bytes, "recovery_bytes": snapshot.RecoveryBytes, "recovery_size": formatDeleteByteSize(snapshot.RecoveryBytes), "recovery_known": snapshot.RecoverySizeKnown})
}

// A failed recovery capability is not consent to delete permanently. Recheck
// the selected content, then use the same explicit recovery-loss review.
func reviewUnavailableRemoval(ctx context.Context, tc tools.ToolContext, target mutationTarget, mutation *agentMutation) error {
	before := mutation.RemovalSnapshot
	current, err := tc.Source.SourceMutations.InspectRemoval(ctx, target.Location, mutation.Memory)
	if err != nil {
		return err
	}
	if before != nil {
		if before.Identity != current.Identity || before.TreeSHA != current.TreeSHA || before.Bytes != current.Bytes || before.Files != current.Files || before.RecoveryBytes != current.RecoveryBytes || before.RecoverySizeKnown != current.RecoverySizeKnown {
			return projectsource.ErrSourceMutationDiverged
		}
	} else if err := verifyEntrySnapshot(ctx, target.Location, mutation.BeforeSHA256, mutation.IsDir); err != nil {
		return err
	}
	mutation.RemovalSnapshot, mutation.BeforeSize, mutation.Unrecoverable = &current, current.Bytes, true
	mutation.MetadataChange, err = permanentRemovalNote(ctx, target.Location.Rel, mutation)
	if err != nil {
		return err
	}
	return reviewAgentMutation(ctx, tc, *mutation, target.Location, fseffect.Location{}, true)
}

func removeAgentTreeWithDrafts(ctx context.Context, tc tools.ToolContext, target mutationTarget, display string, summary deleteTreeSummary, memory *toolcontract.ProgramMemory, afterReview func() error) error {
	mutation := agentMutation{Memory: memory, Inside: target.Inside, Op: api.SourceChangeOpDelete, AbsPath: target.Abs, MovedToAbsPath: target.MovedTo, BeforeSize: summary.bytes, IsDir: true, Recursive: true, RemovalIdentity: summary.identity}
	if summary.identity == "" {
		return errMutationSnapshotMoved
	}
	if err := measureAgentRemoval(ctx, tc, target, &mutation, display); err != nil {
		return err
	}
	reportMutationIntent(tc, mutation, target.Location, fseffect.Location{}, api.AgentIntentOperationDelete)
	if err := reviewAgentMutation(ctx, tc, mutation, target.Location, fseffect.Location{}, mutation.Unrecoverable); err != nil {
		return err
	}
	// Content measurement does not grant per-entry write authority.
	reviewed, err := summary.review(ctx, tc, memory)
	if err != nil {
		return err
	}
	if afterReview != nil {
		if err := afterReview(); err != nil {
			return err
		}
	}
	mutation.ReviewedFiles = reviewed
	if err := discardAgentEntry(ctx, tc, target, mutation); err != nil {
		return err
	}
	tc.RemovedPath(target.Abs)
	return nil
}

// Child instruction changes use the same preimage review as scalar removal;
// the eventual tree move remains one journal and recovery operation.
func reviewAgentTreePolicyRemoval(ctx context.Context, tc tools.ToolContext, target projectpaths.Resolved, memory *toolcontract.ProgramMemory) (sourceeffect.ReviewedFile, error) {
	before, err := captureRemovedEntry(ctx, target.EffectLocation(), memory, true)
	if err != nil {
		return sourceeffect.ReviewedFile{}, err
	}
	if before.release != nil {
		defer before.release()
	}
	release, err := memory.ReserveProgramState(ctx, int64(16<<10)+6*int64(len(before.content))+8*int64(len(target.Abs)))
	if err != nil {
		return sourceeffect.ReviewedFile{}, err
	}
	defer release()
	working, err := memory.Reserve(ctx, 36<<10)
	if err != nil {
		return sourceeffect.ReviewedFile{}, err
	}
	defer working()
	mutation := agentMutation{Memory: memory, Op: api.SourceChangeOpDelete, AbsPath: target.Abs, Before: before.content, BeforeSHA256: before.sha256, BeforeSize: before.size, IsDir: before.isDir}
	if err := reviewAgentMutation(ctx, tc, mutation, target.EffectLocation(), fseffect.Location{}, false); err != nil {
		return sourceeffect.ReviewedFile{}, err
	}
	return sourceeffect.ReviewedFile{Rel: target.ScopeRel, SHA256: before.sha256}, nil
}

func formatDeleteByteSize(bytes int64) string {
	switch {
	case bytes >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(bytes)/float64(1<<30))
	case bytes >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(bytes)/float64(1<<20))
	case bytes >= 1<<10:
		return fmt.Sprintf("%.1f KiB", float64(bytes)/float64(1<<10))
	default:
		return fmt.Sprintf("%d B", bytes)
	}
}

func removeAgentPath(ctx context.Context, tctx tools.ToolContext, target mutationTarget, kind fseffect.RemovalKind, base string, memory *toolcontract.ProgramMemory, onRemoved func(agentFileEvidence)) error {
	return removeAgentPathWithExpected(ctx, tctx, target, kind, base, memory, nil, false, nil, nil, onRemoved)
}

func removeAgentPathDraft(ctx context.Context, tctx tools.ToolContext, target mutationTarget, kind fseffect.RemovalKind, memory *toolcontract.ProgramMemory, expected *toolcontract.ExecutionRevision, expectedLink bool, draft *agentFileEvidence, beforeRemove func() (agentFileEvidence, error)) error {
	return removeAgentPathWithExpected(ctx, tctx, target, kind, "", memory, expected, expectedLink, draft, beforeRemove, nil)
}

func removeAgentPathWithExpected(ctx context.Context, tctx tools.ToolContext, target mutationTarget, kind fseffect.RemovalKind, base string, memory *toolcontract.ProgramMemory, expected *toolcontract.ExecutionRevision, expectedLink bool, draft *agentFileEvidence, beforeRemove func() (agentFileEvidence, error), onRemoved func(agentFileEvidence)) error {
	display := ""
	if expected != nil {
		display = expected.Path
	}
	if display == "" {
		display = filepath.ToSlash(target.Location.Rel)
	}
	var (
		before agentFileEvidence
		err    error
	)
	if draft != nil {
		before = *draft
	} else {
		before, err = captureRemovedEntry(ctx, target.Location, memory, true)
		if err != nil {
			if expected != nil && os.IsNotExist(err) {
				return &ExecutionRevisionConflict{Path: display, Pinned: *expected, Cause: err}
			}
			return err
		}
		if before.release != nil {
			defer before.release()
		}
		if expected != nil {
			if before.isDir || before.isLink != expectedLink || before.sha256 != expected.ContentSHA256 || before.size != expected.ContentBytes {
				return &ExecutionRevisionConflict{
					Path:    display,
					Pinned:  *expected,
					Current: currentDiskRevision(expected.Role, expected.RootID, expected.Path, before.sha256, before.size),
				}
			}
		}
	}
	mutation := agentMutation{Memory: memory, Begin: target.Begin, Op: api.SourceChangeOpDelete, AbsPath: target.Abs, MovedToAbsPath: target.MovedTo,
		Before: before.content, BeforeSHA256: before.sha256, BeforeSize: before.size, BeforeFromDraft: draft != nil, IsDir: before.isDir, IsLink: before.isLink}
	if draft == nil && kind != 0 {
		if !before.exists || mutation.removalKind() != kind || (base != "" && base != before.sha256) {
			if kind == fseffect.RemoveFolder {
				return syscall.ENOTDIR
			}
			return errMutationSnapshotMoved
		}
	}
	if draft == nil {
		if err := measureAgentRemoval(ctx, tctx, target, &mutation, target.Location.Rel); err != nil {
			return err
		}
	}

	reportMutationIntent(tctx, mutation, target.Location, fseffect.Location{}, api.AgentIntentOperationDelete)
	if err := reviewAgentMutation(ctx, tctx, mutation, target.Location, fseffect.Location{}, mutation.Unrecoverable); err != nil {
		return err
	}
	if beforeRemove != nil {
		saved, saveErr := beforeRemove()
		if saveErr != nil {
			return saveErr
		}
		if saved.release != nil {
			defer saved.release()
		}
		before = saved
		mutation.Before, mutation.BeforeSHA256, mutation.BeforeSize, mutation.BeforeFromDraft = saved.content, saved.sha256, saved.size, false
		if err := measureAgentRemoval(ctx, tctx, target, &mutation, target.Location.Rel); err != nil {
			return err
		}
		if mutation.Unrecoverable {
			if err := reviewAgentMutation(ctx, tctx, mutation, target.Location, fseffect.Location{}, true); err != nil {
				return err
			}
		}
	}
	if err := discardAgentEntry(ctx, tctx, target, mutation); err != nil {
		return err
	}
	tctx.RemovedPath(target.Abs)
	if onRemoved != nil {
		onRemoved(before)
	}
	return nil
}

// prepareRemoval describes the removal of one entry. The caller releases the
// evidence, also after an error.
func prepareRemoval(ctx context.Context, tctx tools.ToolContext, target mutationTarget, memory *toolcontract.ProgramMemory) (agentMutation, agentFileEvidence, error) {
	before, err := captureRemovedEntry(ctx, target.Location, memory, true)
	if err != nil {
		return agentMutation{}, agentFileEvidence{}, err
	}
	mutation := agentMutation{Memory: memory, Begin: target.Begin, Op: api.SourceChangeOpDelete, AbsPath: target.Abs,
		Before: before.content, BeforeSHA256: before.sha256, BeforeSize: before.size, IsDir: before.isDir, IsLink: before.isLink}
	if !before.exists {
		return mutation, before, nil
	}
	return mutation, before, measureAgentRemoval(ctx, tctx, target, &mutation, target.Location.Rel)
}

// discardAgentEntry uses the attached root's reviewed recovery plan;
// outside attached roots it removes the entry through the scoped effect door.
func discardAgentEntry(ctx context.Context, tctx tools.ToolContext, target mutationTarget, mutation agentMutation) error {
	if (mutation.IsDir && mutation.RemovalIdentity == "") || (!mutation.IsDir && mutation.BeforeSHA256 == "") {
		return errMutationSnapshotMoved
	}
	if removal, ok := recoverableRemoval(tctx, mutation); ok {
		if err := checkAgentMutationPolicies(ctx, tctx, mutation); err != nil {
			return err
		}
		mutation.begin()
		operationID, err := tctx.Source.SourceMutations.RemoveEntry(ctx, removal)
		if tctx.Effects.Out != nil && operationID != "" {
			tctx.Effects.Out.OwnerRef = operationID
		}
		var unavailable *sourceeffect.RecoveryUnavailableError
		if !mutation.Unrecoverable && errors.As(err, &unavailable) {
			if reviewErr := reviewUnavailableRemoval(ctx, tctx, target, &mutation); reviewErr != nil {
				return reviewErr
			}
			removal, _ = recoverableRemoval(tctx, mutation)
			if err := checkAgentMutationPolicies(ctx, tctx, mutation); err != nil {
				return err
			}
			operationID, err = tctx.Source.SourceMutations.RemoveEntry(ctx, removal)
		}
		if tctx.Effects.Out != nil && operationID != "" {
			tctx.Effects.Out.OwnerRef = operationID
		}
		if err == nil {
			recordAgentMutationPaths(context.WithoutCancel(ctx), tctx, mutation)
		}
		return err
	}
	journal, err := prepareAgentMutation(ctx, tctx, mutation, target.Location, fseffect.Location{}, false)
	if err != nil {
		return err
	}
	if mutation.Recursive {
		return applyPreparedAgentMutation(ctx, tctx, mutation, journal, func() (writeOutcome, error) {
			return entryOutcome(fseffect.RemoveTreeGuarded(target.Location, mutation.RemovalIdentity))
		})
	}
	if mutation.IsDir {
		return applyPreparedAgentMutation(ctx, tctx, mutation, journal, func() (writeOutcome, error) {
			return entryOutcome(removeEmptyFolderGuarded(target.Location, mutation.RemovalIdentity))
		})
	}
	remove := fseffect.RemoveRequest{Kind: mutation.removalKind(), Location: target.Location}
	if mutation.IsLink {
		remove.LinkSHA256 = mutation.BeforeSHA256
	} else if mutation.BeforeSHA256 != "" {
		remove.BeforeCommit = func(current fseffect.Target) error {
			f, openErr := current.Open()
			if openErr != nil {
				return openErr
			}
			defer func() { _ = f.Close() }()
			h := sha256.New()
			if _, copyErr := io.Copy(h, f); copyErr != nil {
				return copyErr
			}
			if hex.EncodeToString(h.Sum(nil)) != mutation.BeforeSHA256 {
				return fmt.Errorf("remove conflict: path changed after inspection")
			}
			return nil
		}
	}
	return applyPreparedAgentMutation(ctx, tctx, mutation, journal, func() (writeOutcome, error) {
		return publicationOutcome(fseffect.Remove(remove))
	})
}

// removeEmptyFolderGuarded removes an empty directory only if it still has the
// reviewed identity and no children have appeared since inspection.
func removeEmptyFolderGuarded(loc fseffect.Location, expected string) error {
	info, err := os.Lstat(filepath.Join(loc.Root, loc.Rel))
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return syscall.ENOTDIR
	}
	return fseffect.TreeRemoval{
		Entries: map[string]fseffect.TreeEntry{
			".": {Rel: ".", Kind: "dir", Mode: info.Mode().Perm()},
		},
	}.Remove(loc, expected)
}

// captureRemovedEntry reads the entry itself, including literal link text.
func captureRemovedEntry(ctx context.Context, loc fseffect.Location, memory *toolcontract.ProgramMemory, retainBody bool) (agentFileEvidence, error) {

	info, err := os.Lstat(filepath.Join(loc.Root, loc.Rel))
	if os.IsNotExist(err) {
		return agentFileEvidence{}, nil
	}
	if err != nil {
		return agentFileEvidence{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		root, openErr := os.OpenRoot(loc.Root)
		if openErr != nil {
			return agentFileEvidence{}, openErr
		}
		defer func() { _ = root.Close() }()
		target, readErr := root.Readlink(loc.Rel)
		if readErr != nil {
			return agentFileEvidence{}, readErr
		}
		content := []byte(target)
		return agentFileEvidence{exists: true, isLink: true, content: content, sha256: textfile.SHA256(content), size: int64(len(content))}, nil
	}
	return captureAgentFileAt(loc, ctx, memory, retainBody)
}

// Recovery snapshots cover removals in attached roots on durable branches.
func recoverableRemoval(tctx tools.ToolContext, m agentMutation) (sourceeffect.Removal, bool) {
	if tctx.Source.SourceMutations == nil {
		return sourceeffect.Removal{}, false
	}
	in, change, ok := agentCommitInputs(tctx, m)
	if !ok || in.BranchID.IsWorker() {
		return sourceeffect.Removal{}, false
	}
	root, _, located := tctx.SourceLocation(m.AbsPath)
	if !located {
		return sourceeffect.Removal{}, false
	}
	return sourceeffect.Removal{
		Memory:           m.Memory,
		Record:           in,
		Change:           change,
		RootPath:         root.Path,
		ReviewedKind:     m.removalKind(),
		ReviewedIdentity: m.RemovalIdentity,
		ReviewedSHA256:   m.BeforeSHA256,
		ReviewedFiles:    m.ReviewedFiles,
		Recursive:        m.Recursive,
		Unrecoverable:    m.Unrecoverable,
		ReviewedSnapshot: m.RemovalSnapshot,
	}, true
}
