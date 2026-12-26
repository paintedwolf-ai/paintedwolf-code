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

const (
	maxGitMetadataBytes int64 = 16 * 1024 * 1024
	maxGitIndexBytes    int64 = 128 * 1024 * 1024
	maxPackIndexBytes   int64 = 256 * 1024 * 1024
	maxStoreObjectBytes int64 = 2 * 1024 * 1024 * 1024
	maxSymrefDepth            = 16
)

// readBoundedRegularFromDir opens dir as an os.Root and reads a single local regular file
// without following symlinks, enforcing maxBytes.
func readBoundedRegularFromDir(dir, name string, maxBytes int64) ([]byte, error) {
	if !filepath.IsLocal(name) || strings.ContainsAny(name, `/\`) {
		return nil, ErrUnauthorizedGitTarget
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	raw, _, err := readBoundedRegularFromRoot(root, name, maxBytes)
	return raw, err
}

// readBoundedRegularFromRoot reads a file of at most maxBytes that openRegularFromRoot opens.
func readBoundedRegularFromRoot(root *os.Root, rel string, maxBytes int64) ([]byte, fs.FileInfo, error) {
	f, info, err := openRegularFromRoot(root, rel)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = f.Close() }()
	raw, err := readOpenedBytes(f, info, rel, maxBytes)
	if err != nil {
		return nil, nil, err
	}
	return raw, info, nil
}

func readOpenedBytes(f *os.File, info fs.FileInfo, rel string, maxBytes int64) ([]byte, error) {
	if info.Size() > maxBytes {
		return nil, fmt.Errorf("%w: %s exceeds %d bytes", ErrUnauthorizedGitTarget, rel, maxBytes)
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(raw)) > maxBytes {
		return nil, fmt.Errorf("%w: %s exceeds %d bytes", ErrUnauthorizedGitTarget, rel, maxBytes)
	}
	return raw, nil
}

// openRegularFromRoot opens an ordinary file below root. No part of rel may be a link, and the opened
// file is the one that had the name when it was checked. The caller must close it.
func openRegularFromRoot(root *os.Root, rel string) (*os.File, fs.FileInfo, error) {
	return openRegularBeforeRead(root, rel, nil)
}

func openRegularBeforeRead(root *os.Root, rel string, beforeOpen func() error) (*os.File, fs.FileInfo, error) {
	if err := confineRootPath(root, rel, ErrUnauthorizedGitTarget); err != nil {
		return nil, nil, err
	}
	info, err := root.Lstat(rel)
	if err != nil {
		return nil, nil, rootAccessError(root, rel, false, err, ErrUnauthorizedGitTarget)
	}
	if !info.Mode().IsRegular() {
		return nil, nil, ErrUnauthorizedGitTarget
	}
	if beforeOpen != nil {
		if err := beforeOpen(); err != nil {
			return nil, nil, err
		}
	}
	f, err := gitrepo.OpenFileIn(root, rel)
	if errors.Is(err, gitrepo.ErrNotAFile) {
		return nil, nil, fmt.Errorf("%w: %w", ErrUnauthorizedGitTarget, err)
	}
	if err != nil {
		return nil, nil, rootAccessError(root, rel, true, err, ErrUnauthorizedGitTarget)
	}
	opened, err := f.Stat()
	if err == nil && !os.SameFile(info, opened) {
		err = ErrUnauthorizedGitTarget
	}
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, opened, nil
}
