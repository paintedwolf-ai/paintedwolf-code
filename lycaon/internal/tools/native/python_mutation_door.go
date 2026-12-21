package native

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fseffect"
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
	ops   pythondocuments.OperationLedger

	// BeforeRemoveSource is an optional test hook invoked after the
	// destination write commits and before source removal in a modified-bytes
	// rename, allowing deterministic concurrent-source-edit tests.
	BeforeRemoveSource func()
	// BeforeRemoveSourceErr is an optional test hook that can inject an
	// interruption strictly between destination write and source removal.
	BeforeRemoveSourceErr func() error
	// BeforePersistOp is an optional test hook invoked strictly after a disk
	// mutation commits and before OperationCommitted is persisted.
	BeforePersistOp func(opID string) error
}

type pythonRootKey struct {
	id     string
	branch string
}

var (
	_ pythondocuments.MutationDoor       = (*PythonMutationDoor)(nil)
	_ pythondocuments.OperationAwareDoor = (*PythonMutationDoor)(nil)
)

// SetOperationLedger attaches the durable 2-phase OperationLedger used to bind
// each disk mutation step to its deterministic OperationID.
func (d *PythonMutationDoor) SetOperationLedger(ledger pythondocuments.OperationLedger) {
	d.ops = ledger
}

func stepOpID(opID, step string) string {
	if opID == "" {
		return ""
	}
	return opID + ":" + step
}

func (d *PythonMutationDoor) opCommitted(opID string) (bool, error) {
	if opID == "" || d.ops == nil {
		return false, nil
	}
	rec, ok, err := d.ops.LoadOperation(opID)
	if err != nil {
		return false, err
	}
	return ok && rec.Status == pythondocuments.OperationCommitted, nil
}

