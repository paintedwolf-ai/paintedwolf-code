package privategit

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
)

// ResolveProjectPath resolves every existing component. A partial name cannot
// identify a grant or prove the destination of a worktree link.
func ResolveProjectPath(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", ErrUnauthorizedGitTarget
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(abs)
}

// OpenProjectGitFolder accepts aliases above the repository, but no link in
// their resolved path. The returned folder stays open for the caller.
func OpenProjectGitFolder(path string) (*os.Root, error) {
	name, err := resolvedFolderName(path)
	if err != nil {
		return nil, err
	}
	return openResolvedFolder(name)
}

func resolvedFolderName(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", ErrUnauthorizedGitTarget
	}
	path = filepath.Clean(path)
	parent, err := ResolveProjectPath(filepath.Dir(path))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(path)), nil
}

func openResolvedFolder(name string) (*os.Root, error) {
	cleaned := filepath.Clean(name)
	if cleaned == "" || !filepath.IsAbs(cleaned) {
		return nil, ErrUnauthorizedGitTarget
	}
	info, err := os.Lstat(cleaned)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, ErrUnauthorizedGitTarget
	}
	root, err := os.OpenRoot(fspath.DirectoryRootPath(cleaned))
	if err != nil {
		return nil, err
	}
	opened, err := root.Stat(".")
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	if !opened.IsDir() || !os.SameFile(info, opened) {
		_ = root.Close()
		return nil, ErrUnauthorizedGitTarget
	}
	resolved, err := filepath.EvalSymlinks(cleaned)
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	if filepath.Clean(resolved) != cleaned {
		_ = root.Close()
		return nil, ErrUnauthorizedGitTarget
	}
	current, err := os.Lstat(cleaned)
	if err != nil {
		_ = root.Close()
		return nil, err
	}
	if !os.SameFile(opened, current) {
		_ = root.Close()
		return nil, ErrUnauthorizedGitTarget
	}
	return root, nil
}
