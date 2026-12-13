package hitl

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/pathgrant"
)

// PathAccessRecoveryReason classifies why an approved file-access target could
// not be revalidated or realized at submission time.
type PathAccessRecoveryReason string

const (
	PathRecoveryParentMissing      PathAccessRecoveryReason = "parent_missing"
	PathRecoveryParentReplaced     PathAccessRecoveryReason = "parent_replaced"
	PathRecoveryParentInaccessible PathAccessRecoveryReason = "parent_inaccessible"
	PathRecoverySymlinkSubstituted PathAccessRecoveryReason = "symlink_substituted"
	PathRecoveryTargetMissing      PathAccessRecoveryReason = "target_missing"
	PathRecoveryTargetReplaced     PathAccessRecoveryReason = "target_replaced"
	PathRecoveryTargetInaccessible PathAccessRecoveryReason = "target_inaccessible"
	PathRecoveryAlreadyExists      PathAccessRecoveryReason = "already_exists"
	PathRecoveryCreateFailed       PathAccessRecoveryReason = "create_failed"
	PathRecoveryUnavailable        PathAccessRecoveryReason = "path_unavailable"
)

// PathAccessRecoveryError is a typed, actionable failure returned when a
// path-access approval target disappeared, changed identity, became
// inaccessible, or was replaced by a symlink before submission.
type PathAccessRecoveryError struct {
	Reason PathAccessRecoveryReason
	Path   string
	Err    error
}

func (e *PathAccessRecoveryError) Error() string {
	if e == nil {
		return "path access unavailable"
	}
	if e.Err != nil {
		return fmt.Sprintf("path access %s (%s): %v", e.Reason, e.Path, e.Err)
	}
	return fmt.Sprintf("path access %s (%s)", e.Reason, e.Path)
}

func (e *PathAccessRecoveryError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// UserMessage returns a sentence-case explanation suitable for the approval card.
func (e *PathAccessRecoveryError) UserMessage() string {
	if e == nil {
		return "This path is no longer available for approval."
	}
	switch e.Reason {
	case PathRecoveryParentMissing:
		return "The parent folder disappeared before this approval was applied."
	case PathRecoveryParentReplaced:
		return "The parent folder was replaced before this approval was applied."
	case PathRecoveryParentInaccessible:
		return "The parent folder is not accessible."
	case PathRecoverySymlinkSubstituted:
		return "The path or its parent was replaced with a symbolic link."
	case PathRecoveryTargetMissing:
		return "This path disappeared before the approval was applied."
	case PathRecoveryTargetReplaced:
		return "This path was replaced before the approval was applied."
	case PathRecoveryTargetInaccessible:
		return "This path is not accessible."
	case PathRecoveryAlreadyExists:
		return "This path was created before the approval was applied."
	default:
		return "This path could not be prepared for approval."
	}
}

// CapturePathIdentities checks up-front accessibility for subject and binds
// each existing path in its rung chain to its current filesystem identity.
// If the subject itself (or its creation parent) cannot be accessed due to
// missing, permission, symlink, or filesystem error, a typed
// *PathAccessRecoveryError is returned.
func CapturePathIdentities(s pathgrant.Subject) (map[string]string, error) {
	identities := make(map[string]string, len(s.Rungs))
	// Check the target itself when no missing entries are planned.
	if len(s.Create) == 0 {
		info, err := os.Lstat(s.Path)
		if err != nil {
			reason := PathRecoveryUnavailable
			if errors.Is(err, fs.ErrNotExist) {
				reason = PathRecoveryTargetMissing
			} else if errors.Is(err, fs.ErrPermission) {
				reason = PathRecoveryTargetInaccessible
			}
			return nil, &PathAccessRecoveryError{Reason: reason, Path: s.Path, Err: err}
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, &PathAccessRecoveryError{Reason: PathRecoverySymlinkSubstituted, Path: s.Path}
		}
		id, idErr := fspath.EntryIdentity(s.Path)
		if idErr != nil {
			return nil, &PathAccessRecoveryError{Reason: PathRecoveryTargetInaccessible, Path: s.Path, Err: idErr}
		}
		identities[s.Path] = id
	} else {
		parentPath := filepath.Dir(s.Create[0])
		info, err := os.Lstat(parentPath)
		if err != nil {
			reason := PathRecoveryParentInaccessible
			if errors.Is(err, fs.ErrNotExist) {
				reason = PathRecoveryParentMissing
			}
			return nil, &PathAccessRecoveryError{Reason: reason, Path: parentPath, Err: err}
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return nil, &PathAccessRecoveryError{Reason: PathRecoverySymlinkSubstituted, Path: parentPath}
		}
		if !info.IsDir() {
			return nil, &PathAccessRecoveryError{Reason: PathRecoveryParentReplaced, Path: parentPath}
		}
		id, idErr := fspath.EntryIdentity(parentPath)
		if idErr != nil {
			return nil, &PathAccessRecoveryError{Reason: PathRecoveryParentInaccessible, Path: parentPath, Err: idErr}
		}
		identities[parentPath] = id
	}
	for _, rungPath := range s.Rungs {
		if _, seen := identities[rungPath]; seen {
			continue
		}
		info, err := os.Lstat(rungPath)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			continue
		}
		if id, idErr := fspath.EntryIdentity(rungPath); idErr == nil && id != "" {
			identities[rungPath] = id
		}
	}
	if len(identities) == 0 {
		return nil, nil
	}
	return identities, nil
}