func (d *PythonMutationDoor) runDoorOp(
	opID, op, target string,
	fn func() (pythondocuments.PublishResult, error),
) (pythondocuments.PublishResult, error) {
	if opID == "" || d.ops == nil {
		return fn()
	}
	rec, ok, err := d.ops.LoadOperation(opID)
	if err != nil {
		return pythondocuments.PublishResult{}, err
	}
	if ok {
		if rec.Status == pythondocuments.OperationCommitted {
			return rec.Result, nil
		}
		return pythondocuments.PublishResult{}, &pythondocuments.OperationOutcomeUnresolvedError{OperationID: opID}
	}
	if saveErr := d.ops.SaveOperation(pythondocuments.OperationRecord{
		OperationID: opID,
		Operation:   op,
		Target:      target,
		Status:      pythondocuments.OperationPending,
	}); saveErr != nil {
		return pythondocuments.PublishResult{}, saveErr
	}
	res, err := fn()
	if err != nil {
		return res, err
	}
	if d.BeforePersistOp != nil {
		if hookErr := d.BeforePersistOp(opID); hookErr != nil {
			return res, hookErr
		}
	}
	if saveErr := d.ops.SaveOperation(pythondocuments.OperationRecord{
		OperationID: opID,
		Operation:   op,
		Target:      target,
		Status:      pythondocuments.OperationCommitted,
		Result:      res,
	}); saveErr != nil {
		return res, saveErr
	}
	return res, nil
}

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
	return d.runDoorOp(req.OperationID, "write", req.Target.RelPath, func() (pythondocuments.PublishResult, error) {
		target := d.mutationTargetFor(root, req.Target.RelPath)
		var conflict *pythonruntime.RevisionConflict
		stage, _, err := stageAgentStream(ctx, d.tctx, agentStreamRequest{
			Mode:        newFileMode(req.Mode),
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
		res, err := stage.Commit(ctx, d.tctx)
		if err != nil {
			return pythondocuments.PublishResult{Conflict: conflict}, err
		}
		d.recordWriteEdit(req.Target, target, created, beforeRaw, req.Bytes)
		return pythondocuments.PublishResult{
			CommittedRevision: pythondocuments.DocumentRevision{
				RootID:           req.Target.RootID,
				Branch:           req.Target.Branch,
				DocumentRevision: "disk:" + res.SHA256,
				DiskSHA256:       res.SHA256,
			},
			BytesWritten: res.Bytes,
		}, nil
	})
}

// RemovePath verifies the source base-revision precondition and removes the
// entry through removeAgentPathObserved, recording a deletion edit only after
// a regular text file is removed.
func (d *PythonMutationDoor) RemovePath(ctx context.Context, req pythondocuments.PublishDeleteRequest) (pythondocuments.PublishResult, error) {
	root, err := d.rootFor(req.Target)
	if err != nil {
		return pythondocuments.PublishResult{}, err
	}
	return d.runDoorOp(req.OperationID, "delete", req.Target.RelPath, func() (pythondocuments.PublishResult, error) {
		if c := checkLocationRevision(root.Dir, req.Target, req.BaseRevision); c != nil {
			return pythondocuments.PublishResult{Conflict: c}, &pythondocuments.RevisionConflictError{Conflict: *c}
		}
		target := d.mutationTargetFor(root, req.Target.RelPath)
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
	})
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

	if req.HasModifiedBytes {
		writeOpID := stepOpID(req.OperationID, "move_write")
		deleteOpID := stepOpID(req.OperationID, "move_delete")
		writeDone, err := d.opCommitted(writeOpID)
		if err != nil {
			return pythondocuments.PublishResult{}, err
		}
		if !writeDone {
			// Validate both source and target revision preconditions BEFORE touching disk.
			if c := checkLocationRevision(root.Dir, req.Source, req.SourceBaseRevision); c != nil {
				return pythondocuments.PublishResult{Conflict: c}, &pythondocuments.RevisionConflictError{Conflict: *c}
			}
			if c := checkLocationRevision(root.Dir, req.Target, req.TargetBaseRevision); c != nil {
				return pythondocuments.PublishResult{Conflict: c}, &pythondocuments.RevisionConflictError{Conflict: *c}
			}
		}
		writeRes, err := d.ApplyFile(ctx, pythondocuments.PublishWriteRequest{
			OperationID:  writeOpID,
			Target:       req.Target,
			BaseRevision: req.TargetBaseRevision,
			Bytes:        req.Bytes,
			Mode:         req.Mode,
			Create:       req.TargetBaseRevision.Absent,
		})
		if err != nil {
			return writeRes, err
		}
		if d.BeforeRemoveSource != nil {
			d.BeforeRemoveSource()
		}
		if d.BeforeRemoveSourceErr != nil {
			if hookErr := d.BeforeRemoveSourceErr(); hookErr != nil {
				return pythondocuments.PublishResult{
					CommittedRevision: writeRes.CommittedRevision,
					BytesWritten:      writeRes.BytesWritten,
				}, hookErr
			}
		}
		rmRes, rmErr := d.RemovePath(ctx, pythondocuments.PublishDeleteRequest{
			OperationID:  deleteOpID,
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

	return d.runDoorOp(req.OperationID, "move", req.Target.RelPath, func() (pythondocuments.PublishResult, error) {
		// Validate both source and target revision preconditions BEFORE touching disk.
		if c := checkLocationRevision(root.Dir, req.Source, req.SourceBaseRevision); c != nil {
			return pythondocuments.PublishResult{Conflict: c}, &pythondocuments.RevisionConflictError{Conflict: *c}
		}
		if c := checkLocationRevision(root.Dir, req.Target, req.TargetBaseRevision); c != nil {
			return pythondocuments.PublishResult{Conflict: c}, &pythondocuments.RevisionConflictError{Conflict: *c}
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
	})
}

// MkdirPath creates a directory through mkdirAgentPath.
func (d *PythonMutationDoor) MkdirPath(ctx context.Context, req pythondocuments.PublishMkdirRequest) (pythondocuments.PublishResult, error) {
	root, err := d.rootFor(req.Target)
	if err != nil {
		return pythondocuments.PublishResult{}, err
	}
	return d.runDoorOp(req.OperationID, "mkdir", req.Target.RelPath, func() (pythondocuments.PublishResult, error) {
		mode := req.Mode
		if mode == 0 {
			mode = 0o755
		}
		target := d.mutationTargetFor(root, req.Target.RelPath)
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
	})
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
