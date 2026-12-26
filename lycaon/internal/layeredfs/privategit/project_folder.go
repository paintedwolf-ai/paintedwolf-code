package privategit

import (
	"os"
	"path/filepath"
	"strings"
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
	volume := filepath.VolumeName(name) + string(filepath.Separator)
	opened, err := openPrivateRepo(volume, name)
	if err != nil {
		return nil, err
	}
	return opened.root, nil
}
