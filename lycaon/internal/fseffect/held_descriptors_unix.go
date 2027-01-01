//go:build darwin || linux

package fseffect

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/fspath"
)

// Held descriptors: an opened root and the parent directory of one target,
// walked without following symlinks and cached by device and inode.

type rootCacheEntry struct {
	rawPath   string
	canonical string
	dev       uint64
	ino       uint64
}

type sharedParentDir struct {
	rawRoot  string
	rel      string
	rootPath string
	rootDev  uint64
	rootIno  uint64
	dev      uint64
	ino      uint64
	fd       int
	refs     atomic.Int32
}

func (s *sharedParentDir) release() {
	if s.refs.Add(-1) == 0 && s.fd >= 0 {
		_ = unix.Close(s.fd)
		s.fd = -1
	}
}

var (
	rootCache struct {
		mu      sync.RWMutex
		entries [8]rootCacheEntry
		next    int
	}
	sharedParentCache struct {
		mu  sync.RWMutex
		dir *sharedParentDir
	}
)

type openedRoot struct {
	readOpens      atomic.Int64
	identityActive atomic.Int64
	identityPeak   atomic.Int64
	path           string
	fd             int
	dev            uint64
	ino            uint64
}

type openedParent struct {
	rootPath string
	rootDev  uint64
	rootIno  uint64
	dev      uint64
	ino      uint64
	fd       int
	name     string
	rel      string
	shared   *sharedParentDir
	made     []madeFolder
	// missing reports that folders between this one and the target do not exist.
	// The target then does not exist either, whatever this folder holds.
	missing bool
}

// parentAccess says what openParent does where a folder is missing.
type parentAccess uint8

const (
	// existingParent fails.
	existingParent parentAccess = iota
	// makeParent makes it.
	makeParent
	// nearestParent stops at the last folder that exists.
	nearestParent
)

// madeFolder is a folder that openParent created on its way to the target.
type madeFolder struct {
	rel      string
	dev, ino uint64
}

