package native

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func (d *PythonMutationDoor) applyStagingFile(root pythondocuments.HostRootConfig, req pythondocuments.PublishWriteRequest) (pythondocuments.PublishResult, error) {
	target := d.mutationTargetFor(root, req.Target.RelPath)
	mode := os.FileMode(0o644)
	if m := newFileMode(req.Mode); m != nil {
		mode = *m
	}
	var conflict *pythonruntime.RevisionConflict
	staged, err := stageInternalStagingFile(fseffect.ReplaceRequest{
		Location:     target.Location,
		Source:       bytes.NewReader(req.Bytes),
		Mode:         mode,
		PreserveMode: !req.Create,
		BeforeCommit: func(current fseffect.Target, _ fseffect.Result) error {
			if c := checkHeldTargetRevision(current, req.Target, req.BaseRevision); c != nil {
				conflict = c
				return &pythondocuments.RevisionConflictError{Conflict: *c}
			}
			return nil
		},
	})
	if err != nil {
		if staged.Publication.Committed() {
			sha := staged.SHA256
			if sha == "" {
				sha = pythondocuments.SHA256Hex(req.Bytes)
			}
			backingID, modNano, hasMod := observeBackingMeta(target.Abs)
			return pythondocuments.PublishResult{
				Outcome: pythondocuments.PublishOutcomeChanged,
				CommittedRevision: pythondocuments.DocumentRevision{
					RootID:           req.Target.RootID,
					Branch:           req.Target.Branch,
					DocumentRevision: "disk:" + sha,
					DiskSHA256:       sha,
					BackingIdentity:  backingID,
					ModTimeUnixNano:  modNano,
					HasModTime:       hasMod,
				},
				BytesWritten: int64(len(req.Bytes)),
				Conflict:     conflict,
			}, err
		}
		outcome := pythondocuments.PublishOutcomeUnknown
		if staged.Publication == fseffect.PublicationNotCommitted {
			outcome = pythondocuments.PublishOutcomeNotChanged
		}
		return pythondocuments.PublishResult{Outcome: outcome, Conflict: conflict}, err
	}
	backingID, modNano, hasMod := observeBackingMeta(target.Abs)
	return pythondocuments.PublishResult{
		Outcome: pythondocuments.PublishOutcomeChanged,
		CommittedRevision: pythondocuments.DocumentRevision{
			RootID:           req.Target.RootID,
			Branch:           req.Target.Branch,
			DocumentRevision: "disk:" + staged.SHA256,
			DiskSHA256:       staged.SHA256,
			BackingIdentity:  backingID,
			ModTimeUnixNano:  modNano,
			HasModTime:       hasMod,
		},
		BytesWritten: staged.Bytes,
	}, nil
}

func (d *PythonMutationDoor) removeStagingPath(root pythondocuments.HostRootConfig, req pythondocuments.PublishDeleteRequest) (pythondocuments.PublishResult, error) {
	if req.StagingKind == pythondocuments.StagingOriginal {
		return pythondocuments.PublishResult{Outcome: pythondocuments.PublishOutcomeNotChanged}, fmt.Errorf("refusing to remove original staging entry %s", req.Target.RelPath)
	}
	if c := checkLocationRevision(root.Dir, req.Target, req.BaseRevision); c != nil {
		return pythondocuments.PublishResult{Outcome: pythondocuments.PublishOutcomeNotChanged, Conflict: c}, &pythondocuments.RevisionConflictError{Conflict: *c}
	}
	target := d.mutationTargetFor(root, req.Target.RelPath)
	if err := removeInternalStagingFile(target.Location); err != nil {
		return pythondocuments.PublishResult{Outcome: errorPublishOutcome(err)}, err
	}
	return pythondocuments.PublishResult{
		Outcome: pythondocuments.PublishOutcomeChanged,
		CommittedRevision: pythondocuments.DocumentRevision{
			RootID: req.Target.RootID,
			Branch: req.Target.Branch,
			Absent: true,
		},
	}, nil
}

