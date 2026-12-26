package native

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// PythonMutationDoor adapts pythondocuments.MutationDoor onto Painted Wolf's
// single apply-and-record source mutation door in source_write.go
// (applyAgentStream, removeAgentPath, renameAgentEntry, mkdirAgentPath).
type PythonMutationDoor struct {
	tctx  tools.ToolContext
	roots map[pythonRootKey]pythondocuments.HostRootConfig
}

type pythonRootKey struct {
	id     string
	branch string
}

var _ pythondocuments.MutationDoor = (*PythonMutationDoor)(nil)

// NewPythonMutationDoor constructs a MutationDoor that routes all Portable
// Python workspace publications through the single attributed source_write.go
// mutation door under tctx.
func NewPythonMutationDoor(tctx tools.ToolContext, roots []pythondocuments.HostRootConfig) *PythonMutationDoor {
	m := make(map[pythonRootKey]pythondocuments.HostRootConfig, len(roots))
	for _, r := range roots {
		r.Dir = filepath.Clean(r.Dir)
		m[pythonRootKey{id: r.ID, branch: r.Branch}] = r
	}
	return &PythonMutationDoor{
		tctx:  tctx,
		roots: m,
	}
}

func (d *PythonMutationDoor) rootFor(target pythonruntime.CanonicalTarget) (pythondocuments.HostRootConfig, error) {
	r, ok := d.roots[pythonRootKey{id: target.RootID, branch: target.Branch}]
	if !ok {
		return pythondocuments.HostRootConfig{}, pythonruntime.ErrnoENOENT
	}
	if r.ReadOnly {
		return pythondocuments.HostRootConfig{}, pythonruntime.ErrnoEROFS
	}
	return r, nil
}

func (d *PythonMutationDoor) mutationTargetFor(root pythondocuments.HostRootConfig, relPath string) mutationTarget {
	rel := filepath.FromSlash(relPath)
	return mutationTarget{
		Abs:      filepath.Join(root.Dir, rel),
		Location: fseffect.Location{Root: root.Dir, Rel: rel},
	}
}

