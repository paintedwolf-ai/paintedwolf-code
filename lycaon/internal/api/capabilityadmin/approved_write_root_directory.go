package capabilityadmin

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/osrefusal"
)

// ApprovalSetupError reports that an approved filesystem creation could not be
// set up. Nothing was allowed or run and the checkpoint remains open.
type ApprovalSetupError struct {
	Path    string
	File    bool
	Refusal osrefusal.Refusal
	Reason  string
	Err     error
}

func (e *ApprovalSetupError) Error() string {
	if e == nil {
		return ""
	}
	if e.Err != nil {
		return fmt.Sprintf("approval setup for %s failed: %v", e.Path, e.Err)
	}
	return fmt.Sprintf("approval setup for %s failed: %s", e.Path, e.Reason)
}

func (e *ApprovalSetupError) Unwrap() error { return e.Err }

func approvalSetupError(entry hitl.ApprovedWriteRootCreation, reason string, err error) error {
	ref, _ := osrefusal.Classify(err, filepath.Dir(entry.Path))
	if ref.Path == "" && ref.Kind != osrefusal.KindNone {
		ref.Path = entry.Path
	}
	return &ApprovalSetupError{
		Path:    entry.Path,
		File:    entry.File,
		Refusal: ref,
		Reason:  reason,
		Err:     err,
	}
}

func realizeApprovedCreations(
	ctx context.Context,
	entries []hitl.ApprovedWriteRootCreation,
	roots []string,
) (map[string]string, map[string]bool, func(), error) {
	createdIDs := make(map[string]string, len(entries))
	createdFiles := make(map[string]bool, len(entries))
	var undos []func()
	undoEntries := func() {
		for i := len(undos) - 1; i >= 0; i-- {
			undos[i]()
		}
	}
	for _, entry := range entries {
		if createdIDs[entry.Path] != "" || !creationCoveredByRoots(entry, roots) {
			undoEntries()
			return nil, nil, nil, approvalSetupError(entry, "creation entry is not covered by approved write roots", nil)
		}
		parentID := entry.ParentIdentity
		if parentID == "" {
			parentID = createdIDs[filepath.Dir(entry.Path)]
		}
		id, undo, err := realizeApprovedEntry(ctx, entry, parentID)
		if err != nil {
			undoEntries()
			return nil, nil, nil, err
		}
		createdIDs[entry.Path] = id
		if entry.File {
			createdFiles[entry.Path] = true
		}
		if undo != nil {
			undos = append(undos, undo)
		}
	}
	return createdIDs, createdFiles, undoEntries, nil
}

func creationCoveredByRoots(entry hitl.ApprovedWriteRootCreation, roots []string) bool {
	for _, root := range roots {
		if fspath.PathAtOrUnder(entry.Path, root) {
			return true
		}
		if !entry.File && fspath.PathAtOrUnder(root, entry.Path) {
			return true
		}
	}
	return false
}
func realizeApprovedEntry(ctx context.Context, entry hitl.ApprovedWriteRootCreation, parentID string) (string, func(), error) {
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	if !filepath.IsAbs(entry.Path) || filepath.Clean(entry.Path) != entry.Path || parentID == "" {
		return "", nil, approvalSetupError(entry, "invalid approved creation target", nil)
	}
	if entry.File {
		if confine.ControlPlaneWriteDenied(entry.Path) {
			return "", nil, approvalSetupError(entry, "approved file no longer passes the write boundary", nil)
		}
	} else {
		if refused, _ := confine.GrantedWriteRootRefused(entry.Path, ""); refused {
			return "", nil, approvalSetupError(entry, "approved directory no longer passes the write boundary", nil)
		}
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(entry.Path))
	if err != nil || filepath.Join(parent, filepath.Base(entry.Path)) != entry.Path {
		return "", nil, approvalSetupError(entry, "approved creation parent changed", err)
	}
	if hitl.RestoringChatGrant(ctx) {
		return "", nil, approvalSetupError(entry, "created entry authority requires fresh review after restart", nil)
	}
	loc := fseffect.Location{Root: parent, Rel: filepath.Base(entry.Path)}
	if entry.File {
		mode := os.FileMode(0o666)
		if confine.ClassifyBlockedWrite(entry.Path).Kind != confine.WriteSubjectOrdinary {
			mode = 0o600
		}
		identity, undo, err := fseffect.CreateApprovedFile(loc, parentID, mode)
		if err != nil {
			return "", nil, approvalSetupError(entry, "create approved file", err)
		}
		return identity, undo, nil
	}
	identity, undo, err := fseffect.MkdirApproved(loc, parentID, 0o700)
	if err != nil {
		return "", nil, approvalSetupError(entry, "create approved directory", err)
	}
	return identity, undo, nil
}
