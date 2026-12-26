package adapter

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/gitrepo"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
)

type seedGitSource struct {
	git, common *os.Root
	objectDirs  []string
}

func (s *seedGitSource) close() {
	if s.git != s.common {
		_ = s.common.Close()
	}
	_ = s.git.Close()
}

// Bind the folder we actually opened to its canonical name before using the grant.
func openSeedFolder(path string) (*os.Root, error) {
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	name := filepath.Join(parent, filepath.Base(path))
	root, err := os.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	named, err := os.Lstat(path)
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	if !named.IsDir() || !os.SameFile(opened, named) {
		_ = root.Close()
		return nil, unauthorizedGitError("Git folder changed during opening")
	}
	return root, nil
}

func resolveValidatedObjectDirs(common, git *os.Root, allowed []string) ([]string, error) {
	primaryObj := filepath.Join(common.Name(), "objects")
	dirs := []string{primaryObj}
	if git != common {
		st, err := git.Lstat("objects")
		if err == nil && st.IsDir() {
			dirs = append(dirs, filepath.Join(git.Name(), "objects"))
		} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	altPath := filepath.Join("objects", "info", "alternates")
	linfo, err := common.Lstat(altPath)
	if errors.Is(err, fs.ErrNotExist) {
		return dirs, nil
	}
	if err != nil {
		return nil, err
	}
	if !linfo.Mode().IsRegular() {
		return nil, unauthorizedGitError("invalid alternates file")
	}
	raw, err := gitrepo.ReadFileIn(common, altPath, gitrepo.MaxConfigBytes)
	if err != nil {
		return nil, err
	}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		target := line
		if !filepath.IsAbs(target) {
			target = filepath.Join(primaryObj, target)
		}
		st, sErr := os.Lstat(target)
		if sErr != nil || !st.IsDir() || st.Mode()&fs.ModeSymlink != 0 {
			return nil, unauthorizedGitError("unresolved alternate object directory")
		}
		cleanTarget := canonicalGitPath(target)
		if !isPathUnderAllowed(cleanTarget, allowed) {
			return nil, unauthorizedGit(&privategit.BorrowedObjectsError{Folder: cleanTarget})
		}
		dirs = append(dirs, cleanTarget)
	}
	return dirs, nil
}

func (s *seedGitSource) survey(ctx context.Context, maxEntries, maxBytes int64) (int64, int64, error) {
	var entries, totalBytes int64
	seen := make(map[string]bool)
	survey := func(root *os.Root) error {
		return fs.WalkDir(root.FS(), ".", func(rel string, d fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			if cErr := ctx.Err(); cErr != nil {
				return &AdapterError{AdapterID: AdapterEagerCopy, Op: "seed_git", ReasonCode: ReasonContextCanceled, Diagnostic: cErr.Error(), Cause: cErr}
			}
			path := filepath.Join(root.Name(), filepath.FromSlash(rel))
			if d.Type()&fs.ModeSymlink != 0 {
				return unauthorizedGitError("symlink inside .git metadata is forbidden")
			}
			if seen[path] {
				if d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
			seen[path] = true
			entries++
			if !d.IsDir() {
				info, err := d.Info()
				if err != nil {
					return err
				}
				totalBytes += info.Size()
			}
			if (maxEntries > 0 && entries > maxEntries) || (maxBytes > 0 && totalBytes > maxBytes) {
				return privategit.ErrSeedLimitExceeded
			}
			return nil
		})
	}
	if err := survey(s.git); err != nil {
		return entries, totalBytes, err
	}
	if s.common != s.git {
		if err := survey(s.common); err != nil {
			return entries, totalBytes, err
		}
	}
	for _, dir := range s.objectDirs {
		if seen[dir] {
			continue
		}
		root, err := openSeedFolder(dir)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return entries, totalBytes, err
		}
		err = survey(root)
		_ = root.Close()
		if err != nil {
			return entries, totalBytes, err
		}
	}
	return entries, totalBytes, nil
}

func (s *seedGitSource) populate(stageDir string) (string, error) {
	stage, err := os.OpenRoot(stageDir)
	if err != nil {
		return "", err
	}
	defer func() { _ = stage.Close() }()
	return privategit.StageCopiedMetadata(s.git, s.common, stage)
}

func canonicalGitPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return ""
	}
	if resolved, rErr := filepath.EvalSymlinks(abs); rErr == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(abs)
}

func isPathUnderAllowed(target string, allowed []string) bool {
	if target == "" {
		return false
	}
	for _, r := range allowed {
		if target == r || strings.HasPrefix(target, r+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// errExternalGitlink is a gitlink whose repository lies outside the granted roots and is not a linked
// worktree of one inside them.
var errExternalGitlink = errors.New("gitlink target is outside the granted roots")

// claimsLinkedWorktree reports a gitlink target laid out as a worktree's administrative directory,
// which must prove its linkage rather than be left out as an unrelated repository.
func claimsLinkedWorktree(gitDir string) bool {
	for _, marker := range []string{"gitdir", "commondir"} {
		if _, err := os.Lstat(filepath.Join(gitDir, marker)); err == nil {
			return true
		}
	}
	return false
}

func externalGitlinkError() error {
	return &AdapterError{
		AdapterID:  AdapterEagerCopy,
		Op:         "seed_git",
		ReasonCode: ReasonUnauthorizedRoot,
		Diagnostic: "external gitlink target is outside granted roots",
		Cause:      fmt.Errorf("%w: %w", privategit.ErrUnauthorizedGitTarget, errExternalGitlink),
	}
}

func unauthorizedGitError(diag string) error {
	return &AdapterError{
		AdapterID:  AdapterEagerCopy,
		Op:         "seed_git",
		ReasonCode: ReasonUnauthorizedRoot,
		Diagnostic: diag,
		Cause:      privategit.ErrUnauthorizedGitTarget,
	}
}

func unauthorizedGit(cause error) error {
	return &AdapterError{AdapterID: AdapterEagerCopy, Op: "seed_git", ReasonCode: ReasonUnauthorizedRoot, Diagnostic: cause.Error(), Cause: cause}
}
