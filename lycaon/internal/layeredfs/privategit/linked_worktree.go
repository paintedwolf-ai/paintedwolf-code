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
func OpenLinkedCommon(dotGit string, git *os.Root) (*os.Root, error) {
	back, err := linkedTarget(git, "gitdir")
	if err != nil {
		return nil, err
	}
	back, err = ResolveProjectPath(back)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnauthorizedGitTarget, err)
	}
	target, err := ResolveProjectPath(dotGit)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnauthorizedGitTarget, err)
	}
	if back != target {
		return nil, ErrUnauthorizedGitTarget
	}
	name, err := linkedTarget(git, "commondir")
	if err != nil {
		return nil, err
	}
	name, err = resolvedFolderName(name)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnauthorizedGitTarget, err)
	}
	if filepath.Dir(filepath.Clean(git.Name())) != filepath.Join(name, "worktrees") {
		return nil, ErrUnauthorizedGitTarget
	}
	common, err := openResolvedFolder(name)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnauthorizedGitTarget, err)
	}
	if err := checkWorktreeBacklink(common, git); err != nil {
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
	return ResolveMarker(git.Name(), raw)
}

// ParseGitdirPointer resolves the gitdir: line of a worktree's .git file.
func ParseGitdirPointer(baseDir, content string) (string, error) {
	raw, ok := strings.CutPrefix(strings.TrimSpace(content), "gitdir:")
	if !ok {
		return "", ErrUnauthorizedGitTarget
	}
	return ResolveMarker(baseDir, []byte(raw))
}

// ResolveMarker reads the target of a gitdir or commondir marker relative to its folder.
func ResolveMarker(gitDir string, raw []byte) (string, error) {
	val := strings.TrimSpace(string(raw))
	if val == "" || strings.ContainsRune(val, 0) {
		return "", ErrUnauthorizedGitTarget
	}
	if !filepath.IsAbs(val) {
		val = filepath.Join(gitDir, val)
	}
	return filepath.Clean(val), nil
}

func checkWorktreeBacklink(common, git *os.Root) error {
	admin := filepath.Clean(git.Name())
	worktrees, err := openFolderIn(common, "worktrees")
	if err != nil {
		return err
	}
	defer func() { _ = worktrees.Close() }()
	entry, err := worktrees.Lstat(filepath.Base(admin))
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
