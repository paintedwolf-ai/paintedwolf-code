package capabilityadmin

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/hitl"
)

type pathAccessOps struct {
	evalSymlinks       func(string) (string, error)
	lstat              func(string) (os.FileInfo, error)
	entryIdentity      func(string) (string, error)
	fileIdentity       func(*os.File) (string, error)
	openDir            func(string) (*os.File, error)
	mkdirApproved      func(fseffect.Location, string) (string, func(), error)
	createApprovedFile func(fseffect.Location, string, os.FileMode) (string, func(), error)
}

func defaultPathAccessOps(override *pathAccessOps) pathAccessOps {
	ops := pathAccessOps{
		evalSymlinks:       filepath.EvalSymlinks,
		lstat:              os.Lstat,
		entryIdentity:      fspath.EntryIdentity,
		fileIdentity:       fspath.FileIdentity,
		openDir:            os.Open,
		mkdirApproved:      fseffect.MkdirApproved,
		createApprovedFile: fseffect.CreateApprovedFile,
	}
	if override == nil {
		return ops
	}
	if override.evalSymlinks != nil {
		ops.evalSymlinks = override.evalSymlinks
	}
	if override.lstat != nil {
		ops.lstat = override.lstat
	}
	if override.entryIdentity != nil {
		ops.entryIdentity = override.entryIdentity
	}
	if override.fileIdentity != nil {
		ops.fileIdentity = override.fileIdentity
	}
	if override.openDir != nil {
		ops.openDir = override.openDir
	}
	if override.mkdirApproved != nil {
		ops.mkdirApproved = override.mkdirApproved
	}
	if override.createApprovedFile != nil {
		ops.createApprovedFile = override.createApprovedFile
	}
	return ops
}

func realizeApprovedCreations(
	ctx context.Context,
	entries []hitl.ApprovedWriteRootCreation,
	roots []string,
	ops pathAccessOps,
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
			return nil, nil, nil, fmt.Errorf("creation entry is not covered by approved write roots")
		}
		parentID := entry.ParentIdentity
		if parentID == "" {
			parentID = createdIDs[filepath.Dir(entry.Path)]
		}
		id, undo, err := realizeApprovedEntry(ctx, entry, parentID, ops)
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
		if confine.PathAtOrUnder(entry.Path, root) {
			return true
		}
		if !entry.File && confine.PathAtOrUnder(root, entry.Path) {
			return true
		}
	}
	return false
}

func realizeApprovedEntry(ctx context.Context, entry hitl.ApprovedWriteRootCreation, parentID string, ops pathAccessOps) (string, func(), error) {
	if err := ctx.Err(); err != nil {
		return "", nil, err
	}
	if !filepath.IsAbs(entry.Path) || filepath.Clean(entry.Path) != entry.Path || parentID == "" {
		return "", nil, fmt.Errorf("invalid approved creation target")
	}
	if entry.File {
		if confine.ControlPlaneWriteDenied(entry.Path) {
			return "", nil, fmt.Errorf("approved file no longer passes the write boundary")
		}
	} else {
		if refused, _ := confine.GrantedWriteRootRefused(entry.Path); refused {
			return "", nil, fmt.Errorf("approved directory no longer passes the write boundary")
		}
	}
	parentDir := filepath.Dir(entry.Path)
	parentInfo, lstatErr := ops.lstat(parentDir)
	if lstatErr != nil {
		return "", nil, classifyParentError(parentDir, lstatErr)
	}
	if parentInfo.Mode()&os.ModeSymlink != 0 {
		return "", nil, &hitl.PathAccessRecoveryError{
			Reason: hitl.PathRecoverySymlinkSubstituted,
			Path:   parentDir,
		}
	}
	if !parentInfo.IsDir() {
		return "", nil, &hitl.PathAccessRecoveryError{
			Reason: hitl.PathRecoveryParentReplaced,
			Path:   parentDir,
		}
	}
	parent, err := ops.evalSymlinks(parentDir)
	if err != nil {
		return "", nil, classifyParentError(parentDir, err)
	}
	if filepath.Join(parent, filepath.Base(entry.Path)) != entry.Path {
		return "", nil, &hitl.PathAccessRecoveryError{
			Reason: hitl.PathRecoverySymlinkSubstituted,
			Path:   parentDir,
		}
	}
	if hitl.RestoringChatGrant(ctx) {
		return "", nil, fmt.Errorf("created entry authority requires fresh review after restart")
	}
	loc := fseffect.Location{Root: parent, Rel: filepath.Base(entry.Path)}
	if entry.File {
		mode := os.FileMode(0o666)
		if confine.ClassifyBlockedWrite(entry.Path).Kind != confine.WriteSubjectOrdinary {
			mode = 0o600
		}
		identity, undo, err := ops.createApprovedFile(loc, parentID, mode)
		if err != nil {
			return "", nil, classifyCreationError(entry.Path, err)
		}
		return identity, undo, nil
	}
	identity, undo, err := ops.mkdirApproved(loc, parentID)
	if err != nil {
		return "", nil, classifyCreationError(entry.Path, err)
	}
	return identity, undo, nil
}