func (d *PythonMutationDoor) reviewCycleMovePair(ctx context.Context, root pythondocuments.HostRootConfig, pair pythondocuments.PublishMovePair) error {
	pairFrom := d.mutationTargetFor(root, pair.Source.RelPath)
	pairTo := d.mutationTargetFor(root, pair.Target.RelPath)
	after, err := captureAgentFileAt(pairFrom.Location, ctx, nil, true)
	if err != nil {
		return err
	}
	if after.release != nil {
		defer after.release()
	}
	before, err := captureRemovedEntry(ctx, pairTo.Location, nil, true)
	if err != nil {
		return err
	}
	if before.release != nil {
		defer before.release()
	}
	mutation := agentMutation{
		Op:           api.SourceChangeOpRename,
		AbsPath:      pairTo.Abs,
		FromAbsPath:  pairFrom.Abs,
		Before:       before.content,
		BeforeSHA256: before.sha256,
		BeforeSize:   before.size,
		After:        after.content,
		AfterSHA256:  after.sha256,
		AfterSize:    after.size,
		IsDir:        after.isDir,
		BeforeIsDir:  before.isDir,
	}
	return reviewAgentMutation(ctx, d.tctx, mutation, pairTo.Location, pairFrom.Location, false)
}

func (d *PythonMutationDoor) renameStagingPath(ctx context.Context, root pythondocuments.HostRootConfig, req pythondocuments.PublishMoveRequest) (pythondocuments.PublishResult, error) {
	// Review every real source-to-target move in a cyclic relocation before
	// moving the first entry to its temporary staging path, so a refusal
	// leaves every original path untouched on disk.
	for _, pair := range req.CycleReviewMoves {
		if err := d.reviewCycleMovePair(ctx, root, pair); err != nil {
			return pythondocuments.PublishResult{Outcome: pythondocuments.PublishOutcomeNotChanged}, err
		}
	}
	from := d.mutationTargetFor(root, req.Source.RelPath)
	to := d.mutationTargetFor(root, req.Target.RelPath)
	identity := req.SourceBaseRevision.EntryIdentity
	if identity == "" {
		var err error
		identity, err = fspath.EntryIdentity(from.Abs)
		if err != nil {
			return pythondocuments.PublishResult{Outcome: pythondocuments.PublishOutcomeNotChanged}, err
		}
	}
	if err := fseffect.RelocateGuarded(from.Location, to.Location, identity); err != nil {
		return pythondocuments.PublishResult{Outcome: errorPublishOutcome(err)}, err
	}
	return movedPublishResult(req.Target, to, req.SourceBaseRevision.DiskSHA256)
}

func renameAgentEntryWithLogicalSource(ctx context.Context, tctx tools.ToolContext, from, to, logicalFrom mutationTarget, expectedIdentity string) error {
	identity := expectedIdentity
	if identity == "" {
		var err error
		identity, err = fspath.EntryIdentity(from.Abs)
		if err != nil {
			return err
		}
	}
	after, err := captureAgentFileAt(from.Location, ctx, nil, true)
	if err != nil {
		return err
	}
	if after.release != nil {
		defer after.release()
	}
	before, err := captureRemovedEntry(ctx, to.Location, nil, true)
	if err != nil {
		return err
	}
	if before.release != nil {
		defer before.release()
	}
	mutation := agentMutation{
		Op:           api.SourceChangeOpRename,
		AbsPath:      to.Abs,
		FromAbsPath:  logicalFrom.Abs,
		Before:       before.content,
		BeforeSHA256: before.sha256,
		BeforeSize:   before.size,
		After:        after.content,
		AfterSHA256:  after.sha256,
		AfterSize:    after.size,
		IsDir:        after.isDir,
		BeforeIsDir:  before.isDir,
	}
	reportMutationIntent(tctx, mutation, to.Location, logicalFrom.Location, api.AgentIntentOperationMove)
	if err := reviewAgentMutation(ctx, tctx, mutation, to.Location, from.Location, false); err != nil {
		return err
	}
	journal, err := prepareAgentMutation(ctx, tctx, mutation, to.Location, from.Location, false)
	if err != nil {
		return err
	}
	return applyPreparedAgentMutation(ctx, tctx, mutation, journal, func() error {
		return fseffect.RelocateGuarded(from.Location, to.Location, identity)
	})
}

