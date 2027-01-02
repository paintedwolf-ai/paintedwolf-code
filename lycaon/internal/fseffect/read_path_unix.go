//go:build darwin || linux

package fseffect

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fspath"
	"golang.org/x/sys/unix"
)

// Canonical returns an existing descriptor-resolved native identity.
func (r *ReadRoot) Canonical(rel string) (string, error) {
	file, err := r.OpenExact(rel)
	if err != nil {
		return "", err
	}
	defer func() { _ = file.Close() }()
	return file.Name(), nil
}

// Readlink reads only a link's metadata through its held contained parent.
func (r *ReadRoot) Readlink(rel string, admit func(string) error) (string, error) {
	relative, err := exactReadRelative(rel)
	if err != nil {
		return "", err
	}
	split := strings.LastIndexByte(relative, byte(filepath.Separator))
	parentPath, name := ".", relative
	if split >= 0 {
		parentPath, name = relative[:split], relative[split+1:]
	}
	parent, err := r.OpenExact(parentPath)
	if err != nil {
		return "", err
	}
	defer func() { _ = parent.Close() }()
	if admit != nil {
		if err := admit(filepath.Join(parent.Name(), name)); err != nil {
			return "", err
		}
	}
	return readLinkAt(int(parent.Fd()), name)
}

// OpenExact uses native OS component order through the same jailed read walk.
func (r *ReadRoot) OpenExact(rel string) (*os.File, error) {
	relative, err := exactReadRelative(rel)
	if err != nil {
		return nil, err
	}
	if relative == "." {
		return r.Open(relative)
	}
	return r.openReadContained(relative)
}

// OpenCanonicalFile opens a regular file and identifies its held parent.
func (r *ReadRoot) OpenCanonicalFile(rel string) (*os.File, string, error) {
	relative, err := exactReadRelative(rel)
	if err != nil {
		return nil, "", err
	}
	if !filepath.IsLocal(relative) || filepath.Clean(relative) != relative {
		return nil, "", ErrInvalidPath
	}
	var identity string
	file, err := walkReadContained(r.root, relative, refuseReadLinks, func(dir *os.File, name string, expected *unix.Stat_t) (*os.File, error) {
		if expected.Mode&unix.S_IFMT != unix.S_IFREG {
			return nil, os.ErrNotExist
		}
		fd, err := openLeafReadAt(int(dir.Fd()), name)
		if err != nil {
			return nil, err
		}
		var opened unix.Stat_t
		if err = unix.Fstat(fd, &opened); err != nil || opened.Ino != expected.Ino || deviceID(&opened) != deviceID(expected) {
			_ = unix.Close(fd)
			if err != nil {
				return nil, err
			}
			return nil, ErrPredicateChanged
		}
		identity, err = fspath.FileIdentity(dir)
		if err != nil {
			_ = unix.Close(fd)
			return nil, err
		}
		r.root.readOpens.Add(1)
		return os.NewFile(uintptr(fd), filepath.Join(dir.Name(), name)), nil
	})
	return file, identity, err
}

// OpenCanonicalEntry opens a regular file or directory without following links.
// The caller closes either kind. Only regular files carry a parent identity.
func (r *ReadRoot) OpenCanonicalEntry(rel string) (*os.File, string, bool, error) {
	relative, err := exactReadRelative(rel)
	if err != nil {
		return nil, "", false, err
	}
	if relative == "." {
		file, err := r.Open(".")
		return file, "", err == nil, err
	}
	if !filepath.IsLocal(relative) || filepath.Clean(relative) != relative {
		return nil, "", false, ErrInvalidPath
	}
	var (
		identity string
		isDir    bool
	)
	file, err := walkReadContained(r.root, relative, refuseReadLinks, func(dir *os.File, name string, expected *unix.Stat_t) (*os.File, error) {
		switch expected.Mode & unix.S_IFMT {
		case unix.S_IFDIR:
			fd, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
			if err != nil {
				return nil, err
			}
			var opened unix.Stat_t
			if err := unix.Fstat(fd, &opened); err != nil {
				_ = unix.Close(fd)
				return nil, err
			}
			if opened.Ino != expected.Ino || deviceID(&opened) != deviceID(expected) {
				_ = unix.Close(fd)
				return nil, ErrPredicateChanged
			}
			isDir = true
			r.root.readOpens.Add(1)
			return os.NewFile(uintptr(fd), filepath.Join(dir.Name(), name)), nil
		case unix.S_IFREG:
			fd, err := openLeafReadAt(int(dir.Fd()), name)
			if err != nil {
				return nil, err
			}
			var opened unix.Stat_t
			if err = unix.Fstat(fd, &opened); err != nil || opened.Ino != expected.Ino || deviceID(&opened) != deviceID(expected) {
				_ = unix.Close(fd)
				if err != nil {
					return nil, err
				}
				return nil, ErrPredicateChanged
			}
			identity, err = fspath.FileIdentity(dir)
			if err != nil {
				_ = unix.Close(fd)
				return nil, err
			}
			r.root.readOpens.Add(1)
			return os.NewFile(uintptr(fd), filepath.Join(dir.Name(), name)), nil
		default:
			return nil, ErrInvalidPath
		}
	})
	return file, identity, isDir, err
}

// MetadataRoot holds descriptor-relative launch metadata authority. Entry opens
// require native execution permission; cwd opens require directory search only.
type MetadataRoot struct{ root *openedRoot }

func OpenMetadataRoot(path string) (*MetadataRoot, error) {
	clean, err := cleanReadLocation(Location{Root: path, Rel: "."})
	if err != nil {
		return nil, err
	}
	root, err := openRootFlags(clean.Root, metadataOpenFlags(true))
	if err != nil {
		return nil, err
	}
	return &MetadataRoot{root: root}, nil
}
func (r *MetadataRoot) Close() error { r.root.close(); return nil }
func (r *MetadataRoot) OpenExact(rel string, directory bool) (*os.File, error) {
	relative, err := exactReadRelative(rel)
	if err != nil {
		return nil, err
	}
	return walkReadContained(r.root, relative, followReadLinks, func(dir *os.File, name string, expected *unix.Stat_t) (*os.File, error) {
		fd, err := unix.Openat(int(dir.Fd()), name, metadataOpenFlags(directory)|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if err != nil {
			return nil, err
		}
		var actual unix.Stat_t
		if err := unix.Fstat(fd, &actual); err != nil {
			_ = unix.Close(fd)
			return nil, err
		}
		if actual.Mode&unix.S_IFMT == unix.S_IFLNK || actual.Dev != expected.Dev || actual.Ino != expected.Ino {
			_ = unix.Close(fd)
			return nil, ErrSymlink
		}
		return os.NewFile(uintptr(fd), filepath.Join(dir.Name(), name)), nil
	})
}
