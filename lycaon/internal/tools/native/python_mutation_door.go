package native

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// PythonMutationDoor makes the file changes of a Python program through the
// source writes of source_write.go. Preview describes them for the review of the
// whole program, so the writes themselves ask nobody again.
type PythonMutationDoor struct {
	tctx  tools.ToolContext
	roots map[pythonRootKey]pythondocuments.HostRootConfig
	ops   pythondocuments.OperationLedger
	// taken holds what the reviewed changes take away until they are published.
	taken sourceview.Pending
}

type pythonRootKey struct {
	id     string
	branch string
}

// Taken holds what the changes of the program take away from files that the
// session has not read as they are.
func (d *PythonMutationDoor) Taken() *sourceview.Pending { return &d.taken }

// check returns the check of the content at target from the review of the
// program, or makes it where no review came to this file.
func (d *PythonMutationDoor) check(ctx context.Context, take taking, target mutationTarget) (sourceview.Checked, error) {
	if checked, held := d.taken.At(target.Abs); held {
		return checked, nil
	}
	checked, err := checkTaken(ctx, d.tctx, nil, take, target)
	if err == nil {
		d.taken.Hold(target.Abs, checked)
	}
	return checked, err
}

var _ pythondocuments.MutationDoor = (*PythonMutationDoor)(nil)

// SetOperationLedger attaches the ledger that records each disk change.
func (d *PythonMutationDoor) SetOperationLedger(ledger pythondocuments.OperationLedger) {
	d.ops = ledger
}

// opMade reports whether a part of a move is made: recorded so, or begun before
// a stop and landed.
func (d *PythonMutationDoor) opMade(ctx context.Context, want pythondocuments.OperationRecord, landed func() bool) (bool, error) {
	if want.OperationID == "" || d.ops == nil {
		return false, nil
	}
	rec, ok, err := d.ops.LoadOperation(ctx, want.OperationID)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}
	if err := rec.VerifyMatch(want); err != nil {
		return false, err
	}
	return rec.Status == pythondocuments.OperationCommitted || rec.Status == pythondocuments.OperationPending && landed(), nil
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

// decided returns the context of a change that was already reviewed. Only a loss
// that nobody accepted is still refused.
func (d *PythonMutationDoor) decided(unrecoverable bool) tools.ToolContext {
	return ReviewedPythonContext(d.tctx, unrecoverable)
}

// ReviewedPythonContext lets a change pass that was reviewed with the other
// changes of its program.
func ReviewedPythonContext(tc tools.ToolContext, unrecoverable bool) tools.ToolContext {
	tc.Effects.CheckMutationProgress = nil
	tc.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
		for _, change := range changes {
			if change.RecoveryLoss && !unrecoverable {
				return &toolrejection.ToolReject{Code: policycode.SourceRecoveryApprovalUnavailable, Data: map[string]any{"path": change.Path}}
			}
		}
		return nil
	}
	return tc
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
	return d.applyFile(ctx, req, nil)
}

