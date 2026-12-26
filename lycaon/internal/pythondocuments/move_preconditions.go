package pythondocuments

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

// MovePlan captures the verified kinds, pinned source bytes, and routing
// decision produced by CheckMovePreconditions before any move side effect.
type MovePlan struct {
	SourceIsDir     bool
	SourceIsLink    bool
	SourceIsRegular bool
	SourceBytes     []byte
	SourceLinkSHA   string
	TargetOpen      bool
	UseEditor       bool
	Payload         []byte
}

// CheckMovePreconditions is the single precondition check shared by both
// RenamePath and the open-editor move path in PublishMove. It verifies both
// source and target kinds and revisions before any side effect occurs.
func CheckMovePreconditions(
	ctx context.Context,
	srcRootDir, dstRootDir string,
	req PublishMoveRequest,
	editor EditorBridge,
) (MovePlan, *pythonruntime.RevisionConflict, error) {
	var plan MovePlan
	srcRel := filepath.FromSlash(cleanRelPath(req.Source.RelPath))
	srcAbs := filepath.Join(srcRootDir, srcRel)
	srcInfo, srcErr := os.Lstat(srcAbs)
	if os.IsNotExist(srcErr) {
		if !req.SourceBaseRevision.Absent && req.SourceBaseRevision.HasIdentity() {
			c := &pythonruntime.RevisionConflict{
				Target:           req.Source,
				ExpectedRevision: req.SourceBaseRevision.Identity(),
				ActualRevision:   "absent",
			}
			return plan, c, &RevisionConflictError{Conflict: *c}
		}
		return plan, nil, pythonruntime.ErrnoENOENT
	}
	if srcErr != nil {
		return plan, nil, mapOSErrno(srcErr)
	}
	if req.SourceBaseRevision.Absent {
		c := &pythonruntime.RevisionConflict{
			Target:           req.Source,
			ExpectedRevision: req.SourceBaseRevision.Identity(),
			ActualRevision:   "exists",
		}
		return plan, c, &RevisionConflictError{Conflict: *c}
	}

	plan.SourceIsDir = srcInfo.IsDir()
	plan.SourceIsLink = srcInfo.Mode()&os.ModeSymlink != 0
	plan.SourceIsRegular = srcInfo.Mode().IsRegular()

	if plan.SourceIsRegular {
		data, c, err := readAndVerifyRegularFile(srcRootDir, srcRel, req.Source, req.SourceBaseRevision)
		if err != nil {
			return plan, c, err
		}
		plan.SourceBytes = data
	} else if plan.SourceIsLink {
		linkTarget, err := os.Readlink(srcAbs)
		if err != nil {
			return plan, nil, mapOSErrno(err)
		}
		linkSHA := SHA256Hex([]byte(linkTarget))
		plan.SourceLinkSHA = linkSHA
		if req.SourceBaseRevision.DiskSHA256 != "" && linkSHA != req.SourceBaseRevision.DiskSHA256 {
			c := &pythonruntime.RevisionConflict{
				Target:           req.Source,
				ExpectedRevision: req.SourceBaseRevision.Identity(),
				ActualRevision:   "rev=disk:" + linkSHA + "|sha256=" + linkSHA,
			}
			return plan, c, &RevisionConflictError{Conflict: *c}
		}
	}

	if err := verifyMoveTarget(ctx, dstRootDir, req, editor, &plan); err != nil {
		var rce *RevisionConflictError
		if errors.As(err, &rce) {
			c := rce.Conflict
			return plan, &c, err
		}
		return plan, nil, err
	}
	return plan, nil, nil
}

