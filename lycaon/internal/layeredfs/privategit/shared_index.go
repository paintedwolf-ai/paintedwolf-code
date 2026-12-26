package privategit

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

// CopyIndex seeds a materialized worktree with the same index capture used by mounts.
func CopyIndex(gitDir, stageDir string) error {
	source, err := os.OpenRoot(gitDir)
	if err != nil {
		return err
	}
	defer func() { _ = source.Close() }()
	names, locked, err := readDirEntryNamesFromRoot(source)
	if err != nil {
		return err
	}
	if locked {
		return fmt.Errorf("%w: source Git metadata is locked", layeredfs.ErrGitPending)
	}
	stage, err := os.OpenRoot(stageDir)
	if err != nil {
		return err
	}
	defer func() { _ = stage.Close() }()
	_, err = stageCapturedIndex(source, stage, names)
	return err
}

func stageCapturedIndex(source, stage *os.Root, names map[string]bool) (string, error) {
	if !names["index"] {
		return "absent", nil
	}
	// Git resolves a split index against its shared files beside the index.
	for name := range names {
		if strings.HasPrefix(name, "sharedindex.") {
			if _, err := copyIndexFile(source, stage, name); err != nil {
				return "", err
			}
		}
	}
	raw, err := copyIndexFile(source, stage, "index")
	if err != nil {
		return "", err
	}
	return sha256HexBytes(raw), nil
}

func copyIndexFile(source, stage *os.Root, name string) ([]byte, error) {
	if !filepath.IsLocal(name) || strings.ContainsAny(name, `/\`) {
		return nil, ErrUnauthorizedGitTarget
	}
	raw, opened, err := readBoundedRegularFromRoot(source, name, maxGitIndexBytes)
	if err != nil {
		return nil, err
	}
	current, err := source.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !os.SameFile(opened, current) || !opened.ModTime().Equal(current.ModTime()) ||
		opened.Size() != current.Size() || int64(len(raw)) != current.Size() {
		return nil, fmt.Errorf("%w: source Git index changed during capture", layeredfs.ErrGitPending)
	}
	if err := stage.WriteFile(name, raw, 0o600); err != nil {
		return nil, err
	}
	// Git checks racy entries against the timestamp of the index it read.
	if err := stage.Chtimes(name, opened.ModTime(), opened.ModTime()); err != nil {
		return nil, err
	}
	return raw, nil
}
