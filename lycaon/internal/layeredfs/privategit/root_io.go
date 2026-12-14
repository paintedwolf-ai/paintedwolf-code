package privategit

import (
	"errors"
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
	if err := checkNoSymlinkAncestors(root, rel); err != nil {
		return nil, nil, err
	}
	info, err := root.Lstat(rel)
	if err != nil {
		return nil, nil, mapRootAccessError(err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, nil, ErrUnauthorizedGitTarget
	}
	if maxBytes > 0 && info.Size() > maxBytes {
		return nil, nil, fmt.Errorf("%w: %s exceeds %d bytes", ErrUnauthorizedGitTarget, rel, maxBytes)
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, nil, mapRootAccessError(err)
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
	if err := checkNoSymlinkAncestors(root, rel); err != nil {
		return nil, nil, err
	}
	info, err := root.Lstat(rel)
	if err != nil {
		return nil, nil, mapRootAccessError(err)
	}
	if info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, nil, ErrUnauthorizedGitTarget
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, nil, mapRootAccessError(err)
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

func checkNoSymlinkAncestors(root *os.Root, rel string) error {
	slash := filepath.ToSlash(filepath.Clean(rel))
	if slash == "" || slash == "." || slash == ".." || strings.HasPrefix(slash, "../") || strings.HasPrefix(slash, "/") {
		return ErrUnauthorizedGitTarget
	}
	parts := strings.Split(slash, "/")
	for i := 1; i < len(parts); i++ {
		prefix := filepath.FromSlash(strings.Join(parts[:i], "/"))
		info, err := root.Lstat(prefix)
		if err != nil {
			return mapRootAccessError(err)
		}
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return ErrUnauthorizedGitTarget
		}
	}
	return nil
}

func mapRootAccessError(err error) error {
	if err == nil || errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if strings.Contains(err.Error(), "escapes from parent") {
		return fmt.Errorf("%w: %w", ErrUnauthorizedGitTarget, err)
	}
	return err
}