func verifyMoveTarget(
	ctx context.Context,
	dstRootDir string,
	req PublishMoveRequest,
	editor EditorBridge,
	plan *MovePlan,
) error {
	var (
		targetDraft EditorDraft
		targetOpen  bool
	)
	dstRelSlash := cleanRelPath(req.Target.RelPath)
	if editor != nil {
		var capErr error
		targetDraft, targetOpen, capErr = editor.CaptureDraft(ctx, req.Target.RootID, req.Target.Branch, dstRelSlash)
		if capErr != nil {
			return capErr
		}
	}
	plan.TargetOpen = targetOpen

	dstRel := filepath.FromSlash(dstRelSlash)
	dstAbs := filepath.Join(dstRootDir, dstRel)
	dstInfo, dstErr := os.Lstat(dstAbs)
	if dstErr != nil && !os.IsNotExist(dstErr) {
		return mapOSErrno(dstErr)
	}
	dstExists := dstErr == nil
	dstIsDir := dstExists && dstInfo.IsDir()
	dstIsLink := dstExists && dstInfo.Mode()&os.ModeSymlink != 0

	// POSIX rename kind rules apply identically whether the target is open or closed.
	if plan.SourceIsDir {
		if (dstExists && !dstIsDir) || (!dstExists && targetOpen) {
			return pythonruntime.ErrnoENOTDIR
		}
		if dstIsDir {
			entries, readErr := os.ReadDir(dstAbs)
			if readErr != nil {
				return mapOSErrno(readErr)
			}
			if len(entries) > 0 {
				return pythonruntime.ErrnoEEXIST
			}
		}
	} else if dstIsDir {
		return pythonruntime.ErrnoEISDIR
	}

	// Verify target revision against open editor state or disk state.
	if targetOpen && !dstIsDir && !dstIsLink {
		currentRev := RevisionFromEditorDraft(req.Target.RootID, req.Target.Branch, targetDraft)
		if req.TargetBaseRevision.HasIdentity() && !currentRev.Matches(req.TargetBaseRevision) {
			return &RevisionConflictError{Conflict: pythonruntime.RevisionConflict{
				Target:           req.Target,
				ExpectedRevision: req.TargetBaseRevision.Identity(),
				ActualRevision:   currentRev.Identity(),
			}}
		}
	} else if !dstExists {
		if !req.TargetBaseRevision.Absent && req.TargetBaseRevision.HasIdentity() {
			return &RevisionConflictError{Conflict: pythonruntime.RevisionConflict{
				Target:           req.Target,
				ExpectedRevision: req.TargetBaseRevision.Identity(),
				ActualRevision:   "absent",
			}}
		}
	} else {
		if req.TargetBaseRevision.Absent {
			return &RevisionConflictError{Conflict: pythonruntime.RevisionConflict{
				Target:           req.Target,
				ExpectedRevision: req.TargetBaseRevision.Identity(),
				ActualRevision:   "exists",
			}}
		}
		if !dstIsDir && !dstIsLink && req.TargetBaseRevision.DiskSHA256 != "" {
			if _, _, err := readAndVerifyRegularFile(dstRootDir, dstRel, req.Target, req.TargetBaseRevision); err != nil {
				return err
			}
		}
	}

	// Only an ordinary regular file onto an ordinary open editor document takes
	// the editor move path; folders and links always go through RenamePath.
	if plan.SourceIsRegular && targetOpen && !dstIsDir && !dstIsLink {
		plan.UseEditor = true
		if req.HasModifiedBytes {
			plan.Payload = req.Bytes
		} else {
			plan.Payload = plan.SourceBytes
		}
	}
	return nil
}

// CheckMoveSourceRevision re-verifies the move source right before writing the
// destination after review, preventing writes when the source changed during review.
func CheckMoveSourceRevision(
	srcRootDir string,
	source pythonruntime.CanonicalTarget,
	base DocumentRevision,
) (*pythonruntime.RevisionConflict, error) {
	srcRel := filepath.FromSlash(cleanRelPath(source.RelPath))
	srcAbs := filepath.Join(srcRootDir, srcRel)
	info, err := os.Lstat(srcAbs)
	if os.IsNotExist(err) {
		c := &pythonruntime.RevisionConflict{
			Target:           source,
			ExpectedRevision: base.Identity(),
			ActualRevision:   "absent",
		}
		return c, &RevisionConflictError{Conflict: *c}
	}
	if err != nil {
		return nil, mapOSErrno(err)
	}
	if !info.Mode().IsRegular() {
		c := &pythonruntime.RevisionConflict{
			Target:           source,
			ExpectedRevision: base.Identity(),
			ActualRevision:   "non-regular",
		}
		return c, &RevisionConflictError{Conflict: *c}
	}
	_, c, err := readAndVerifyRegularFile(srcRootDir, srcRel, source, base)
	return c, err
}

func readAndVerifyRegularFile(
	rootDir, rel string,
	target pythonruntime.CanonicalTarget,
	base DocumentRevision,
) ([]byte, *pythonruntime.RevisionConflict, error) {
	f, err := fseffect.OpenRead(fseffect.Location{Root: rootDir, Rel: rel})
	if err != nil {
		c := &pythonruntime.RevisionConflict{
			Target:           target,
			ExpectedRevision: base.Identity(),
			ActualRevision:   fmt.Sprintf("open-error:%v", err),
		}
		return nil, c, &RevisionConflictError{Conflict: *c}
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(f)
	if err != nil {
		c := &pythonruntime.RevisionConflict{
			Target:           target,
			ExpectedRevision: base.Identity(),
			ActualRevision:   fmt.Sprintf("read-error:%v", err),
		}
		return nil, c, &RevisionConflictError{Conflict: *c}
	}
	if base.DiskSHA256 != "" {
		actualSHA := SHA256Hex(data)
		if actualSHA != base.DiskSHA256 {
			c := &pythonruntime.RevisionConflict{
				Target:           target,
				ExpectedRevision: base.Identity(),
				ActualRevision:   "rev=disk:" + actualSHA + "|sha256=" + actualSHA,
			}
			return nil, c, &RevisionConflictError{Conflict: *c}
		}
	}
	return data, nil, nil
}
