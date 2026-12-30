package privategit

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/gitrepo"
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

type indexCaptureHooks struct {
	opening, opened, read func() error
	refOpening, refsRead  func() error
	refDirOpening         func(rel string) error
}

func stageCapturedIndex(source, stage *os.Root, listed bool, requirement metadataRequirement, hooks indexCaptureHooks) (string, error) {
	if _, err := source.Lstat("index"); (!listed || requirement == allowIncomplete) && os.IsNotExist(err) {
		return "absent", nil
	} else if err != nil {
		return "", err
	}
	// Git publishes shared files before the index naming them. Take the index
	// first, then discover its siblings, and install it only once they are staged.
	index, info, err := readIndexFile(source, "index", requirement, hooks)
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
		if requirement == allowIncomplete && strings.HasSuffix(name, ".lock") {
			continue
		}
		raw, shared, err := readIndexFile(source, name, requirement, indexCaptureHooks{})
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

func openIndexFile(source *os.Root, name string, requirement metadataRequirement) (*os.File, fs.FileInfo, error) {
	// Shared index names use Git’s grammar even on hosts where a backslash is a legal filename byte.
	if !filepath.IsLocal(name) || strings.ContainsAny(name, `/\`) {
		return nil, nil, ErrUnauthorizedGitTarget
	}
	if requirement != allowIncomplete {
		return openRegularFromRoot(source, name)
	}
	f, err := gitrepo.OpenDirectFileIn(source, name)
	if errors.Is(err, gitrepo.ErrNotAFile) {
		return nil, nil, fmt.Errorf("%w: %w", ErrUnauthorizedGitTarget, err)
	}
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

func readIndexFile(source *os.Root, name string, requirement metadataRequirement, hooks indexCaptureHooks) ([]byte, fs.FileInfo, error) {
	if hooks.opening != nil {
		if err := hooks.opening(); err != nil {
			return nil, nil, err
		}
	}
	f, opened, err := openIndexFile(source, name, requirement)
	if err != nil {
		return nil, nil, metadataReadError(name, err)
	}
	defer func() { _ = f.Close() }()
	if hooks.opened != nil {
		if err := hooks.opened(); err != nil {
			return nil, nil, err
		}
	}
	raw, err := readOpenedBytes(f, opened, name, maxGitIndexBytes)
	if err != nil {
		return nil, nil, metadataReadError(name, err)
	}
	// A writer can publish a newer index at the name while this one is open.
	if int64(len(raw)) < opened.Size() {
		return nil, nil, metadataReadError(name, io.ErrUnexpectedEOF)
	}
	if int64(len(raw)) > opened.Size() {
		return nil, nil, metadataReadError(name, fs.ErrInvalid)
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
