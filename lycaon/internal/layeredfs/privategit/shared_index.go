package privategit

import (
	"fmt"
	"os"
	"path/filepath"
	"io/fs"
	"strings"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

func isSharedIndex(name string) bool {
	return strings.HasPrefix(name, "sharedindex.")
}

// SharedIndexNames lists a split index's shared index files, which Git keeps beside the index as
// sharedindex.<hash>. A copied index cannot be read without them.
func SharedIndexNames(gitDir fs.FS) ([]string, error) {
	entries, err := fs.ReadDir(gitDir, ".")
	if err != nil {
		return nil, err
	}
	var names []string
	for _, e := range entries {
		if e.Type().IsRegular() && isSharedIndex(e.Name()) {
			names = append(names, e.Name())
		}
	}
	return names, nil
}

func stageCapturedIndex(source, stage *os.Root, names map[string]bool) (string, error) {
	if !names["index"] {
		return "absent", nil
	}
	// Git resolves a split index against its shared files beside the index.
	for name := range names {
		if isSharedIndex(name) {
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
		return nil, metadataReadError(name, err)
	}
	current, err := source.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !os.SameFile(opened, current) || !opened.ModTime().Equal(current.ModTime()) ||
		opened.Size() != current.Size() || int64(len(raw)) != current.Size() {
		return nil, fmt.Errorf("%w: source Git index %s changed during capture", layeredfs.ErrGitPending, name)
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
