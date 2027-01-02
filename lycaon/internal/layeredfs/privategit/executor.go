package privategit

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/gitexec"
)

// GitExecutor executes host repository operations against a view's private Git state offline.
// It never reaches a remote: Git refuses every transport it runs, and it tells Git directly
// where the repository, worktree, and object stores live rather than trusting worker-writable
// control files such as objects/info/alternates, commondir, info/grafts, or refs/replace.
type GitExecutor struct {
	mgr    *Manager
	viewID string
}

// NewGitExecutor constructs a GitExecutor for viewID.
func NewGitExecutor(mgr *Manager, viewID string) *GitExecutor {
	return &GitExecutor{mgr: mgr, viewID: viewID}
}

// Run executes a Git command in repoRel ("." for primary repo or submodule path) within the view.
func (e *GitExecutor) Run(ctx context.Context, repoRel string, args ...string) (string, error) {
	return executeViewGitCommand(ctx, e, repoRel, args)
}

func executeViewGitCommand(
	ctx context.Context,
	e *GitExecutor,
	repoRel string,
	args []string,
) (string, error) {
	if len(args) == 0 {
		return "", fmt.Errorf("privategit: git subcommand is required")
	}
	view, err := getManagedView(e.mgr, e.viewID)
	if err != nil {
		return "", err
	}
	if !view.materialized {
		if err := verifyActiveMountedView(e.mgr, view, "", ""); err != nil {
			return "", err
		}
	}
	repoRel = cleanSlashRel(repoRel)
	if err := openForHost(ctx, e.mgr, view, repoRel); err != nil {
		return "", err
	}

	targetWT := view.worktreeDir
	if repoRel != "." {
		targetWT = filepath.Join(view.worktreeDir, filepath.FromSlash(repoRel))
	}

	privGitDir, err := readyPrivateGitDir(ctx, e.mgr, e.viewID, repoRel)
	if err != nil {
		return "", err
	}

	if err := syncViewGitOverlay(view); err != nil {
		return "", err
	}

	opened, err := openViewRepo(e.mgr, view, privGitDir)
	if err != nil {
		return "", err
	}
	defer opened.close()
	if _, _, err := readBoundedRegularFromRoot(opened.root, "config", maxGitMetadataBytes); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", err
	}

	hostObjDir, err := os.MkdirTemp(e.mgr.store.RootDir(), "exec-objects-*")
	if err != nil {
		return "", fmt.Errorf("privategit: create host object staging dir: %w", err)
	}
	defer func() { _ = os.RemoveAll(hostObjDir) }()

	existingObjects, err := stagePrivateObjects(opened.root, hostObjDir)
	if err != nil {
		return "", err
	}
	hostAlternates := append([]string{e.mgr.store.ObjectsDir()}, presentObjectDirs(view.projectObjects(repoRel))...)

	out, code, runErr := gitexec.Run(ctx, targetWT, args, gitexec.Opts{
		Profile:             gitexec.ProfileHermetic,
		Offline:             true,
		GitDir:              privGitDir,
		CommonDir:           privGitDir,
		WorkTree:            targetWT,
		ObjectDir:           hostObjDir,
		AlternateObjectDirs: hostAlternates,
		DisableGrafts:       true,
		NoReplaceObjects:    true,
		Identity: &gitexec.Identity{
			Name:      "Painted Wolf Worker",
			Email:     "worker@paintedwolf.dev",
			Timestamp: time.Now(),
		},
		ExtraConfig: []string{
			"repack.writeBitmaps=false",
			"gc.auto=0",
		},
	})

	writtenBytes, syncErr := copyNewHostObjects(e.mgr.store.RootDir(), filepath.Base(hostObjDir), existingObjects, opened.root)
	if writtenBytes > 0 {
		e.mgr.store.RecordPrivateWriteBytes(writtenBytes)
	}

	// A failed operation can still have updated refs or the index.
	if runErr != nil || code != 0 {
		runErr = fmt.Errorf("git %v failed (exit %d): %w: %s", args, code, runErr, strings.TrimSpace(string(out)))
	}
	return string(out), errors.Join(runErr, syncErr, opened.unchanged(), retainNewPrivateObjects(context.WithoutCancel(ctx), e.mgr, view, repoRel))
}