// applyFile is ApplyFile for a file that a move may have brought there.
func (d *PythonMutationDoor) applyFile(ctx context.Context, req pythondocuments.PublishWriteRequest, moved *movedFile) (pythondocuments.PublishResult, error) {
	root, err := d.rootFor(req.Target)
	if err != nil {
		return pythondocuments.PublishResult{}, err
	}
	return pythondocuments.RunOperation(ctx, d.ops, req.Operation(), func() (pythondocuments.PublishResult, bool) { return d.writeLanded(ctx, req) }, func(markEffectStarted func()) (pythondocuments.PublishResult, error) {
		target := d.mutationTargetFor(root, req.Target.RelPath)
		checked := sourceview.NewEntry(target.Abs)
		if !req.Create {
			if checked, err = d.check(ctx, taking{}, target); err != nil {
				return pythondocuments.PublishResult{}, err
			}
		}
		var conflict *pythonruntime.RevisionConflict
		stage, _, err := stageAgentStream(ctx, d.decided(req.Unrecoverable), checked, agentStreamRequest{
			Mode:   newEntryMode(req.Mode),
			Target: target,
			Source: bytes.NewReader(req.Bytes),
			BeforeCommit: func(current fseffect.Target, _ fseffect.Result) error {
				if c := checkHeldTargetRevision(ctx, current, req.Target, req.BaseRevision); c != nil {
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
		markEffectStarted()
		res, err := stage.Commit(ctx, d.decided(req.Unrecoverable))
		if res.Publication.Committed() {
			recordOrigin(change)
		}
		if err != nil {
			return pythondocuments.PublishResult{Conflict: conflict}, err
		}
		d.recordWriteEdit(req.Target, target, created, beforeRaw, req.Bytes)
		d.taken.Report(ctx, d.tctx, target.Abs)
		var replaced syntaxhealth.Before
		if !created {
			text, ok := DecodeEditableText(beforeRaw)
			replaced = syntaxhealth.Before{Text: text, Exists: ok, Unknown: !ok || beforeRaw == nil}
		}
		if text, ok := DecodeEditableText(req.Bytes); ok {
			if moved != nil {
				d.tctx.MovedText(ctx, moved.path, target.Abs, moved.text, replaced)
				if created && (moved.text.Unknown || syntaxhealth.SameLanguage(ctx, moved.path, []byte(moved.text.Text), target.Abs, req.Bytes)) {
					replaced = moved.text
				}
			}
			d.tctx.WroteText(ctx, target.Abs, replaced, text)
		}
		return pythondocuments.PublishResult{
			CommittedRevision: landedRevision(root, req.Target, res.SHA256),
			BytesWritten:      res.Bytes,
		}, nil
	})
}

// RemovePath verifies the source base-revision precondition and removes the
// entry through removeAgentPath, recording a deletion edit only after
// a regular text file is removed.
func (d *PythonMutationDoor) RemovePath(ctx context.Context, req pythondocuments.PublishDeleteRequest) (pythondocuments.PublishResult, error) {
	root, err := d.rootFor(req.Target)
	if err != nil {
		return pythondocuments.PublishResult{}, err
	}
	return pythondocuments.RunOperation(ctx, d.ops, req.Operation(), func() (pythondocuments.PublishResult, bool) { return removalLanded(root, req.Target) }, func(markEffectStarted func()) (pythondocuments.PublishResult, error) {
		if c := checkLocationRevision(ctx, root.Dir, req.Target, req.BaseRevision); c != nil {
			return pythondocuments.PublishResult{Conflict: c}, &pythondocuments.RevisionConflictError{Conflict: *c}
		}
		target := d.mutationTargetFor(root, req.Target.RelPath)
		checked := sourceview.EmptyFolder(target.Abs)
		if !req.IsDir {
			if checked, err = d.check(ctx, taking{removes: true}, target); err != nil {
				return pythondocuments.PublishResult{}, err
			}
		}
		recordOrigin, err := evidence.BeginFileChanges(ctx)
		if err != nil {
			return pythondocuments.PublishResult{}, err
		}
		target.Begin = markEffectStarted
		kind := fseffect.RemoveFile
		if req.IsDir {
			kind = fseffect.RemoveFolder
		} else if info, statErr := os.Lstat(target.Abs); statErr == nil && info.Mode()&os.ModeSymlink != 0 {
			kind = fseffect.RemoveLink
		}
		err = removeAgentPath(ctx, d.decided(req.Unrecoverable), checked, target, kind, req.BaseRevision.DiskSHA256, nil, func(before agentFileEvidence) {
			d.recordDeleteEdit(req.Target, target, before)
		})
		if fseffect.OutcomeOf(err) == fseffect.Made {
			recordOrigin(evidence.FileChange{Kind: evidence.FileRemoved, Path: target.Abs, Folder: req.IsDir})
		}
		if err != nil {
			return pythondocuments.PublishResult{}, err
		}
		d.taken.Report(ctx, d.tctx, target.Abs)
		return removedEntry(req.Target), nil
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

// movedFile is a file that a move brings to another path with changes, as it was
// before them.
type movedFile struct {
	path string
	text syntaxhealth.Before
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

	if req.HasModifiedBytes {
		writeOpID := pythondocuments.StepOperationID(req.OperationID, "move_write")
		deleteOpID := pythondocuments.StepOperationID(req.OperationID, "move_delete")
		if sameFile || caseOnlySameFile {
			if c := checkLocationRevision(ctx, root.Dir, req.Source, req.SourceBaseRevision); c != nil {
				return pythondocuments.PublishResult{Conflict: c}, &pythondocuments.RevisionConflictError{Conflict: *c}
			}
			if err := moveAgentEntry(ctx, d.decided(req.Unrecoverable), sourceview.Renamed(to.Abs), from, to, req.Mode.IsDir(), deleteTreeSummary{}, nil); err != nil {
				return pythondocuments.PublishResult{}, err
			}
			return d.ApplyFile(ctx, pythondocuments.PublishWriteRequest{
				OperationID:         writeOpID,
				Unrecoverable:       req.Unrecoverable,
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
		writeReq := pythondocuments.PublishWriteRequest{
			OperationID:         writeOpID,
			Unrecoverable:       req.Unrecoverable,
			Target:              req.Target,
			BaseRevision:        req.TargetBaseRevision,
			Bytes:               req.Bytes,
			Mode:                req.Mode,
			Create:              req.TargetBaseRevision.Absent,
			OriginExternal:      req.OriginExternal,
			OriginURLs:          req.OriginURLs,
			HasOriginURLs:       req.HasOriginURLs,
			PreservedOriginPath: req.PreservedOriginPath,
		}
		writeDone, err := d.opMade(ctx, writeReq.Operation(), func() bool {
			_, landed := d.writeLanded(ctx, writeReq)
			return landed
		})
		if err != nil {
			return pythondocuments.PublishResult{}, err
		}
		deleteReq := pythondocuments.PublishDeleteRequest{
			OperationID:   deleteOpID,
			Unrecoverable: req.Unrecoverable,
			Target:        req.Source,
			BaseRevision:  req.SourceBaseRevision,
		}
		deleteDone, err := d.opMade(ctx, deleteReq.Operation(), func() bool { return entryAbsent(root, req.Source) })
		if err != nil {
			return pythondocuments.PublishResult{}, err
		}
		if !writeDone {
			// Validate both source and target revision preconditions BEFORE touching disk.
			if c := checkLocationRevision(ctx, root.Dir, req.Source, req.SourceBaseRevision); c != nil {
				return pythondocuments.PublishResult{Conflict: c}, &pythondocuments.RevisionConflictError{Conflict: *c}
			}
			if c := checkLocationRevision(ctx, root.Dir, req.Target, req.TargetBaseRevision); c != nil {
				return pythondocuments.PublishResult{Conflict: c}, &pythondocuments.RevisionConflictError{Conflict: *c}
			}
		}
		writeRes, err := d.applyFile(ctx, writeReq, &movedFile{path: from.Abs, text: textBeforeMove(ctx, from, nil)})
		if err != nil {
			return writeRes, err
		}
		// Before any still-pending source removal, verify the destination still
		// represents our committed move so we never delete the only remaining
		// source copy after an external writer modified or removed dst.
		if !deleteDone {
			if c := checkLocationRevision(ctx, root.Dir, req.Target, writeRes.CommittedRevision); c != nil {
				return pythondocuments.PublishResult{
					CommittedRevision: writeRes.CommittedRevision,
					BytesWritten:      writeRes.BytesWritten,
					Conflict:          c,
				}, &pythondocuments.RevisionConflictError{Conflict: *c}
			}
		}
		rmRes, rmErr := d.RemovePath(ctx, deleteReq)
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

	return pythondocuments.RunOperation(ctx, d.ops, req.Operation(), func() (pythondocuments.PublishResult, bool) { return renameLanded(ctx, root, req) }, func(markEffectStarted func()) (pythondocuments.PublishResult, error) {
		// Validate both source and target revision preconditions BEFORE touching disk.
		if c := checkLocationRevision(ctx, root.Dir, req.Source, req.SourceBaseRevision); c != nil {
			return pythondocuments.PublishResult{Conflict: c}, &pythondocuments.RevisionConflictError{Conflict: *c}
		}
		if !caseOnlySameFile {
			if c := checkLocationRevision(ctx, root.Dir, req.Target, req.TargetBaseRevision); c != nil {
				return pythondocuments.PublishResult{Conflict: c}, &pythondocuments.RevisionConflictError{Conflict: *c}
			}
		}
		checked := sourceview.Renamed(to.Abs)
		if !sameFile {
			var err error
			if checked, err = d.check(ctx, taking{}, to); err != nil {
				return pythondocuments.PublishResult{}, err
			}
		}
		to.Begin = markEffectStarted
		if err := moveAgentEntry(ctx, d.decided(req.Unrecoverable), checked, from, to, req.Mode.IsDir(), deleteTreeSummary{}, nil); err != nil {
			return pythondocuments.PublishResult{}, err
		}
		d.taken.Report(ctx, d.tctx, to.Abs)
		if req.Mode.IsDir() {
			return pythondocuments.PublishResult{
				CommittedRevision: landedRevision(root, req.Target, ""),
				BytesWritten:      0,
			}, nil
		}
		// The rename has landed on disk. Compute the post-rename digest by
		// streaming in fixed blocks; if reading fails or ctx ended after the
		// move already landed, report the landed revision (matching renameLanded)
		// rather than returning an error without a committed revision.
		sha := req.SourceBaseRevision.DiskSHA256
		if info, statErr := os.Lstat(to.Abs); statErr == nil && info.Mode()&os.ModeSymlink != 0 {
			if linkTarget, lerr := os.Readlink(to.Abs); lerr == nil {
				sha = pythondocuments.SHA256Hex([]byte(linkTarget))
			}
		} else if f, err := projectpaths.OpenForHost(to.Location.Root, to.Location.Rel); err == nil {
			if streamed, hashErr := streamFileSHA256(ctx, f); hashErr == nil {
				sha = streamed
			}
			_ = f.Close()
		}
		return pythondocuments.PublishResult{
			CommittedRevision: landedRevision(root, req.Target, sha),
			BytesWritten:      0,
		}, nil
	})
}

// MkdirPath creates a directory through mkdirAgentPath.
func (d *PythonMutationDoor) MkdirPath(ctx context.Context, req pythondocuments.PublishMkdirRequest) (pythondocuments.PublishResult, error) {
	root, err := d.rootFor(req.Target)
	if err != nil {
		return pythondocuments.PublishResult{}, err
	}
	return pythondocuments.RunOperation(ctx, d.ops, req.Operation(), func() (pythondocuments.PublishResult, bool) { return folderLanded(root, req.Target) }, func(markEffectStarted func()) (pythondocuments.PublishResult, error) {
		target := d.mutationTargetFor(root, req.Target.RelPath)
		target.Begin = markEffectStarted
		if _, err := mkdirAgentPathWithUmask(ctx, d.decided(false), target, newEntryMode(req.Mode)); err != nil {
			return pythondocuments.PublishResult{}, err
		}
		return pythondocuments.PublishResult{CommittedRevision: landedRevision(root, req.Target, "")}, nil
	})
}

const digestBlockBytes = 64 << 10

func streamFileSHA256(ctx context.Context, r io.Reader) (string, error) {
	h := sha256.New()
	buf := make([]byte, digestBlockBytes)
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		n, err := r.Read(buf)
		if n > 0 {
			_, _ = h.Write(buf[:n])
		}
		if err == io.EOF {
			return hex.EncodeToString(h.Sum(nil)), nil
		}
		if err != nil {
			return "", err
		}
	}
}

func checkEntryRevision(
	ctx context.Context,
	lstat func() (os.FileInfo, error),
	open func() (*os.File, error),
	readlink func() (string, error),
	target pythonruntime.CanonicalTarget,
	base pythondocuments.DocumentRevision,
) *pythonruntime.RevisionConflict {
	info, err := lstat()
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
	if info.Mode()&os.ModeSymlink != 0 {
		if readlink == nil {
			return &pythonruntime.RevisionConflict{
				Target:           target,
				ExpectedRevision: base.Identity(),
				ActualRevision:   "symlink-unreadable",
			}
		}
		linkTarget, err := readlink()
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
				ActualRevision:   "sha256=" + actualSHA,
			}
		}
		return nil
	}
	f, err := open()
	if err != nil {
		return &pythonruntime.RevisionConflict{
			Target:           target,
			ExpectedRevision: base.Identity(),
			ActualRevision:   fmt.Sprintf("open-error:%v", err),
		}
	}
	defer func() { _ = f.Close() }()
	actualSHA, err := streamFileSHA256(ctx, f)
	if err != nil {
		return &pythonruntime.RevisionConflict{
			Target:           target,
			ExpectedRevision: base.Identity(),
			ActualRevision:   fmt.Sprintf("read-error:%v", err),
		}
	}
	if actualSHA != base.DiskSHA256 {
		return &pythonruntime.RevisionConflict{
			Target:           target,
			ExpectedRevision: base.Identity(),
			ActualRevision:   "sha256=" + actualSHA,
		}
	}
	return nil
}

func checkHeldTargetRevision(
	ctx context.Context,
	current fseffect.Target,
	target pythonruntime.CanonicalTarget,
	base pythondocuments.DocumentRevision,
) *pythonruntime.RevisionConflict {
	return checkEntryRevision(ctx, current.Lstat, current.Open, nil, target, base)
}

func checkLocationRevision(
	ctx context.Context,
	rootDir string,
	target pythonruntime.CanonicalTarget,
	base pythondocuments.DocumentRevision,
) *pythonruntime.RevisionConflict {
	rel := filepath.FromSlash(target.RelPath)
	abs := filepath.Join(rootDir, rel)
	return checkEntryRevision(
		ctx,
		func() (os.FileInfo, error) { return os.Lstat(abs) },
		func() (*os.File, error) { return projectpaths.OpenForHost(rootDir, rel) },
		func() (string, error) { return os.Readlink(abs) },
		target,
		base,
	)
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
	return pythondocuments.RunOperation(ctx, d.ops, req.Operation(), func() (pythondocuments.PublishResult, bool) { return timesLanded(root, req) }, func(markEffectStarted func()) (pythondocuments.PublishResult, error) {
		target := d.mutationTargetFor(root, req.Target.RelPath)
		var conflict *pythonruntime.RevisionConflict
		err := timesAgentPathChecked(ctx, d.decided(false), target, req.Access, req.Modify, func(current fseffect.Target) error {
			if c := d.checkHeldMetadataRevision(ctx, current, req.Target, req.BaseRevision); c != nil {
				conflict = c
				return &pythondocuments.RevisionConflictError{Conflict: *c}
			}
			markEffectStarted()
			return nil
		})
		if err != nil {
			return pythondocuments.PublishResult{Conflict: conflict}, err
		}
		return pythondocuments.PublishResult{CommittedRevision: timedRevision(root, req)}, nil
	})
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
		if c := checkHeldTargetRevision(ctx, current, target, base); c != nil {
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
		if base.Version > 0 && doc.Revision != base.Version {
			return &pythonruntime.RevisionConflict{
				Target:           target,
				ExpectedRevision: base.Identity(),
				ActualRevision:   "doc=" + doc.ID + "|rev=" + matchedRev,
			}
		}
	}
	return nil
}