// removeMade takes back the folders created for an entry that was not
// published. A folder that is no longer empty or the same stays.
func (p *openedParent) removeMade() {
	for i := len(p.made) - 1; i >= 0; i-- {
		folder := p.made[i]
		above, err := openParent(Location{Root: p.rootPath, Rel: folder.rel}, existingParent, 0)
		if err != nil {
			return
		}
		var st unix.Stat_t
		same := unix.Fstatat(above.fd, above.name, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && deviceID(&st) == folder.dev && st.Ino == folder.ino
		removed := same && unix.Unlinkat(above.fd, above.name, unix.AT_REMOVEDIR) == nil
		if removed {
			_ = syncParentFD(above.fd)
		}
		above.close()
		if !removed {
			return
		}
	}
	p.made = nil
}

type targetAt struct{ parent *openedParent }

func openRoot(path string) (*openedRoot, error) {
	return openRootFlags(path, metadataOpenFlags(true))
}

func openRootFlags(path string, accessFlags int) (*openedRoot, error) {
	clean := filepath.Clean(path)
	if filepath.IsAbs(clean) {
		if fd, err := unix.Open(clean, accessFlags|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0); err == nil {
			var st unix.Stat_t
			if unix.Fstat(fd, &st) == nil {
				rootCache.mu.RLock()
				var canonical string
				for i := range rootCache.entries {
					e := &rootCache.entries[i]
					if (e.rawPath == clean || e.canonical == clean) && e.dev == deviceID(&st) && e.ino == st.Ino {
						canonical = e.canonical
						break
					}
				}
				rootCache.mu.RUnlock()
				if canonical != "" {
					var canonSt unix.Stat_t
					if canonical == clean || (unix.Fstatat(unix.AT_FDCWD, canonical, &canonSt, unix.AT_SYMLINK_NOFOLLOW) == nil && deviceID(&canonSt) == deviceID(&st) && canonSt.Ino == st.Ino) {
						return &openedRoot{path: canonical, fd: fd, dev: deviceID(&st), ino: st.Ino}, nil
					}
				}
			}
			_ = unix.Close(fd)
		}
		if root, err := walkRootNoFollow(clean, clean, accessFlags); err == nil {
			return root, nil
		}
	}
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil {
		return nil, fmt.Errorf("resolve effect root: %w", err)
	}
	return walkRootNoFollow(clean, canonical, accessFlags)
}

func walkRootNoFollow(rawPath, canonical string, accessFlags int) (*openedRoot, error) {
	fd, err := unix.Open(string(filepath.Separator), accessFlags|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, fmt.Errorf("open effect root: %w", err)
	}
	for _, component := range strings.Split(strings.TrimPrefix(canonical, string(filepath.Separator)), string(filepath.Separator)) {
		if component == "" {
			continue
		}
		next, openErr := unix.Openat(fd, component,
			accessFlags|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if openErr != nil {
			openErr = componentError(fd, component, openErr)
			_ = unix.Close(fd)
			return nil, fmt.Errorf("open effect root: %w", openErr)
		}
		_ = unix.Close(fd)
		fd = next
	}
	var st unix.Stat_t
	if unix.Fstat(fd, &st) == nil {
		rootCache.mu.Lock()
		stored := false
		for i := range rootCache.entries {
			if (rootCache.entries[i].rawPath == rawPath && rootCache.entries[i].canonical == canonical) || rootCache.entries[i].canonical == "" {
				rootCache.entries[i] = rootCacheEntry{rawPath: rawPath, canonical: canonical, dev: deviceID(&st), ino: st.Ino}
				stored = true
				break
			}
		}
		if !stored {
			rootCache.entries[rootCache.next] = rootCacheEntry{rawPath: rawPath, canonical: canonical, dev: deviceID(&st), ino: st.Ino}
			rootCache.next = (rootCache.next + 1) % len(rootCache.entries)
		}
		rootCache.mu.Unlock()
	}
	return &openedRoot{path: canonical, fd: fd, dev: deviceID(&st), ino: st.Ino}, nil
}

func (r *openedRoot) close() {
	if r.fd >= 0 {
		_ = unix.Close(r.fd)
		r.fd = -1
	}
}

// componentError names why component could not be opened as a directory without
// following links. The system answers ENOTDIR for a link and for a file alike.
// Otherwise the PathError lets os.IsNotExist recognize a missing component.
func componentError(parentFD int, component string, openErr error) error {
	if errors.Is(openErr, unix.ELOOP) || errors.Is(openErr, unix.ENOTDIR) {
		var st unix.Stat_t
		if unix.Fstatat(parentFD, component, &st, unix.AT_SYMLINK_NOFOLLOW) != nil || st.Mode&unix.S_IFMT == unix.S_IFLNK {
			return fmt.Errorf("%w: %q", ErrSymlink, component)
		}
		openErr = unix.ENOTDIR
	}
	return &fs.PathError{Op: "open effect directory", Path: component, Err: openErr}
}

func openParent(loc Location, access parentAccess, mode os.FileMode) (*openedParent, error) {
	clean, err := cleanLocation(loc)
	if err != nil {
		return nil, err
	}
	parts := strings.Split(filepath.ToSlash(clean.Rel), "/")
	name := parts[len(parts)-1]
	if len(parts) > 1 {
		parentRel := filepath.FromSlash(strings.Join(parts[:len(parts)-1], "/"))
		sharedParentCache.mu.RLock()
		d := sharedParentCache.dir
		if d != nil && d.rawRoot == clean.Root && d.rel == parentRel && d.fd >= 0 {
			d.refs.Add(1)
			sharedParentCache.mu.RUnlock()
			var st unix.Stat_t
			if unix.Fstatat(unix.AT_FDCWD, filepath.Join(d.rootPath, d.rel), &st, unix.AT_SYMLINK_NOFOLLOW) == nil && deviceID(&st) == d.dev && st.Ino == d.ino {
				return &openedParent{
					rootPath: d.rootPath, rootDev: d.rootDev, rootIno: d.rootIno,
					dev: d.dev, ino: d.ino, fd: d.fd, name: name, rel: d.rel, shared: d,
				}, nil
			}
			d.release()
		} else {
			sharedParentCache.mu.RUnlock()
		}
	}
	root, err := openRoot(clean.Root)
	if err != nil {
		return nil, err
	}
	if len(parts) == 1 {
		return &openedParent{rootPath: root.path, rootDev: root.dev, rootIno: root.ino, dev: root.dev, ino: root.ino, fd: root.fd, name: name}, nil
	}
	currentFD := root.fd
	ownsCurrent := false
	closeCurrent := func() {
		if ownsCurrent {
			_ = unix.Close(currentFD)
		}
	}
	parentRel := ""
	opened := &openedParent{rootPath: root.path, rootDev: root.dev, rootIno: root.ino, name: name}
	for _, component := range parts[:len(parts)-1] {
		if component == "" || component == "." || component == ".." {
			closeCurrent()
			root.close()
			opened.removeMade()
			return nil, fmt.Errorf("%w: component %q", ErrInvalidPath, component)
		}
		created := false
		nextFD, openErr := unix.Openat(currentFD, component,
			metadataOpenFlags(true)|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		if access == nearestParent && errors.Is(openErr, unix.ENOENT) {
			opened.missing = true
			break
		}
		if access == makeParent && errors.Is(openErr, unix.ENOENT) {
			mkdirErr := unix.Mkdirat(currentFD, component, uint32(mode.Perm()))
			if mkdirErr == nil {
				created = true
			} else if !errors.Is(mkdirErr, unix.EEXIST) {
				closeCurrent()
				root.close()
				opened.removeMade()
				return nil, fmt.Errorf("create effect directory %q: %w", component, mkdirErr)
			}
			nextFD, openErr = unix.Openat(currentFD, component,
				metadataOpenFlags(true)|unix.O_DIRECTORY|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
		}
		if openErr != nil {
			openErr = componentError(currentFD, component, openErr)
			closeCurrent()
			root.close()
			opened.removeMade()
			return nil, openErr
		}
		if created {
			var st unix.Stat_t
			if unix.Fstat(nextFD, &st) == nil {
				opened.made = append(opened.made, madeFolder{rel: filepath.Join(parentRel, component), dev: deviceID(&st), ino: st.Ino})
			}
			if syncErr := syncParentFD(currentFD); syncErr != nil {
				_ = unix.Close(nextFD)
				closeCurrent()
				root.close()
				opened.removeMade()
				return nil, fmt.Errorf("sync effect directory parent: %w", syncErr)
			}
		}
		closeCurrent()
		parentRel = filepath.Join(parentRel, component)
		currentFD = nextFD
		ownsCurrent = true
	}
	if !ownsCurrent {
		opened.fd, opened.dev, opened.ino = root.fd, root.dev, root.ino
		return opened, nil
	}
	root.close()
	opened.fd, opened.rel = currentFD, parentRel
	var st unix.Stat_t
	if unix.Fstat(currentFD, &st) == nil && st.Ino != 0 {
		d := &sharedParentDir{
			rawRoot: clean.Root, rel: parentRel,
			rootPath: opened.rootPath, rootDev: opened.rootDev, rootIno: opened.rootIno,
			dev: deviceID(&st), ino: st.Ino, fd: currentFD,
		}
		d.refs.Store(2)
		sharedParentCache.mu.Lock()
		old := sharedParentCache.dir
		sharedParentCache.dir = d
		sharedParentCache.mu.Unlock()
		if old != nil {
			old.release()
		}
		opened.dev, opened.ino, opened.shared = deviceID(&st), st.Ino, d
	}
	return opened, nil
}

func (p *openedParent) close() {
	if p.shared != nil {
		p.shared.release()
		p.shared = nil
		p.fd = -1
		return
	}
	if p.fd >= 0 {
		_ = unix.Close(p.fd)
		p.fd = -1
	}
}

func (t targetAt) Open() (*os.File, error) {
	if t.parent.missing {
		return nil, &fs.PathError{Op: "open", Path: t.parent.name, Err: unix.ENOENT}
	}
	fd, err := openLeafReadAt(t.parent.fd, t.parent.name)
	if err != nil {
		if errors.Is(err, unix.ELOOP) {
			return nil, fmt.Errorf("%w: %s", ErrSymlink, t.parent.name)
		}
		return nil, err
	}
	return os.NewFile(uintptr(fd), filepath.Join(t.parent.rootPath, t.parent.rel, t.parent.name)), nil
}

func (t targetAt) Lstat() (os.FileInfo, error) {
	if t.parent.missing {
		return nil, &fs.PathError{Op: "lstat", Path: t.parent.name, Err: unix.ENOENT}
	}
	var st unix.Stat_t
	if err := unix.Fstatat(t.parent.fd, t.parent.name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return nil, err
	}
	if st.Mode&unix.S_IFMT == unix.S_IFLNK {
		return nil, fmt.Errorf("%w: %s", ErrSymlink, t.parent.name)
	}
	f, err := t.Open()
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return f.Stat()
}

// ReleaseCachedParents drops the cache's reference to a cached parent directory
// when its root equals or lies beneath root. Concurrent callers holding their
// own reference keep their descriptor valid until they release it.
func ReleaseCachedParents(root string) {
	matcher := fspath.NewRootMatcher(root)
	if matcher.Empty() {
		return
	}
	sharedParentCache.mu.Lock()
	var evicted *sharedParentDir
	if d := sharedParentCache.dir; d != nil && matcher.Contains(d.rawRoot, d.rootPath) {
		evicted = d
		sharedParentCache.dir = nil
	}
	sharedParentCache.mu.Unlock()
	if evicted != nil {
		evicted.release()
	}
}

// deviceID widens Stat_t.Dev, which is int32 on Darwin and uint64 on Linux.
func deviceID(st *unix.Stat_t) uint64 {
	return uint64(st.Dev)
}