// stagePrivateObjects copies loose object fanouts and packs from the worker's repository into a
// host-owned directory, skipping objects/info (including alternates) and refusing symlinks.
func stagePrivateObjects(repoRoot *os.Root, hostObjDir string) (map[string]struct{}, error) {
	staged := make(map[string]struct{})
	objects, err := openFolderIn(repoRoot, "objects")
	if errors.Is(err, fs.ErrNotExist) {
		return staged, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = objects.Close() }()

	entries, err := fs.ReadDir(objects.FS(), ".")
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == "info" {
			continue
		}
		if name != "pack" && (len(name) != 2 || !isHexString(name)) {
			continue
		}
		sub, err := openFolderIn(objects, name)
		if err != nil {
			return nil, err
		}
		err = stageObjectSubdir(sub, name, filepath.Join(hostObjDir, name), staged)
		_ = sub.Close()
		if err != nil {
			return nil, err
		}
	}
	return staged, nil
}

func stageObjectSubdir(src *os.Root, subName, dstDir string, staged map[string]struct{}) error {
	entries, err := fs.ReadDir(src.FS(), ".")
	if err != nil {
		return err
	}
	if len(entries) == 0 {
		return nil
	}
	if err := os.MkdirAll(dstDir, 0o700); err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.Type()&fs.ModeSymlink != 0 {
			return errNotFollowed
		}
		if entry.IsDir() {
			continue
		}
		f, _, err := openRegularFromRoot(src, entry.Name())
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		dstPath := filepath.Join(dstDir, entry.Name())
		_, replaceErr := fseffect.Replace(fseffect.ReplaceRequest{
			Location: fseffect.PathLocation(dstPath),
			Source:   f,
			Mode:     0o600,
			DirMode:  0o700,
		})
		if err := errors.Join(replaceErr, f.Close()); err != nil {
			return err
		}
		staged[path.Join(subName, entry.Name())] = struct{}{}
	}
	return nil
}

// copyNewHostObjects copies object files created by Git inside hostObjDir back into the repository's
// objects directory through its opened root, never following symlinks or writing objects/info.
func copyNewHostObjects(storeRoot, hostObjBase string, existing map[string]struct{}, repoRoot *os.Root) (int64, error) {
	hostObjRoot, err := openFolderBelow(storeRoot, hostObjBase)
	if err != nil {
		return 0, err
	}
	defer func() { _ = hostObjRoot.Close() }()

	if err := repoRoot.Mkdir("objects", 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
		return 0, err
	}
	dstObjects, err := openFolderIn(repoRoot, "objects")
	if err != nil {
		return 0, err
	}
	defer func() { _ = dstObjects.Close() }()

	entries, err := fs.ReadDir(hostObjRoot.FS(), ".")
	if err != nil {
		return 0, err
	}
	var written int64
	for _, entry := range entries {
		name := entry.Name()
		if name == "info" || (name != "pack" && (len(name) != 2 || !isHexString(name))) {
			continue
		}
		srcSub, err := openFolderIn(hostObjRoot, name)
		if err != nil {
			return written, err
		}
		n, err := copyNewObjectSubdir(srcSub, name, existing, dstObjects)
		_ = srcSub.Close()
		written += n
		if err != nil {
			return written, err
		}
	}
	return written, nil
}

func copyNewObjectSubdir(srcSub *os.Root, subName string, existing map[string]struct{}, dstObjects *os.Root) (int64, error) {
	entries, err := fs.ReadDir(srcSub.FS(), ".")
	if err != nil {
		return 0, err
	}
	var dstSub *os.Root
	defer func() {
		if dstSub != nil {
			_ = dstSub.Close()
		}
	}()
	var written int64
	for _, entry := range entries {
		if entry.IsDir() || entry.Type()&fs.ModeSymlink != 0 {
			continue
		}
		key := path.Join(subName, entry.Name())
		if _, known := existing[key]; known {
			continue
		}
		if dstSub == nil {
			if err := dstObjects.Mkdir(subName, 0o755); err != nil && !errors.Is(err, fs.ErrExist) {
				return written, err
			}
			dstSub, err = openFolderIn(dstObjects, subName)
			if err != nil {
				return written, err
			}
		}
		f, _, err := openRegularFromRoot(srcSub, entry.Name())
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return written, err
		}
		out, err := dstSub.OpenFile(entry.Name(), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o444)
		if errors.Is(err, fs.ErrExist) {
			_ = f.Close()
			continue
		}
		if err != nil {
			_ = f.Close()
			return written, err
		}
		n, copyErr := io.Copy(out, f)
		closeErr := errors.Join(f.Close(), out.Close())
		if err := errors.Join(copyErr, closeErr); err != nil {
			return written, err
		}
		written += n
	}
	return written, nil
}
