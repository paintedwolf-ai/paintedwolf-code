package privategit

import (
	"fmt"
	"io/fs"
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
	_, locked, err := readDirEntryNamesFromRoot(source)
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
	_, err = stageCapturedIndex(source, stage)
	return err
}

func stageCapturedIndex(source, stage *os.Root) (string, error) {
	if _, err := source.Lstat("index"); os.IsNotExist(err) {
		return "absent", nil
	} else if err != nil {
		return "", err
	}
	// Git publishes shared files before the index naming them. Take the index
	// first, then discover its siblings, and install it only once they are staged.
	index, info, err := readIndexFile(source, "index")
	if err != nil {
		return "", err
	}
	entries, err := fs.ReadDir(source.FS(), ".")
	if err != nil {
		return "", err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, "sharedindex.") {
			continue
		}
		raw, shared, err := readIndexFile(source, name)
		if err != nil {
			return "", err
		}
		if err := writeIndexFile(stage, raw, shared); err != nil {
			return "", err
		}
	}
	if err := writeIndexFile(stage, index, info); err != nil {
		return "", err
	}
	return sha256HexBytes(index), nil
}

func readIndexFile(source *os.Root, name string) ([]byte, fs.FileInfo, error) {
	if !filepath.IsLocal(name) || strings.ContainsAny(name, `/\`) {
		return nil, nil, ErrUnauthorizedGitTarget
	}
	raw, opened, err := readBoundedRegularFromRoot(source, name, maxGitIndexBytes)
	if err != nil {
		return nil, nil, &fs.PathError{Op: "read", Path: name, Err: err}
	}
	current, err := source.Lstat(name)
	if err != nil {
		return nil, nil, err
	}
	if !os.SameFile(opened, current) || !opened.ModTime().Equal(current.ModTime()) ||
		opened.Size() != current.Size() || int64(len(raw)) != current.Size() {
		return nil, nil, fmt.Errorf("%w: source Git index %s changed during capture", layeredfs.ErrGitPending, name)
	}
	return raw, opened, nil
}

func writeIndexFile(stage *os.Root, raw []byte, info fs.FileInfo) error {
	if err := stage.WriteFile(info.Name(), raw, 0o600); err != nil {
		return err
	}
	// Git checks racy entries against the timestamp of the index it read.
	return stage.Chtimes(info.Name(), info.ModTime(), info.ModTime())
}
