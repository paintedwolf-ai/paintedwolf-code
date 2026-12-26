package privategit

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/gitrepo"
)

// OpenLinkedCommon checks the worktree link in the open administrative folder
// and returns the common folder that owns it. The caller closes the result.
func OpenLinkedCommon(dotGit string, git *os.Root, open func(string) (*os.Root, error)) (*os.Root, error) {
	back, err := linkedTarget(git, "gitdir")
	if err != nil {
		return nil, err
	}
	if canonicalCleanPath(back) != canonicalCleanPath(dotGit) {
		return nil, ErrUnauthorizedGitTarget
	}
	name, err := linkedTarget(git, "commondir")
	if err != nil {
		return nil, err
	}
	if filepath.Dir(git.Name()) != filepath.Join(canonicalCleanPath(name), "worktrees") {
		return nil, ErrUnauthorizedGitTarget
	}
	common, err := open(name)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnauthorizedGitTarget, err)
	}
	if err := checkWorktreeOwner(common, git); err != nil {
		_ = common.Close()
		return nil, fmt.Errorf("%w: %w", ErrUnauthorizedGitTarget, err)
	}
	return common, nil
}

func linkedTarget(git *os.Root, marker string) (string, error) {
	raw, _, err := readBoundedRegularFromRoot(git, marker, gitrepo.MaxRefBytes)
	if errors.Is(err, fs.ErrNotExist) {
		return "", ErrUnauthorizedGitTarget
	}
	if err != nil {
		return "", fmt.Errorf("%s: %w", marker, err)
	}
	return resolveMarker(git.Name(), raw)
}

func resolveMarker(gitDir string, raw []byte) (string, error) {
	val := strings.TrimSpace(string(raw))
	if val == "" {
		return "", ErrUnauthorizedGitTarget
	}
	if !filepath.IsAbs(val) {
		val = filepath.Join(gitDir, val)
	}
	return filepath.Clean(val), nil
}

func checkWorktreeOwner(common, git *os.Root) error {
	worktrees, err := openFolderIn(common, "worktrees")
	if err != nil {
		return err
	}
	defer func() { _ = worktrees.Close() }()
	entry, err := worktrees.Lstat(filepath.Base(git.Name()))
	if err != nil {
		return err
	}
	held, err := git.Stat(".")
	if err != nil {
		return err
	}
	if !entry.IsDir() || !os.SameFile(entry, held) {
		return ErrUnauthorizedGitTarget
	}
	for _, required := range []string{"HEAD", "config", "objects"} {
		info, err := common.Lstat(required)
		if err != nil {
			return err
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			return fmt.Errorf("%s: %w", required, ErrUnauthorizedGitTarget)
		}
	}
	return nil
}
