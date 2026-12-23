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

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// PythonMutationDoor adapts pythondocuments.MutationDoor onto Painted Wolf's
// single apply-and-record source mutation door in source_write.go
// (applyAgentStream, removeAgentPath, renameAgentEntry, mkdirAgentPath).
type PythonMutationDoor struct {
	tctx      tools.ToolContext
	roots     map[pythonRootKey]pythondocuments.HostRootConfig
	operation string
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
		tctx:      tctx,
		roots:     m,
		operation: "python",
	}
}

// WithOperation sets the invoking operation label ("python" or "command")
// preserved in syntax-health refusal projections.
func (d *PythonMutationDoor) WithOperation(op string) *PythonMutationDoor {
	if d == nil {
		return nil
	}
	if trimmed := strings.TrimSpace(op); trimmed != "" {
		d.operation = trimmed
	}
	return d
}

func (d *PythonMutationDoor) operationName() string {
	if d != nil && strings.TrimSpace(d.operation) != "" {
		return strings.TrimSpace(d.operation)
	}
	return "python"
}

func (d *PythonMutationDoor) isScratchTarget(target pythonruntime.CanonicalTarget, resolved mutationTarget) bool {
	if target.Namespace == pythonruntime.NamespaceScratch || target.RootID == projectroot.VirtualScratchLabel {
		return true
	}
	if scratchDir := strings.TrimSpace(d.tctx.Host.SessionScratchDir); scratchDir != "" {
		if confine.PathAtOrUnder(fspath.CanonicalPath(resolved.Abs), fspath.CanonicalPath(scratchDir)) {
			return true
		}
	}
	return false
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

// CheckWriteRules asks the project's rules about every path one operation
// changes. Admission asks before the program goes on, and publication asks again.
func (d *PythonMutationDoor) CheckWriteRules(ctx context.Context, targets ...pythonruntime.CanonicalTarget) error {
	if d.tctx.Effects.EvaluateEffectRules == nil {
		return nil
	}
	mutation, err := toolcontract.NewCommandEffects(toolcontract.CommandMutation)
	if err != nil {
		return err
	}
	for _, target := range targets {
		path := target.RelPath
		if root, ok := d.roots[pythonRootKey{id: target.RootID, branch: target.Branch}]; ok {
			resolved := d.mutationTargetFor(root, target.RelPath)
			if d.isScratchTarget(target, resolved) {
				continue
			}
			_, path = d.editLocation(target, resolved)
		}
		if err := d.tctx.Effects.EvaluateEffectRules(ctx, toolcontract.ReachedEffect{
			InitiatingTool: d.operationName(),
			TargetPath:     path,
			Effects:        mutation,
		}); err != nil {
			return err
		}
	}
	return nil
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
	isScratch := d.isScratchTarget(req.Target, target)
	_, displayPath := d.editLocation(req.Target, target)
	if err := d.CheckWriteRules(ctx, req.Target); err != nil {
		return pythondocuments.PublishResult{}, err
	}
	var conflict *pythonruntime.RevisionConflict
	syntaxChecked := false
	stage, _, err := stageAgentStream(ctx, d.tctx, agentStreamRequest{
		Mode:        newFileMode(req.Mode),
		Target:      target,
		Source:      bytes.NewReader(req.Bytes),
		KnownAbsent: req.Create,
		BeforeCommit: func(current fseffect.Target, _ fseffect.Result) error {
			beforeRaw, beforeAvailable, c := inspectHeldTargetRevision(current, req.Target, req.BaseRevision)
			if c != nil {
				conflict = c
				return &pythondocuments.RevisionConflictError{Conflict: *c}
			}
			if !isScratch && !syntaxChecked {
				if err := ValidateSourcePublicationSyntax(
					ctx,
					d.operationName(),
					displayPath,
					req.BaseRevision.Absent,
					beforeRaw,
					beforeAvailable,
					req.Bytes,
				); err != nil {
					return err
				}
				syntaxChecked = true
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
	res, err := stage.Commit(ctx, d.tctx)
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
// entry through removeAgentPathObserved, recording a deletion edit only after
// a regular text file is removed.
func (d *PythonMutationDoor) RemovePath(ctx context.Context, req pythondocuments.PublishDeleteRequest) (pythondocuments.PublishResult, error) {
	root, err := d.rootFor(req.Target)
	if err != nil {
		return pythondocuments.PublishResult{}, err
	}
	if c := checkLocationRevision(root.Dir, req.Target, req.BaseRevision); c != nil {
		return pythondocuments.PublishResult{Conflict: c}, &pythondocuments.RevisionConflictError{Conflict: *c}
	}
	target := d.mutationTargetFor(root, req.Target.RelPath)
	if err := d.CheckWriteRules(ctx, req.Target); err != nil {
		return pythondocuments.PublishResult{}, err
	}
	if err := removeAgentPathObserved(ctx, d.tctx, target, nil, func(before agentFileEvidence) {
		d.recordDeleteEdit(req.Target, target, before)
	}); err != nil {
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
	if err := d.CheckWriteRules(ctx, req.Source, req.Target); err != nil {
		return pythondocuments.PublishResult{}, err
	}

	// Validate both source and target revision preconditions BEFORE touching disk.
	if c := checkLocationRevision(root.Dir, req.Source, req.SourceBaseRevision); c != nil {
		return pythondocuments.PublishResult{Conflict: c}, &pythondocuments.RevisionConflictError{Conflict: *c}
	}
	if c := checkLocationRevision(root.Dir, req.Target, req.TargetBaseRevision); c != nil {
		return pythondocuments.PublishResult{Conflict: c}, &pythondocuments.RevisionConflictError{Conflict: *c}
	}

	if req.HasModifiedBytes {
		writeRes, err := d.ApplyFile(ctx, pythondocuments.PublishWriteRequest{
			Target:       req.Target,
			BaseRevision: req.TargetBaseRevision,
			Bytes:        req.Bytes,
			Mode:         req.Mode,
			Create:       req.TargetBaseRevision.Absent,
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

	from := d.mutationTargetFor(root, req.Source.RelPath)
	to := d.mutationTargetFor(root, req.Target.RelPath)
	if err := renameAgentEntry(ctx, d.tctx, from, to, 0, nil, nil); err != nil {
		return pythondocuments.PublishResult{}, err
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
	mode := req.Mode
	if mode == 0 {
		mode = 0o755
	}
	target := d.mutationTargetFor(root, req.Target.RelPath)
	if err := d.CheckWriteRules(ctx, req.Target); err != nil {
		return pythondocuments.PublishResult{}, err
	}
	if _, err := mkdirAgentPath(ctx, d.tctx, target, mode); err != nil {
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

func inspectHeldTargetRevision(
	current fseffect.Target,
	target pythonruntime.CanonicalTarget,
	base pythondocuments.DocumentRevision,
) ([]byte, bool, *pythonruntime.RevisionConflict) {
	info, err := current.Lstat()
	if os.IsNotExist(err) {
		if base.Absent {
			return nil, false, nil
		}
		return nil, false, &pythonruntime.RevisionConflict{
			Target:           target,
			ExpectedRevision: base.Identity(),
			ActualRevision:   "absent",
		}
	}
	if err != nil {
		return nil, false, &pythonruntime.RevisionConflict{
			Target:           target,
			ExpectedRevision: base.Identity(),
			ActualRevision:   fmt.Sprintf("stat-error:%v", err),
		}
	}
	if base.Absent {
		return nil, false, &pythonruntime.RevisionConflict{
			Target:           target,
			ExpectedRevision: base.Identity(),
			ActualRevision:   "exists",
		}
	}
	if info.IsDir() {
		return nil, false, nil
	}
	f, err := current.Open()
	if err != nil {
		return nil, false, &pythonruntime.RevisionConflict{
			Target:           target,
			ExpectedRevision: base.Identity(),
			ActualRevision:   fmt.Sprintf("open-error:%v", err),
		}
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, false, &pythonruntime.RevisionConflict{
			Target:           target,
			ExpectedRevision: base.Identity(),
			ActualRevision:   fmt.Sprintf("read-error:%v", err),
		}
	}
	if base.DiskSHA256 != "" {
		actualSHA := pythondocuments.SHA256Hex(data)
		if actualSHA != base.DiskSHA256 {
			return nil, false, &pythonruntime.RevisionConflict{
				Target:           target,
				ExpectedRevision: base.Identity(),
				ActualRevision:   "rev=disk:" + actualSHA + "|sha256=" + actualSHA,
			}
		}
	}
	return data, true, nil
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
	if info.IsDir() || base.DiskSHA256 == "" {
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
		if _, _, c := inspectHeldTargetRevision(current, target, base); c != nil {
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