// ApplyFile publishes a create or write through stageAgentStream/Commit with
// held-descriptor base-revision precondition verification and records landed
// text edits on the invocation output.
func (d *PythonMutationDoor) ApplyFile(ctx context.Context, req pythondocuments.PublishWriteRequest) (pythondocuments.PublishResult, error) {
	root, err := d.rootFor(req.Target)
	if err != nil {
		return pythondocuments.PublishResult{Outcome: pythondocuments.PublishOutcomeNotChanged}, err
	}
	if req.InternalStaging {
		return d.applyStagingFile(root, req)
	}
	target := d.mutationTargetFor(root, req.Target.RelPath)
	var conflict *pythonruntime.RevisionConflict
	stage, _, err := stageAgentStream(ctx, d.tctx, agentStreamRequest{
		Mode:        newFileMode(req.Mode),
		Target:      target,
		Source:      bytes.NewReader(req.Bytes),
		KnownAbsent: req.Create,
		ReplaceMode: req.ReplaceMode,
		BeforeCommit: func(current fseffect.Target, _ fseffect.Result) error {
			if c := checkHeldTargetRevision(current, req.Target, req.BaseRevision); c != nil {
				conflict = c
				return &pythondocuments.RevisionConflictError{Conflict: *c}
			}
			return nil
		},
	})
	if err != nil {
		return pythondocuments.PublishResult{Outcome: pythondocuments.PublishOutcomeNotChanged, Conflict: conflict}, err
	}
	defer stage.Close()
	// Capture the pre-commit create/write classification before Commit can set
	// aside an oversized existing file and rewrite stage.mutation.Op.
	created := stage.mutation.Op == api.SourceChangeOpCreate
	beforeRaw := stage.mutation.Before
	res, err := stage.Commit(ctx, d.tctx)
	var appliedErr *sourceeffect.AppliedError
	committed := res.Publication.Committed() || errors.As(err, &appliedErr)
	if err != nil {
		if committed {
			d.recordWriteEdit(req.Target, target, created, beforeRaw, req.Bytes)
			sha := res.SHA256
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
		if res.Publication == fseffect.PublicationNotCommitted {
			outcome = pythondocuments.PublishOutcomeNotChanged
		}
		return pythondocuments.PublishResult{Outcome: outcome, Conflict: conflict}, err
	}
	d.recordWriteEdit(req.Target, target, created, beforeRaw, req.Bytes)
	backingID, modNano, hasMod := observeBackingMeta(target.Abs)
	return pythondocuments.PublishResult{
		Outcome: pythondocuments.PublishOutcomeChanged,
		CommittedRevision: pythondocuments.DocumentRevision{
			RootID:           req.Target.RootID,
			Branch:           req.Target.Branch,
			DocumentRevision: "disk:" + res.SHA256,
			DiskSHA256:       res.SHA256,
			BackingIdentity:  backingID,
			ModTimeUnixNano:  modNano,
			HasModTime:       hasMod,
		},
		BytesWritten: res.Bytes,
	}, nil
}

// RemovePath verifies the source base-revision precondition and removes the
// entry through removeAgentPathObserved, recording a deletion edit only after
// a regular text file is removed.
func (d *PythonMutationDoor) RemovePath(ctx context.Context, req pythondocuments.PublishDeleteRequest) (pythondocuments.PublishResult, error) {
	root, err := d.rootFor(req.Target)
	if err != nil {
		return pythondocuments.PublishResult{Outcome: pythondocuments.PublishOutcomeNotChanged}, err
	}
	if req.InternalStaging {
		return d.removeStagingPath(root, req)
	}
	if c := checkLocationRevision(root.Dir, req.Target, req.BaseRevision); c != nil {
		return pythondocuments.PublishResult{Outcome: pythondocuments.PublishOutcomeNotChanged, Conflict: c}, &pythondocuments.RevisionConflictError{Conflict: *c}
	}
	target := d.mutationTargetFor(root, req.Target.RelPath)
	deletedRev := pythondocuments.DocumentRevision{
		RootID: req.Target.RootID,
		Branch: req.Target.Branch,
		Absent: true,
	}
	if err := removeAgentPathObserved(ctx, d.tctx, target, nil, func(before agentFileEvidence) {
		d.recordDeleteEdit(req.Target, target, before)
	}); err != nil {
		var appliedErr *sourceeffect.AppliedError
		if errors.As(err, &appliedErr) {
			return pythondocuments.PublishResult{Outcome: pythondocuments.PublishOutcomeChanged, CommittedRevision: deletedRev}, err
		}
		return pythondocuments.PublishResult{Outcome: errorPublishOutcome(err)}, err
	}
	return pythondocuments.PublishResult{
		Outcome:           pythondocuments.PublishOutcomeChanged,
		CommittedRevision: deletedRev,
	}, nil
}

func (d *PythonMutationDoor) editLocation(target pythonruntime.CanonicalTarget, resolved mutationTarget) (string, string) {
	if root, rel, ok := d.tctx.SourceLocation(resolved.Abs); ok && rel != "" {
		return root.ID, rel
	}
	rel := filepath.ToSlash(filepath.Clean(target.RelPath))
	if rel == "." {
		rel = ""
	}
	return target.RootID, rel
}

func (d *PythonMutationDoor) recordWriteEdit(target pythonruntime.CanonicalTarget, resolved mutationTarget, created bool, beforeRaw, afterRaw []byte) {
	afterText, ok := DecodeEditableText(afterRaw)
	if !ok {
		return
	}
	var before *string
	if !created {
		if beforeRaw == nil {
			return
		}
		beforeText, ok := DecodeEditableText(beforeRaw)
		if !ok {
			return
		}
		before = &beforeText
	}
	rootID, relPath := d.editLocation(target, resolved)
	RecordFileEdit(d.tctx, rootID, relPath, before, afterText, false)
}

func (d *PythonMutationDoor) recordDeleteEdit(target pythonruntime.CanonicalTarget, resolved mutationTarget, before agentFileEvidence) {
	if !before.exists || before.isDir || before.isLink || before.content == nil {
		return
	}
	beforeText, ok := DecodeEditableText(before.content)
	if !ok {
		return
	}
	rootID, relPath := d.editLocation(target, resolved)
	RecordFileEdit(d.tctx, rootID, relPath, &beforeText, "", true)
}

// RenamePath validates both source and target base revisions BEFORE mutating
// disk. For modified-bytes renames, if the destination write commits and
// subsequent source removal fails, the committed destination revision and byte
// count are preserved on PublishResult alongside the error/conflict so actual
// disk state and reported committed effects always agree.
func (d *PythonMutationDoor) RenamePath(ctx context.Context, req pythondocuments.PublishMoveRequest) (pythondocuments.PublishResult, error) {
	root, err := d.rootFor(req.Target)
	if err != nil {
		return pythondocuments.PublishResult{Outcome: pythondocuments.PublishOutcomeNotChanged}, err
	}
	if _, err := d.rootFor(req.Source); err != nil {
		return pythondocuments.PublishResult{Outcome: pythondocuments.PublishOutcomeNotChanged}, err
	}

	// Validate both source and target revision preconditions BEFORE touching disk.
	if c := checkLocationRevision(root.Dir, req.Source, req.SourceBaseRevision); c != nil {
		return pythondocuments.PublishResult{Outcome: pythondocuments.PublishOutcomeNotChanged, Conflict: c}, &pythondocuments.RevisionConflictError{Conflict: *c}
	}
	if c := checkLocationRevision(root.Dir, req.Target, req.TargetBaseRevision); c != nil {
		return pythondocuments.PublishResult{Outcome: pythondocuments.PublishOutcomeNotChanged, Conflict: c}, &pythondocuments.RevisionConflictError{Conflict: *c}
	}

	if req.HasModifiedBytes {
		writeRes, err := d.ApplyFile(ctx, pythondocuments.PublishWriteRequest{
			Target:          req.Target,
			BaseRevision:    req.TargetBaseRevision,
			Bytes:           req.Bytes,
			Mode:            req.Mode,
			Create:          req.TargetBaseRevision.Absent,
			ReplaceMode:     true,
			InternalStaging: req.InternalStaging,
		})
		if err != nil {
			return writeRes, err
		}
		rmRes, rmErr := d.RemovePath(ctx, pythondocuments.PublishDeleteRequest{
			Target:          req.Source,
			BaseRevision:    req.SourceBaseRevision,
			InternalStaging: req.LogicalSource != nil,
		})
		if rmErr != nil {
			// Preserve the already-committed destination write so Settle reports
			// exact agreement with disk state alongside the partial failure.
			return pythondocuments.PublishResult{
				Outcome:           pythondocuments.PublishOutcomeChanged,
				CommittedRevision: writeRes.CommittedRevision,
				BytesWritten:      writeRes.BytesWritten,
				Conflict:          rmRes.Conflict,
			}, rmErr
		}
		return writeRes, nil
	}

	if req.InternalStaging {
		return d.renameStagingPath(ctx, root, req)
	}
	from := d.mutationTargetFor(root, req.Source.RelPath)
	to := d.mutationTargetFor(root, req.Target.RelPath)
	var moveErr error
	if req.LogicalSource != nil {
		logicalFrom := d.mutationTargetFor(root, req.LogicalSource.RelPath)
		moveErr = renameAgentEntryWithLogicalSource(ctx, d.tctx, from, to, logicalFrom, req.SourceBaseRevision.EntryIdentity)
	} else {
		moveErr = renameAgentEntry(ctx, d.tctx, from, to, 0, nil, nil)
	}
	if moveErr != nil {
		var appliedErr *sourceeffect.AppliedError
		if errors.As(moveErr, &appliedErr) {
			landed, _ := movedPublishResult(req.Target, to, req.SourceBaseRevision.DiskSHA256)
			return landed, moveErr
		}
		return pythondocuments.PublishResult{Outcome: errorPublishOutcome(moveErr)}, moveErr
	}
	return movedPublishResult(req.Target, to, req.SourceBaseRevision.DiskSHA256)
}

// MkdirPath creates a directory through mkdirAgentPath.
func (d *PythonMutationDoor) MkdirPath(ctx context.Context, req pythondocuments.PublishMkdirRequest) (pythondocuments.PublishResult, error) {
	root, err := d.rootFor(req.Target)
	if err != nil {
		return pythondocuments.PublishResult{Outcome: pythondocuments.PublishOutcomeNotChanged}, err
	}
	mode := req.Mode
	if mode == 0 {
		mode = 0o755
	}
	target := d.mutationTargetFor(root, req.Target.RelPath)
	createdRev := pythondocuments.DocumentRevision{
		RootID:           req.Target.RootID,
		Branch:           req.Target.Branch,
		DocumentRevision: "dir:created",
	}
	if _, err := mkdirAgentPath(ctx, d.tctx, target, mode); err != nil {
		var appliedErr *sourceeffect.AppliedError
		if errors.As(err, &appliedErr) {
			return pythondocuments.PublishResult{Outcome: pythondocuments.PublishOutcomeChanged, CommittedRevision: createdRev}, err
		}
		return pythondocuments.PublishResult{Outcome: errorPublishOutcome(err)}, err
	}
	return pythondocuments.PublishResult{
		Outcome:           pythondocuments.PublishOutcomeChanged,
		CommittedRevision: createdRev,
	}, nil
}

func checkHeldTargetRevision(
	current fseffect.Target,
	target pythonruntime.CanonicalTarget,
	base pythondocuments.DocumentRevision,
) *pythonruntime.RevisionConflict {
	info, err := current.Lstat()
	if os.IsNotExist(err) {
		if base.Absent {
			return nil
		}
		return &pythonruntime.RevisionConflict{
			Target:           target,
			ExpectedRevision: base.Identity(),
			ActualRevision:   "absent",
		}
	}
	if err != nil {
		return &pythonruntime.RevisionConflict{
			Target:           target,
			ExpectedRevision: base.Identity(),
			ActualRevision:   fmt.Sprintf("stat-error:%v", err),
		}
	}
	if base.Absent {
		return &pythonruntime.RevisionConflict{
			Target:           target,
			ExpectedRevision: base.Identity(),
			ActualRevision:   "exists",
		}
	}
	if info.IsDir() {
		if base.BackingIdentity != "" {
			dev, ino, ok := fspath.StatDevIno(info)
			if !ok {
				return &pythonruntime.RevisionConflict{
					Target:           target,
					ExpectedRevision: base.Identity() + "|id=" + base.BackingIdentity,
					ActualRevision:   "id=unavailable",
				}
			}
			actualID := strconv.FormatUint(dev, 10) + ":" + strconv.FormatUint(ino, 10)
			if actualID != base.BackingIdentity {
				return &pythonruntime.RevisionConflict{
					Target:           target,
					ExpectedRevision: base.Identity() + "|id=" + base.BackingIdentity,
					ActualRevision:   "id=" + actualID,
				}
			}
		}
		return nil
	}
	if base.DiskSHA256 == "" {
		return nil
	}
	f, err := current.Open()
	if err != nil {
		return &pythonruntime.RevisionConflict{
			Target:           target,
			ExpectedRevision: base.Identity(),
			ActualRevision:   fmt.Sprintf("open-error:%v", err),
		}
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(f)
	if err != nil {
		return &pythonruntime.RevisionConflict{
			Target:           target,
			ExpectedRevision: base.Identity(),
			ActualRevision:   fmt.Sprintf("read-error:%v", err),
		}
	}
	actualSHA := pythondocuments.SHA256Hex(data)
	if actualSHA != base.DiskSHA256 {
		return &pythonruntime.RevisionConflict{
			Target:           target,
			ExpectedRevision: base.Identity(),
			ActualRevision:   "rev=disk:" + actualSHA + "|sha256=" + actualSHA,
		}
	}
	return nil
}

func checkLocationRevision(
	rootDir string,
	target pythonruntime.CanonicalTarget,
	base pythondocuments.DocumentRevision,
) *pythonruntime.RevisionConflict {
	rel := filepath.FromSlash(target.RelPath)
	abs := filepath.Join(rootDir, rel)
	info, err := os.Lstat(abs)
	if os.IsNotExist(err) {
		if base.Absent {
			return nil
		}
		return &pythonruntime.RevisionConflict{
			Target:           target,
			ExpectedRevision: base.Identity(),
			ActualRevision:   "absent",
		}
	}
	if err != nil {
		return &pythonruntime.RevisionConflict{
			Target:           target,
			ExpectedRevision: base.Identity(),
			ActualRevision:   fmt.Sprintf("stat-error:%v", err),
		}
	}
	if base.Absent {
		return &pythonruntime.RevisionConflict{
			Target:           target,
			ExpectedRevision: base.Identity(),
			ActualRevision:   "exists",
		}
	}
	if info.IsDir() {
		if base.BackingIdentity != "" {
			dev, ino, ok := fspath.StatDevIno(info)
			if !ok {
				return &pythonruntime.RevisionConflict{
					Target:           target,
					ExpectedRevision: base.Identity() + "|id=" + base.BackingIdentity,
					ActualRevision:   "id=unavailable",
				}
			}
			actualID := strconv.FormatUint(dev, 10) + ":" + strconv.FormatUint(ino, 10)
			if actualID != base.BackingIdentity {
				return &pythonruntime.RevisionConflict{
					Target:           target,
					ExpectedRevision: base.Identity() + "|id=" + base.BackingIdentity,
					ActualRevision:   "id=" + actualID,
				}
			}
		}
		if base.EntryIdentity != "" {
			actualEntry, err := fspath.EntryIdentity(abs)
			if err != nil {
				return &pythonruntime.RevisionConflict{
					Target:           target,
					ExpectedRevision: base.Identity() + "|entry=" + base.EntryIdentity,
					ActualRevision:   "entry=unavailable",
				}
			}
			if actualEntry != base.EntryIdentity {
				return &pythonruntime.RevisionConflict{
					Target:           target,
					ExpectedRevision: base.Identity() + "|entry=" + base.EntryIdentity,
					ActualRevision:   "entry=" + actualEntry,
				}
			}
		}
		return nil
	}
	if base.DiskSHA256 == "" {
		return nil
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return checkSymlinkLocationRevision(abs, target, base)
	}
	f, err := fseffect.OpenRead(fseffect.Location{Root: rootDir, Rel: rel})
	if err != nil {
		return &pythonruntime.RevisionConflict{
			Target:           target,
			ExpectedRevision: base.Identity(),
			ActualRevision:   fmt.Sprintf("open-error:%v", err),
		}
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(f)
	if err != nil {
		return &pythonruntime.RevisionConflict{
			Target:           target,
			ExpectedRevision: base.Identity(),
			ActualRevision:   fmt.Sprintf("read-error:%v", err),
		}
	}
	actualSHA := pythondocuments.SHA256Hex(data)
	if actualSHA != base.DiskSHA256 {
		return &pythonruntime.RevisionConflict{
			Target:           target,
			ExpectedRevision: base.Identity(),
			ActualRevision:   "rev=disk:" + actualSHA + "|sha256=" + actualSHA,
		}
	}
	return nil
}

// SetTimesPath applies surviving explicit access/modification times through the
// reviewed metadata door (timesAgentPathChecked) with a held-target identity,
// metadata, content, and editor-revision precondition. It writes zero content
// bytes and does not emit a text edit.
func (d *PythonMutationDoor) SetTimesPath(ctx context.Context, req pythondocuments.PublishSetTimesRequest) (pythondocuments.PublishResult, error) {
	root, err := d.rootFor(req.Target)
	if err != nil {
		return pythondocuments.PublishResult{Outcome: pythondocuments.PublishOutcomeNotChanged}, err
	}
	target := d.mutationTargetFor(root, req.Target.RelPath)
	var conflict *pythonruntime.RevisionConflict
	err = timesAgentPathChecked(ctx, d.tctx, target, req.Access, req.Modify, func(current fseffect.Target) error {
		if c := d.checkHeldMetadataRevision(ctx, current, req.Target, req.BaseRevision); c != nil {
			conflict = c
			return &pythondocuments.RevisionConflictError{Conflict: *c}
		}
		return nil
	})
	if err != nil {
		var appliedErr *sourceeffect.AppliedError
		if errors.As(err, &appliedErr) {
			return pythondocuments.PublishResult{
				Outcome:           pythondocuments.PublishOutcomeChanged,
				CommittedRevision: setTimesCommittedRevision(target.Abs, req),
				BytesWritten:      0,
				Conflict:          conflict,
			}, err
		}
		return pythondocuments.PublishResult{Outcome: errorPublishOutcome(err), Conflict: conflict}, err
	}
	return pythondocuments.PublishResult{
		Outcome:           pythondocuments.PublishOutcomeChanged,
		CommittedRevision: setTimesCommittedRevision(target.Abs, req),
		BytesWritten:      0,
	}, nil
}

func setTimesCommittedRevision(abs string, req pythondocuments.PublishSetTimesRequest) pythondocuments.DocumentRevision {
	backingID, modNano, hasMod := observeBackingMeta(abs)
	revStr := "meta:" + strconv.FormatInt(modNano, 10)
	if req.BaseRevision.DiskSHA256 != "" {
		revStr = "disk:" + req.BaseRevision.DiskSHA256 + "@mtime:" + strconv.FormatInt(modNano, 10)
	}
	return pythondocuments.DocumentRevision{
		RootID:           req.Target.RootID,
		Branch:           req.Target.Branch,
		DocumentID:       req.BaseRevision.DocumentID,
		DocumentRevision: revStr,
		DiskSHA256:       req.BaseRevision.DiskSHA256,
		BackingIdentity:  backingID,
		ModTimeUnixNano:  modNano,
		HasModTime:       hasMod,
		UnsavedDraft:     req.BaseRevision.UnsavedDraft,
	}
}

func errorPublishOutcome(err error) pythondocuments.PublishOutcome {
	if err == nil {
		return pythondocuments.PublishOutcomeChanged
	}
	var appliedErr *sourceeffect.AppliedError
	if errors.As(err, &appliedErr) {
		return pythondocuments.PublishOutcomeChanged
	}
	var conflictErr *pythondocuments.RevisionConflictError
	if errors.As(err, &conflictErr) {
		return pythondocuments.PublishOutcomeNotChanged
	}
	var rejectErr *toolrejection.ToolReject
	if errors.As(err, &rejectErr) {
		return pythondocuments.PublishOutcomeNotChanged
	}
	if errors.Is(err, fseffect.ErrSymlink) || errors.Is(err, fseffect.ErrInvalidPath) {
		return pythondocuments.PublishOutcomeNotChanged
	}
	return pythondocuments.PublishOutcomeUnknown
}

func observeBackingMeta(abs string) (string, int64, bool) {
	info, err := os.Lstat(abs)
	if err != nil {
		return "", 0, false
	}
	backingID := ""
	if dev, ino, ok := fspath.StatDevIno(info); ok {
		backingID = strconv.FormatUint(dev, 10) + ":" + strconv.FormatUint(ino, 10)
	}
	return backingID, info.ModTime().UnixNano(), true
}

func (d *PythonMutationDoor) checkHeldMetadataRevision(
	ctx context.Context,
	current fseffect.Target,
	target pythonruntime.CanonicalTarget,
	base pythondocuments.DocumentRevision,
) *pythonruntime.RevisionConflict {
	info, err := current.Lstat()
	if err != nil {
		if os.IsNotExist(err) {
			return &pythonruntime.RevisionConflict{
				Target:           target,
				ExpectedRevision: base.Identity(),
				ActualRevision:   "absent",
			}
		}
		return &pythonruntime.RevisionConflict{
			Target:           target,
			ExpectedRevision: base.Identity(),
			ActualRevision:   fmt.Sprintf("stat-error:%v", err),
		}
	}
	if base.Absent {
		return &pythonruntime.RevisionConflict{
			Target:           target,
			ExpectedRevision: base.Identity(),
			ActualRevision:   "exists",
		}
	}
	if base.BackingIdentity != "" {
		dev, ino, ok := fspath.StatDevIno(info)
		if !ok {
			return &pythonruntime.RevisionConflict{
				Target:           target,
				ExpectedRevision: base.Identity() + "|id=" + base.BackingIdentity,
				ActualRevision:   "id=unavailable",
			}
		}
		actualID := strconv.FormatUint(dev, 10) + ":" + strconv.FormatUint(ino, 10)
		if actualID != base.BackingIdentity {
			return &pythonruntime.RevisionConflict{
				Target:           target,
				ExpectedRevision: base.Identity() + "|id=" + base.BackingIdentity,
				ActualRevision:   "id=" + actualID,
			}
		}
	}
	if base.HasModTime && info.ModTime().UnixNano() != base.ModTimeUnixNano {
		return &pythonruntime.RevisionConflict{
			Target:           target,
			ExpectedRevision: base.Identity() + "|mtime=" + strconv.FormatInt(base.ModTimeUnixNano, 10),
			ActualRevision:   "mtime=" + strconv.FormatInt(info.ModTime().UnixNano(), 10),
		}
	}
	if !info.IsDir() && base.DiskSHA256 != "" {
		if c := checkHeldTargetRevision(current, target, base); c != nil {
			return c
		}
	}
	if base.UnsavedDraft || base.DocumentID != "" {
		if d.tctx.Source.EditorDocuments == nil {
			return &pythonruntime.RevisionConflict{
				Target:           target,
				ExpectedRevision: base.Identity(),
				ActualRevision:   "editor=unavailable",
			}
		}
		branch, berr := d.tctx.SourceBranch(target.RootID)
		if berr != nil {
			return &pythonruntime.RevisionConflict{
				Target:           target,
				ExpectedRevision: base.Identity(),
				ActualRevision:   "branch=unavailable",
			}
		}
		doc, ok, openErr := d.tctx.Source.EditorDocuments.OpenDocument(ctx, d.tctx.Identity.ProjectID, branch, target.RootID, target.RelPath)
		if openErr != nil {
			return &pythonruntime.RevisionConflict{
				Target:           target,
				ExpectedRevision: base.Identity(),
				ActualRevision:   fmt.Sprintf("editor-error:%v", openErr),
			}
		}
		if !ok {
			return &pythonruntime.RevisionConflict{
				Target:           target,
				ExpectedRevision: base.Identity(),
				ActualRevision:   "editor=absent",
			}
		}
		matchedRev := strconv.FormatInt(doc.Revision, 10)
		if base.DocumentID != "" && doc.ID != base.DocumentID {
			return &pythonruntime.RevisionConflict{
				Target:           target,
				ExpectedRevision: base.Identity(),
				ActualRevision:   "doc=" + doc.ID + "|rev=" + matchedRev,
			}
		}
		if base.DocumentRevision != "" && matchedRev != base.DocumentRevision {
			return &pythonruntime.RevisionConflict{
				Target:           target,
				ExpectedRevision: base.Identity(),
				ActualRevision:   "doc=" + doc.ID + "|rev=" + matchedRev,
			}
		}
	}
	return nil
}
