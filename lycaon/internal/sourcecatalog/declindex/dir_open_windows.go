//go:build windows

package declindex

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/sandbox"
	"golang.org/x/sys/windows"
)

// OpenDirectory opens name relative to root and verifies it is the same directory
// observed before opening.
func OpenDirectory(root *os.Root, name string) (*os.File, error) {
	target, err := root.Stat(name)
	if err != nil {
		return nil, err
	}
	if !target.IsDir() {
		return nil, os.ErrInvalid
	}
	file, err := root.Open(name)
	if err != nil {
		return nil, err
	}
	opened, err := file.Stat()
	if err != nil || !os.SameFile(target, opened) {
		_ = file.Close()
		if err == nil {
			err = os.ErrNotExist
		}
		return nil, err
	}
	return file, nil
}

// OpenNoFollowDirectory opens name relative to root as a directory without
// following symlinks or reparse points in any path component.
func OpenNoFollowDirectory(root *os.Root, name string) (*os.File, error) {
	clean := filepath.ToSlash(filepath.Clean(name))
	if filepath.IsAbs(name) || sandbox.HasParentTraversal(clean) {
		return nil, os.ErrPermission
	}
	if clean == "" {
		clean = "."
	}
	if clean != "." {
		current := ""
		for _, component := range strings.Split(clean, "/") {
			if component == "" || component == "." || component == ".." {
				return nil, os.ErrPermission
			}
			if current == "" {
				current = component
			} else {
				current = current + "/" + component
			}
			info, err := root.Lstat(filepath.FromSlash(current))
			if err != nil {
				return nil, err
			}
			if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
				return nil, os.ErrInvalid
			}
		}
	}
	file, err := OpenDirectory(root, filepath.FromSlash(clean))
	if err != nil {
		return nil, err
	}
	if err := verifyNoFollowDirectoryHandle(root, clean, file); err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}

func verifyNoFollowDirectoryHandle(root *os.Root, clean string, file *os.File) error {
	finalPath, err := directoryFinalPath(file)
	if err != nil {
		return err
	}
	rootFile, err := OpenDirectory(root, ".")
	if err != nil {
		return err
	}
	rootPath, err := directoryFinalPath(rootFile)
	_ = rootFile.Close()
	if err != nil {
		return err
	}
	rootPath = normalizeWindowsPath(rootPath)
	expected := normalizeWindowsPath(filepath.Join(rootPath, filepath.FromSlash(clean)))
	finalPath = normalizeWindowsPath(finalPath)
	if repochange.IsPrivatePath(finalPath) {
		return os.ErrPermission
	}
	if !strings.EqualFold(finalPath, expected) {
		return os.ErrInvalid
	}
	return nil
}

func directoryFinalPath(file *os.File) (string, error) {
	conn, err := file.SyscallConn()
	if err != nil {
		return "", err
	}
	var finalPath string
	var finalErr error
	err = conn.Control(func(original uintptr) {
		finalPath, finalErr = directoryFinalPathHandle(windows.Handle(original))
	})
	if err != nil {
		return "", err
	}
	return finalPath, finalErr
}

func directoryFinalPathHandle(handle windows.Handle) (string, error) {
	size := uint32(512)
	for {
		buffer := make([]uint16, size)
		written, err := windows.GetFinalPathNameByHandle(handle, &buffer[0], uint32(len(buffer)), 0)
		if err != nil {
			return "", err
		}
		if written < uint32(len(buffer)) {
			return windows.UTF16ToString(buffer[:written]), nil
		}
		size = written + 1
	}
}

func normalizeWindowsPath(name string) string {
	const longUNC = `\\?\UNC\`
	const longPath = `\\?\`
	if strings.HasPrefix(name, longUNC) {
		name = `\\` + strings.TrimPrefix(name, longUNC)
	} else if strings.HasPrefix(name, longPath) {
		name = strings.TrimPrefix(name, longPath)
	}
	return filepath.Clean(name)
}
