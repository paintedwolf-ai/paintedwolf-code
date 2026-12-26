package privategit

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

// SharedIndexNames lists a split index's shared index files, which Git keeps beside the index as
// sharedindex.<hash>. A copied index cannot be read without them.
func SharedIndexNames(gitDir fs.FS) ([]string, error) {
	entries, err := fs.ReadDir(gitDir, ".")
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "sharedindex.") {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

type indexCaptureKey struct{}

type indexCaptureHooks struct {
	opened, read func() error
}

func stageCapturedIndex(source, stage *os.Root, hooks indexCaptureHooks) (string, error) {
	if _, err := source.Lstat("index"); os.IsNotExist(err) {
		return "absent", nil
	} else if err != nil {
		return "", err
	}
	// Git publishes shared files before the index naming them. Take the index
	// first, then discover its siblings, and install it only once they are staged.
	index, info, err := readIndexFile(source, "index", hooks.opened)
	if err != nil {
		return "", err
	}
	if hooks.read != nil {
		if err := hooks.read(); err != nil {
			return "", err
		}
	}
	sharedNames, err := SharedIndexNames(source.FS())
	if err != nil {
		return "", err
	}
	for _, name := range sharedNames {
		raw, shared, err := readIndexFile(source, name, nil)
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

func readIndexFile(source *os.Root, name string, afterOpen func() error) ([]byte, fs.FileInfo, error) {
	if !filepath.IsLocal(name) || strings.ContainsAny(name, `/\`) {
		return nil, nil, ErrUnauthorizedGitTarget
	}
	f, opened, err := openRegularFromRoot(source, name)
	if err != nil {
		return nil, nil, metadataReadError(name, err)
	}
	defer func() { _ = f.Close() }()
	if afterOpen != nil {
		if err := afterOpen(); err != nil {
			return nil, nil, err
		}
	}
	raw, err := readOpenedBytes(f, opened, name, maxGitIndexBytes)
	if err != nil {
		return nil, nil, metadataReadError(name, err)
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