// revalidateCheckedPath verifies that an existing path bound at offer time
// still exists, is accessible, has not been replaced or substituted with a
// symlink, and retains its checked filesystem identity before a grant persists.
// For directories, identity is verified on a held open descriptor and returned
// so the caller can carry DirectoryIdentity through ApplyGrant.
func revalidateCheckedPath(path string, tree bool, expectedID string, ops pathAccessOps) (string, error) {
	if expectedID == "" {
		return "", &hitl.PathAccessRecoveryError{
			Reason: hitl.PathRecoveryUnavailable,
			Path:   path,
		}
	}
	info, err := ops.lstat(path)
	if err != nil {
		return "", classifyTargetError(path, err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", &hitl.PathAccessRecoveryError{
			Reason: hitl.PathRecoverySymlinkSubstituted,
			Path:   path,
		}
	}
	if tree && !info.IsDir() {
		return "", &hitl.PathAccessRecoveryError{
			Reason: hitl.PathRecoveryTargetReplaced,
			Path:   path,
		}
	}
	resolved, err := ops.evalSymlinks(path)
	if err != nil {
		return "", classifyTargetError(path, err)
	}
	if resolved != path {
		return "", &hitl.PathAccessRecoveryError{
			Reason: hitl.PathRecoverySymlinkSubstituted,
			Path:   path,
		}
	}
	if tree {
		f, openErr := ops.openDir(path)
		if openErr != nil {
			return "", classifyTargetError(path, openErr)
		}
		defer func() { _ = f.Close() }()
		fdInfo, statErr := f.Stat()
		if statErr != nil {
			return "", classifyTargetError(path, statErr)
		}
		if !fdInfo.IsDir() {
			return "", &hitl.PathAccessRecoveryError{
				Reason: hitl.PathRecoveryTargetReplaced,
				Path:   path,
			}
		}
		actualID, idErr := ops.fileIdentity(f)
		if idErr != nil {
			return "", classifyTargetError(path, idErr)
		}
		if actualID != expectedID {
			return "", &hitl.PathAccessRecoveryError{
				Reason: hitl.PathRecoveryTargetReplaced,
				Path:   path,
			}
		}
		return actualID, nil
	}
	actualID, err := ops.entryIdentity(path)
	if err != nil {
		return "", classifyTargetError(path, err)
	}
	if actualID != expectedID {
		return "", &hitl.PathAccessRecoveryError{
			Reason: hitl.PathRecoveryTargetReplaced,
			Path:   path,
		}
	}
	return actualID, nil
}

func classifyParentError(parentPath string, err error) error {
	switch {
	case errors.Is(err, fseffect.ErrSymlink):
		return &hitl.PathAccessRecoveryError{Reason: hitl.PathRecoverySymlinkSubstituted, Path: parentPath, Err: err}
	case errors.Is(err, fseffect.ErrPostcondition):
		return &hitl.PathAccessRecoveryError{Reason: hitl.PathRecoveryParentReplaced, Path: parentPath, Err: err}
	case errors.Is(err, fs.ErrNotExist):
		return &hitl.PathAccessRecoveryError{Reason: hitl.PathRecoveryParentMissing, Path: parentPath, Err: err}
	case errors.Is(err, fs.ErrPermission):
		return &hitl.PathAccessRecoveryError{Reason: hitl.PathRecoveryParentInaccessible, Path: parentPath, Err: err}
	default:
		return &hitl.PathAccessRecoveryError{Reason: hitl.PathRecoveryUnavailable, Path: parentPath, Err: err}
	}
}

func classifyCreationError(targetPath string, err error) error {
	switch {
	case errors.Is(err, fseffect.ErrSymlink):
		return &hitl.PathAccessRecoveryError{Reason: hitl.PathRecoverySymlinkSubstituted, Path: targetPath, Err: err}
	case errors.Is(err, fseffect.ErrPostcondition):
		return &hitl.PathAccessRecoveryError{Reason: hitl.PathRecoveryParentReplaced, Path: targetPath, Err: err}
	case errors.Is(err, fs.ErrNotExist):
		return &hitl.PathAccessRecoveryError{Reason: hitl.PathRecoveryParentMissing, Path: targetPath, Err: err}
	case errors.Is(err, fs.ErrPermission):
		return &hitl.PathAccessRecoveryError{Reason: hitl.PathRecoveryParentInaccessible, Path: targetPath, Err: err}
	case errors.Is(err, fs.ErrExist):
		return &hitl.PathAccessRecoveryError{Reason: hitl.PathRecoveryAlreadyExists, Path: targetPath, Err: err}
	default:
		return &hitl.PathAccessRecoveryError{Reason: hitl.PathRecoveryCreateFailed, Path: targetPath, Err: err}
	}
}

func classifyTargetError(targetPath string, err error) error {
	switch {
	case errors.Is(err, fseffect.ErrSymlink):
		return &hitl.PathAccessRecoveryError{Reason: hitl.PathRecoverySymlinkSubstituted, Path: targetPath, Err: err}
	case errors.Is(err, fseffect.ErrPostcondition):
		return &hitl.PathAccessRecoveryError{Reason: hitl.PathRecoveryTargetReplaced, Path: targetPath, Err: err}
	case errors.Is(err, fs.ErrNotExist):
		return &hitl.PathAccessRecoveryError{Reason: hitl.PathRecoveryTargetMissing, Path: targetPath, Err: err}
	case errors.Is(err, fs.ErrPermission):
		return &hitl.PathAccessRecoveryError{Reason: hitl.PathRecoveryTargetInaccessible, Path: targetPath, Err: err}
	default:
		return &hitl.PathAccessRecoveryError{Reason: hitl.PathRecoveryUnavailable, Path: targetPath, Err: err}
	}
}
