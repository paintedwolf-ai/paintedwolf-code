package native

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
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
		return pythondocuments.PublishResult{}, err
	}
	target := d.mutationTargetFor(root, req.Target.RelPath)
	var conflict *pythonruntime.RevisionConflict
	stage, _, err := stageAgentStream(ctx, d.tctx, agentStreamRequest{
		Mode:        newEntryMode(req.Mode),
		Target:      target,
		Source:      bytes.NewReader(req.Bytes),
		KnownAbsent: req.Create,
		BeforeCommit: func(current fseffect.Target, _ fseffect.Result) error {
			if c := checkHeldTargetRevision(current, req.Target, req.BaseRevision); c != nil {
				conflict = c
				return &pythondocuments.RevisionConflictError{Conflict: *c}
			}
			return nil
		},
	})
	if err != nil {
		return pythondocuments.PublishResult{Conflict: conflict}, err
	}
	defer stage.Close()
	// Capture the pre-commit create/write classification before Commit can set
	// aside an oversized existing file and rewrite stage.mutation.Op.
	created := stage.mutation.Op == api.SourceChangeOpCreate
	beforeRaw := stage.mutation.Before
	change := req.FileChange(target.Abs)
	recordOrigin, err := evidence.BeginFileChanges(ctx, change)
	if err != nil {
		return pythondocuments.PublishResult{}, err
	}
	res, err := stage.Commit(ctx, d.tctx)
	if res.Publication.Committed() {
		recordOrigin(change)
	}
	if err != nil {
		return pythondocuments.PublishResult{Conflict: conflict}, err
	}
	d.recordWriteEdit(req.Target, target, created, beforeRaw, req.Bytes)
	backingID, modNano, hasMod := observeBackingMeta(target.Abs)
	return pythondocuments.PublishResult{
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
// entry through removeAgentPath, recording a deletion edit only after
// a regular text file is removed.
func (d *PythonMutationDoor) RemovePath(ctx context.Context, req pythondocuments.PublishDeleteRequest) (pythondocuments.PublishResult, error) {
	root, err := d.rootFor(req.Target)
	if err != nil {
		return pythondocuments.PublishResult{}, err
	}
	if c := checkLocationRevision(root.Dir, req.Target, req.BaseRevision); c != nil {
		return pythondocuments.PublishResult{Conflict: c}, &pythondocuments.RevisionConflictError{Conflict: *c}
	}
	recordOrigin, err := evidence.BeginFileChanges(ctx)
	if err != nil {
		return pythondocuments.PublishResult{}, err
	}
	target := d.mutationTargetFor(root, req.Target.RelPath)
	kind := fseffect.RemoveFile
	if req.IsDir {
		kind = fseffect.RemoveFolder
	}
	err = removeAgentPath(ctx, d.tctx, target, kind, req.BaseRevision.DiskSHA256, nil, func(before agentFileEvidence) {
		d.recordDeleteEdit(req.Target, target, before)
	})
	if fseffect.OutcomeOf(err) == fseffect.Made {
		recordOrigin(evidence.FileChange{Kind: evidence.FileRemoved, Path: target.Abs, Folder: req.IsDir})
	}
	if err != nil {
		return pythondocuments.PublishResult{}, err
	}
	return pythondocuments.PublishResult{
		CommittedRevision: pythondocuments.DocumentRevision{
			RootID: req.Target.RootID,
			Branch: req.Target.Branch,
			Absent: true,
		},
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
		return pythondocuments.PublishResult{}, err
	}
	if _, err := d.rootFor(req.Source); err != nil {
		return pythondocuments.PublishResult{}, err
	}

	// Validate both source and target revision preconditions BEFORE touching disk.
	if c := checkLocationRevision(root.Dir, req.Source, req.SourceBaseRevision); c != nil {
		return pythondocuments.PublishResult{Conflict: c}, &pythondocuments.RevisionConflictError{Conflict: *c}
	}
	from := d.mutationTargetFor(root, req.Source.RelPath)
	to := d.mutationTargetFor(root, req.Target.RelPath)
	sameFile := false
	caseOnlySameFile := false
	srcInfo, srcErr := os.Lstat(from.Abs)
	dstInfo, dstErr := os.Lstat(to.Abs)
	if srcErr == nil && dstErr == nil && os.SameFile(srcInfo, dstInfo) {
		sameFile = true
	}
	if strings.EqualFold(req.Source.RelPath, req.Target.RelPath) && req.Source.RelPath != req.Target.RelPath {
		if sameFile || os.IsNotExist(dstErr) {
			caseOnlySameFile = true
		}
	}
	if !caseOnlySameFile {
		if c := checkLocationRevision(root.Dir, req.Target, req.TargetBaseRevision); c != nil {
			return pythondocuments.PublishResult{Conflict: c}, &pythondocuments.RevisionConflictError{Conflict: *c}
		}
	}

	if req.HasModifiedBytes {
		if sameFile || caseOnlySameFile {
			if err := moveAgentEntry(ctx, d.tctx, from, to, req.Mode.IsDir(), deleteTreeSummary{}, nil); err != nil {
				return pythondocuments.PublishResult{}, err
			}
			return d.ApplyFile(ctx, pythondocuments.PublishWriteRequest{
				Target:              req.Target,
				BaseRevision:        req.SourceBaseRevision,
				Bytes:               req.Bytes,
				Mode:                req.Mode,
				Create:              false,
				OriginExternal:      req.OriginExternal,
				OriginURLs:          req.OriginURLs,
				HasOriginURLs:       req.HasOriginURLs,
				PreservedOriginPath: req.PreservedOriginPath,
			})
		}
		writeRes, err := d.ApplyFile(ctx, pythondocuments.PublishWriteRequest{
			Target:              req.Target,
			BaseRevision:        req.TargetBaseRevision,
			Bytes:               req.Bytes,
			Mode:                req.Mode,
			Create:              req.TargetBaseRevision.Absent,
			OriginExternal:      req.OriginExternal,
			OriginURLs:          req.OriginURLs,
			HasOriginURLs:       req.HasOriginURLs,
			PreservedOriginPath: req.PreservedOriginPath,
		})
		if err != nil {
			return writeRes, err
		}
		rmRes, rmErr := d.RemovePath(ctx, pythondocuments.PublishDeleteRequest{
			Target:       req.Source,
			BaseRevision: req.SourceBaseRevision,
		})
		if rmErr != nil {
			// Preserve the already-committed destination write so Settle reports
			// exact agreement with disk state alongside the partial failure.
			return pythondocuments.PublishResult{
				CommittedRevision: writeRes.CommittedRevision,
				BytesWritten:      writeRes.BytesWritten,
				Conflict:          rmRes.Conflict,
			}, rmErr
		}
		return writeRes, nil
	}

	if err := moveAgentEntry(ctx, d.tctx, from, to, req.Mode.IsDir(), deleteTreeSummary{}, nil); err != nil {
		return pythondocuments.PublishResult{}, err
	}
	if req.Mode.IsDir() {
		return pythondocuments.PublishResult{
			CommittedRevision: pythondocuments.DocumentRevision{
				RootID:           req.Target.RootID,
				Branch:           req.Target.Branch,
				DocumentRevision: "dir:moved",
				BackingIdentity:  req.SourceBaseRevision.BackingIdentity,
			},
		}, nil
	}
	f, err := fseffect.OpenRead(to.Location)
	if err != nil {
		return pythondocuments.PublishResult{}, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(f)
	if err != nil {
		return pythondocuments.PublishResult{}, err
	}
	sha := pythondocuments.SHA256Hex(data)
	return pythondocuments.PublishResult{
		CommittedRevision: pythondocuments.DocumentRevision{
			RootID:           req.Target.RootID,
			Branch:           req.Target.Branch,
			DocumentRevision: "disk:" + sha,
			DiskSHA256:       sha,
		},
		BytesWritten: int64(len(data)),
	}, nil
}

// MkdirPath creates a directory through mkdirAgentPath.
func (d *PythonMutationDoor) MkdirPath(ctx context.Context, req pythondocuments.PublishMkdirRequest) (pythondocuments.PublishResult, error) {
	root, err := d.rootFor(req.Target)
	if err != nil {
		return pythondocuments.PublishResult{}, err
	}
	target := d.mutationTargetFor(root, req.Target.RelPath)
	if _, err := mkdirAgentPathWithUmask(ctx, d.tctx, target, newEntryMode(req.Mode)); err != nil {
		return pythondocuments.PublishResult{}, err
	}
	return pythondocuments.PublishResult{
		CommittedRevision: pythondocuments.DocumentRevision{
			RootID:           req.Target.RootID,
			Branch:           req.Target.Branch,
			DocumentRevision: "dir:created",
		},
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
	if info.IsDir() || base.DiskSHA256 == "" {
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
		return nil
	}
	if base.DiskSHA256 == "" {
		return nil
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
		return pythondocuments.PublishResult{}, err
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
		return pythondocuments.PublishResult{Conflict: conflict}, err
	}
	backingID, modNano, hasMod := observeBackingMeta(target.Abs)
	revStr := "meta:" + strconv.FormatInt(modNano, 10)
	if req.BaseRevision.DiskSHA256 != "" {
		revStr = "disk:" + req.BaseRevision.DiskSHA256 + "@mtime:" + strconv.FormatInt(modNano, 10)
	}
	return pythondocuments.PublishResult{
		CommittedRevision: pythondocuments.DocumentRevision{
			RootID:           req.Target.RootID,
			Branch:           req.Target.Branch,
			DocumentID:       req.BaseRevision.DocumentID,
			DocumentRevision: revStr,
			DiskSHA256:       req.BaseRevision.DiskSHA256,
			BackingIdentity:  backingID,
			ModTimeUnixNano:  modNano,
			HasModTime:       hasMod,
			UnsavedDraft:     req.BaseRevision.UnsavedDraft,
		},
		BytesWritten: 0,
	}, nil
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