func checkSymlinkLocationRevision(
	abs string,
	target pythonruntime.CanonicalTarget,
	base pythondocuments.DocumentRevision,
) *pythonruntime.RevisionConflict {
	linkTarget, err := os.Readlink(abs)
	if err != nil {
		return &pythonruntime.RevisionConflict{
			Target:           target,
			ExpectedRevision: base.Identity(),
			ActualRevision:   fmt.Sprintf("readlink-error:%v", err),
		}
	}
	actualSHA := pythondocuments.SHA256Hex([]byte(linkTarget))
	if actualSHA != base.DiskSHA256 {
		return &pythonruntime.RevisionConflict{
			Target:           target,
			ExpectedRevision: base.Identity(),
			ActualRevision:   "rev=symlink:" + actualSHA + "|sha256=" + actualSHA,
		}
	}
	return nil
}

func movedPublishResult(target pythonruntime.CanonicalTarget, to mutationTarget, fallbackSHA string) (pythondocuments.PublishResult, error) {
	backingID, modNano, hasMod := observeBackingMeta(to.Abs)
	entryID, _ := fspath.EntryIdentity(to.Abs)
	if info, statErr := os.Lstat(to.Abs); statErr == nil {
		if info.IsDir() {
			return pythondocuments.PublishResult{
				Outcome: pythondocuments.PublishOutcomeChanged,
				CommittedRevision: pythondocuments.DocumentRevision{
					RootID:           target.RootID,
					Branch:           target.Branch,
					DocumentID:       target.DocumentID,
					DocumentRevision: "dir:moved",
					BackingIdentity:  backingID,
					EntryIdentity:    entryID,
					ModTimeUnixNano:  modNano,
					HasModTime:       hasMod,
				},
			}, nil
		}
		if info.Mode()&os.ModeSymlink != 0 {
			sha := fallbackSHA
			if linkTarget, err := os.Readlink(to.Abs); err == nil {
				sha = pythondocuments.SHA256Hex([]byte(linkTarget))
			}
			return pythondocuments.PublishResult{
				Outcome: pythondocuments.PublishOutcomeChanged,
				CommittedRevision: pythondocuments.DocumentRevision{
					RootID:           target.RootID,
					Branch:           target.Branch,
					DocumentID:       target.DocumentID,
					DocumentRevision: "symlink:" + sha,
					DiskSHA256:       sha,
					BackingIdentity:  backingID,
					EntryIdentity:    entryID,
					ModTimeUnixNano:  modNano,
					HasModTime:       hasMod,
				},
			}, nil
		}
	}
	// The move has already landed on disk; post-rename reading is an optional
	// addition and never turns a landed move into a failure without a revision.
	sha := fallbackSHA
	if f, err := fseffect.OpenRead(to.Location); err == nil {
		if data, readErr := io.ReadAll(f); readErr == nil {
			sha = pythondocuments.SHA256Hex(data)
		}
		_ = f.Close()
	}
	return pythondocuments.PublishResult{
		Outcome: pythondocuments.PublishOutcomeChanged,
		CommittedRevision: pythondocuments.DocumentRevision{
			RootID:           target.RootID,
			Branch:           target.Branch,
			DocumentID:       target.DocumentID,
			DocumentRevision: "disk:" + sha,
			DiskSHA256:       sha,
			BackingIdentity:  backingID,
			EntryIdentity:    entryID,
			ModTimeUnixNano:  modNano,
			HasModTime:       hasMod,
		},
		BytesWritten: 0,
	}, nil
}
