package privategit

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const (
	maxGitPointerBytes  int64 = 64 * 1024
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

// readBoundedRegularFromRoot verifies that rel (and every parent directory component within root)
// is not a symlink, opens rel through root, verifies post-open identity with os.SameFile, and
// reads at most maxBytes bytes.
func readBoundedRegularFromRoot(root *os.Root, rel string, maxBytes int64) ([]byte, fs.FileInfo, error) {
	if err := confineRootPath(root, rel, ErrUnauthorizedGitTarget); err != nil {
		return nil, nil, err
	}
	info, err := root.Lstat(rel)
	if err != nil {
		return nil, nil, rootAccessError(root, rel, false, err, ErrUnauthorizedGitTarget)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, nil, ErrUnauthorizedGitTarget
	}
	if maxBytes > 0 && info.Size() > maxBytes {
		return nil, nil, fmt.Errorf("%w: %s exceeds %d bytes", ErrUnauthorizedGitTarget, rel, maxBytes)
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, nil, rootAccessError(root, rel, true, err, ErrUnauthorizedGitTarget)
	}
	defer func() { _ = f.Close() }()
	openedInfo, err := f.Stat()
	if err != nil {
		return nil, nil, err
	}
	if !openedInfo.Mode().IsRegular() || !os.SameFile(info, openedInfo) {
		return nil, nil, ErrUnauthorizedGitTarget
	}
	if maxBytes > 0 && openedInfo.Size() > maxBytes {
		return nil, nil, fmt.Errorf("%w: %s exceeds %d bytes", ErrUnauthorizedGitTarget, rel, maxBytes)
	}
	var reader io.Reader = f
	if maxBytes > 0 {
		reader = io.LimitReader(f, maxBytes+1)
	}
	raw, err := io.ReadAll(reader)
	if err != nil {
		return nil, nil, err
	}
	if maxBytes > 0 && int64(len(raw)) > maxBytes {
		return nil, nil, fmt.Errorf("%w: %s exceeds %d bytes", ErrUnauthorizedGitTarget, rel, maxBytes)
	}
	return raw, openedInfo, nil
}

// openRegularFromRoot verifies that rel (and any parent components) is not a symlink, opens it
// through root, and verifies post-open identity with os.SameFile. The caller must close the file.
func openRegularFromRoot(root *os.Root, rel string) (*os.File, fs.FileInfo, error) {
	if err := confineRootPath(root, rel, ErrUnauthorizedGitTarget); err != nil {
		return nil, nil, err
	}
	info, err := root.Lstat(rel)
	if err != nil {
		return nil, nil, rootAccessError(root, rel, false, err, ErrUnauthorizedGitTarget)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, nil, ErrUnauthorizedGitTarget
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, nil, rootAccessError(root, rel, true, err, ErrUnauthorizedGitTarget)
	}
	openedInfo, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !openedInfo.Mode().IsRegular() || !os.SameFile(info, openedInfo) {
		_ = f.Close()
		return nil, nil, ErrUnauthorizedGitTarget
	}
	return f, openedInfo, nil
}
