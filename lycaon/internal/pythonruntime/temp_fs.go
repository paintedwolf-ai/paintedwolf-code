package pythonruntime

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
	"github.com/tetratelabs/wazero/sys"
)

// ConfinedTempFS serves a temporary directory (either writable session
// scratch/.tmp or an invocation-owned private temp directory) using Go's
// OS-confined os.Root handle so symlinks and parent components cannot escape
// the pinned directory on either engine.
type ConfinedTempFS struct {
	experimentalsys.UnimplementedFS

	dir        string
	root       *tempRoot
	readOnly   bool
	checkFresh func() error

	// Files learns what the program reads and changes in the directory.
	Files TempFileObserver

	mu        sync.Mutex
	openFiles map[*confinedTempFile]struct{}
}

// TempFileObserver learns what a program does to the files of a temporary
// directory. Names are relative to it.
type TempFileObserver interface {
	// Read reports a file opened to read its existing content.
	Read(name string)
	// Changed reports a file created, emptied (replaced=true), or written to (replaced=false).
	Changed(name string, replaced bool)
	BeforeWrite(name string) error
	BeforeMove(from, to string, folder bool) error
	Moved(from, to string, folder bool)
	Removed(name string, folder bool)
}

// NewConfinedTempFS opens dir as an OS-confined root for temporary storage.
// Callers must call Close when the execution ends.
func NewConfinedTempFS(dir string, readOnly bool, checkFresh func() error) (*ConfinedTempFS, error) {
	clean := filepath.Clean(dir)
	root, err := os.OpenRoot(clean)
	if err != nil {
		return nil, err
	}
	return NewConfinedTempFSFromRoot(clean, root, readOnly, checkFresh), nil
}

// NewConfinedTempFSFromRoot wraps an already-pinned *os.Root handle for
// temporary storage. Ownership of root transfers to the returned ConfinedTempFS.
func NewConfinedTempFSFromRoot(dir string, root *os.Root, readOnly bool, checkFresh func() error) *ConfinedTempFS {
	return &ConfinedTempFS{
		dir:        filepath.Clean(dir),
		root:       &tempRoot{dir: root},
		readOnly:   readOnly,
		checkFresh: checkFresh,
	}
}

// Close releases the pinned OS directory handle.
func (f *ConfinedTempFS) Close() error {
	if f == nil || f.root == nil {
		return nil
	}
	return f.root.Close()
}

// Changed reports whether the program created, changed or removed anything here.
func (f *ConfinedTempFS) Changed() bool { return f != nil && f.root != nil && f.root.changed.Load() }

func (f *ConfinedTempFS) alter(op func(*os.Root) error) experimentalsys.Errno {
	return osErrToSysErrno(f.root.alter(op))
}

func (f *ConfinedTempFS) checkReady() experimentalsys.Errno {
	if f == nil || f.root == nil {
		return experimentalsys.EIO
	}
	if f.checkFresh != nil && f.checkFresh() != nil {
		return experimentalsys.EACCES
	}
	return 0
}

func cleanConfinedTempRel(p string) (string, experimentalsys.Errno) {
	if strings.ContainsRune(p, 0) {
		return "", experimentalsys.EINVAL
	}
	if strings.HasPrefix(p, "/") {
		return "", experimentalsys.EPERM
	}
	if p == "" || p == "." {
		return ".", 0
	}
	cleaned := path.Clean(p)
	if cleaned == ".." || strings.HasPrefix(cleaned, "../") {
		return "", experimentalsys.EPERM
	}
	return cleaned, 0
}

func (f *ConfinedTempFS) OpenFile(p string, flag experimentalsys.Oflag, perm fs.FileMode) (experimentalsys.File, experimentalsys.Errno) {
	if errno := f.checkReady(); errno != 0 {
		return nil, errno
	}
	rel, errno := cleanConfinedTempRel(p)
	if errno != 0 {
		return nil, errno
	}
	isWrite := flag&(experimentalsys.O_WRONLY|experimentalsys.O_RDWR|experimentalsys.O_CREAT|experimentalsys.O_TRUNC|experimentalsys.O_APPEND) != 0
	if f.readOnly && isWrite {
		return nil, experimentalsys.EROFS
	}
	osFlag := os.O_RDONLY
	switch int(flag & 0x3) {
	case int(experimentalsys.O_WRONLY):
		osFlag = os.O_WRONLY
	case int(experimentalsys.O_RDWR):
		osFlag = os.O_RDWR
	}
	if flag&experimentalsys.O_CREAT != 0 {
		osFlag |= os.O_CREATE
	}
	if flag&experimentalsys.O_EXCL != 0 {
		osFlag |= os.O_EXCL
	}
	wantTrunc := flag&experimentalsys.O_TRUNC != 0
	if flag&experimentalsys.O_APPEND != 0 {
		osFlag |= os.O_APPEND
	}
	if perm == 0 {
		perm = 0o600
	}
	created := false
	if osFlag&os.O_CREATE != 0 {
		if osFlag&os.O_EXCL != 0 {
			created = true
		} else if _, lerr := f.root.Lstat(filepath.FromSlash(rel)); os.IsNotExist(lerr) {
			created = true
		}
	}
	// Never pass O_TRUNC to OpenFile before checking link count and directory
	// freshness so an existing hard link to a tracked file cannot be clobbered.
	of, err := f.root.open(rel, osFlag, perm)
	if err != nil {
		return nil, osErrToSysErrno(err)
	}
	var info os.FileInfo
	if isWrite {
		var serr error
		info, serr = of.Stat()
		if serr != nil {
			_ = of.Close()
			return nil, osErrToSysErrno(serr)
		}
		if !info.IsDir() && fspath.LinkCount(info) > 1 {
			_ = of.Close()
			return nil, experimentalsys.EACCES
		}
		if errno := f.checkReady(); errno != 0 {
			_ = of.Close()
			return nil, errno
		}
		if wantTrunc {
			if _, err := of.alter(truncateTo(0)); err != nil {
				_ = of.Close()
				return nil, osErrToSysErrno(err)
			}
		}
	}
	if f.Files != nil {
		if info == nil {
			info, _ = of.Stat()
		}
		if info == nil || !info.IsDir() {
			if !created && OflagToOpenFlags(flag).ReadsExistingContent() {
				f.Files.Read(rel)
			}
			if created || wantTrunc {
				f.Files.Changed(rel, true)
			}
		}
	}
	hf := &confinedTempFile{fs: f, f: of, rel: rel, readOnly: f.readOnly}
	f.mu.Lock()
	if f.openFiles == nil {
		f.openFiles = map[*confinedTempFile]struct{}{}
	}
	f.openFiles[hf] = struct{}{}
	f.mu.Unlock()
	return hf, 0
}

func (f *ConfinedTempFS) Stat(p string) (sys.Stat_t, experimentalsys.Errno) {
	if errno := f.checkReady(); errno != 0 {
		return sys.Stat_t{}, errno
	}
	rel, errno := cleanConfinedTempRel(p)
	if errno != 0 {
		return sys.Stat_t{}, errno
	}
	info, err := f.root.Stat(filepath.FromSlash(rel))
	if err != nil {
		return sys.Stat_t{}, osErrToSysErrno(err)
	}
	return osFileInfoToSysStat(info), 0
}

func (f *ConfinedTempFS) Lstat(p string) (sys.Stat_t, experimentalsys.Errno) {
	if errno := f.checkReady(); errno != 0 {
		return sys.Stat_t{}, errno
	}
	rel, errno := cleanConfinedTempRel(p)
	if errno != 0 {
		return sys.Stat_t{}, errno
	}
	info, err := f.root.Lstat(filepath.FromSlash(rel))
	if err != nil {
		return sys.Stat_t{}, osErrToSysErrno(err)
	}
	return osFileInfoToSysStat(info), 0
}

func (f *ConfinedTempFS) Mkdir(p string, perm fs.FileMode) experimentalsys.Errno {
	if errno := f.checkReady(); errno != 0 {
		return errno
	}
	if f.readOnly {
		return experimentalsys.EROFS
	}
	rel, errno := cleanConfinedTempRel(p)
	if errno != 0 {
		return errno
	}
	if perm == 0 {
		perm = 0o700
	}
	return f.alter(func(root *os.Root) error { return root.Mkdir(filepath.FromSlash(rel), perm) })
}

func (f *ConfinedTempFS) Rmdir(p string) experimentalsys.Errno {
	return f.remove(p, true)
}

func (f *ConfinedTempFS) Unlink(p string) experimentalsys.Errno {
	return f.remove(p, false)
}

func (f *ConfinedTempFS) remove(p string, folder bool) experimentalsys.Errno {
	if errno := f.checkReady(); errno != 0 {
		return errno
	}
	if f.readOnly {
		return experimentalsys.EROFS
	}
	rel, errno := cleanConfinedTempRel(p)
	if errno != 0 {
		return errno
	}
	return f.removeEntry(rel, folder)
}

func (f *ConfinedTempFS) removeEntry(rel string, dirOnly bool) experimentalsys.Errno {
	err := f.root.alter(func(root *os.Root) error { return fseffect.RemoveRootEntry(root, rel, dirOnly) })
	if err == nil {
		f.mu.Lock()
		for hf := range f.openFiles {
			if hf.rel == rel || (dirOnly && strings.HasPrefix(hf.rel, rel+"/")) {
				hf.rel = ""
			}
		}
		f.mu.Unlock()
		if f.Files != nil {
			f.Files.Removed(rel, dirOnly)
		}
		return 0
	}
	switch {
	case errors.Is(err, fseffect.ErrRootNotExist):
		return experimentalsys.ENOENT
	case errors.Is(err, fseffect.ErrRootNotDir):
		return experimentalsys.ENOTDIR
	case errors.Is(err, fseffect.ErrRootIsDir):
		return experimentalsys.EISDIR
	case errors.Is(err, fseffect.ErrRootNotEmpty):
		return experimentalsys.ENOTEMPTY
	case errors.Is(err, fseffect.ErrRootPerm):
		return experimentalsys.EPERM
	case errors.Is(err, fseffect.ErrRootAccess):
		return experimentalsys.EACCES
	case errors.Is(err, fseffect.ErrRootInvalid):
		return experimentalsys.EINVAL
	default:
		return osErrToSysErrno(err)
	}
}

func (f *ConfinedTempFS) Rename(from, to string) experimentalsys.Errno {
	if errno := f.checkReady(); errno != 0 {
		return errno
	}
	if f.readOnly {
		return experimentalsys.EROFS
	}
	src, e1 := cleanConfinedTempRel(from)
	if e1 != 0 {
		return e1
	}
	dst, e2 := cleanConfinedTempRel(to)
	if e2 != 0 {
		return e2
	}
	info, err := f.root.Lstat(filepath.FromSlash(src))
	if err != nil {
		return osErrToSysErrno(err)
	}
	if f.Files != nil {
		if err := f.Files.BeforeMove(src, dst, info.IsDir()); err != nil {
			return experimentalsys.EIO
		}
	}
	if errno := f.alter(func(root *os.Root) error { return root.Rename(filepath.FromSlash(src), filepath.FromSlash(dst)) }); errno != 0 {
		return errno
	}
	f.mu.Lock()
	for hf := range f.openFiles {
		switch {
		case hf.rel == src:
			hf.rel = dst
		case strings.HasPrefix(hf.rel, src+"/"):
			hf.rel = dst + strings.TrimPrefix(hf.rel, src)
		case src != dst && (hf.rel == dst || strings.HasPrefix(hf.rel, dst+"/")):
			hf.rel = ""
		}
	}
	f.mu.Unlock()
	if f.Files != nil {
		f.Files.Moved(src, dst, info.IsDir())
	}
	return 0
}

func (f *ConfinedTempFS) Readlink(p string) (string, experimentalsys.Errno) {
	if errno := f.checkReady(); errno != 0 {
		return "", errno
	}
	rel, errno := cleanConfinedTempRel(p)
	if errno != 0 {
		return "", errno
	}
	target, err := f.root.Readlink(filepath.FromSlash(rel))
	if err != nil {
		return "", osErrToSysErrno(err)
	}
	return target, 0
}

func (f *ConfinedTempFS) Symlink(oldName, linkName string) experimentalsys.Errno {
	if errno := f.checkReady(); errno != 0 {
		return errno
	}
	if f.readOnly {
		return experimentalsys.EROFS
	}
	rel, errno := cleanConfinedTempRel(linkName)
	if errno != 0 {
		return errno
	}
	return f.alter(func(root *os.Root) error { return root.Symlink(oldName, filepath.FromSlash(rel)) })
}

func (f *ConfinedTempFS) Utimens(p string, atim, mtim int64) experimentalsys.Errno {
	return f.UtimensWithFollow(p, atim, mtim, true)
}

func (f *ConfinedTempFS) UtimensWithFollow(p string, atim, mtim int64, follow bool) experimentalsys.Errno {
	if errno := f.checkReady(); errno != 0 {
		return errno
	}
	if f.readOnly {
		return experimentalsys.EROFS
	}
	rel, errno := cleanConfinedTempRel(p)
	if errno != 0 {
		return errno
	}
	relOS := filepath.FromSlash(rel)
	linfo, lerr := f.root.Lstat(relOS)
	if lerr != nil {
		return osErrToSysErrno(lerr)
	}
	if linfo.Mode()&os.ModeSymlink != 0 {
		if !follow {
			return experimentalsys.ENOTSUP
		}
	}
	info, serr := f.root.Stat(relOS)
	if serr != nil {
		return osErrToSysErrno(serr)
	}
	if !info.IsDir() && fspath.LinkCount(info) > 1 {
		return experimentalsys.EACCES
	}
	aTime, mTime := resolveConfinedTimes(info, atim, mtim)
	if errno := f.checkReady(); errno != 0 {
		return errno
	}
	return f.alter(func(root *os.Root) error { return root.Chtimes(relOS, aTime, mTime) })
}

func resolveConfinedTimes(info fs.FileInfo, atim, mtim int64) (time.Time, time.Time) {
	aTime, okAt := fseffect.AccessTime(info)
	if !okAt {
		aTime = info.ModTime()
	}
	mTime := info.ModTime()
	if atim != experimentalsys.UTIME_OMIT {
		aTime = time.Unix(0, atim)
	}
	if mtim != experimentalsys.UTIME_OMIT {
		mTime = time.Unix(0, mtim)
	}
	return aTime, mTime
}

type confinedTempFile struct {
	experimentalsys.UnimplementedFile
	fs       *ConfinedTempFS
	f        *tempFile
	rel      string
	readOnly bool
}

func (hf *confinedTempFile) Dev() (uint64, experimentalsys.Errno) {
	st, errno := hf.Stat()
	return st.Dev, errno
}

func (hf *confinedTempFile) Ino() (sys.Inode, experimentalsys.Errno) {
	st, errno := hf.Stat()
	return st.Ino, errno
}

func (hf *confinedTempFile) IsDir() (bool, experimentalsys.Errno) {
	st, errno := hf.Stat()
	return st.Mode.IsDir(), errno
}

func (hf *confinedTempFile) checkWriteAllowed() experimentalsys.Errno {
	if hf.readOnly {
		return experimentalsys.EROFS
	}
	if errno := hf.fs.checkReady(); errno != 0 {
		return errno
	}
	info, err := hf.f.Stat()
	if err != nil {
		return osErrToSysErrno(err)
	}
	if !info.IsDir() && fspath.LinkCount(info) > 1 {
		return experimentalsys.EACCES
	}
	return 0
}

func (hf *confinedTempFile) Stat() (sys.Stat_t, experimentalsys.Errno) {
	if errno := hf.fs.checkReady(); errno != 0 {
		return sys.Stat_t{}, errno
	}
	info, err := hf.f.Stat()
	if err != nil {
		return sys.Stat_t{}, osErrToSysErrno(err)
	}
	return osFileInfoToSysStat(info), 0
}

func (hf *confinedTempFile) Read(buf []byte) (int, experimentalsys.Errno) {
	if errno := hf.fs.checkReady(); errno != 0 {
		return 0, errno
	}
	n, err := hf.f.Read(buf)
	if errors.Is(err, io.EOF) {
		return n, 0
	}
	return n, osErrToSysErrno(err)
}

func (hf *confinedTempFile) Pread(buf []byte, off int64) (int, experimentalsys.Errno) {
	if errno := hf.fs.checkReady(); errno != 0 {
		return 0, errno
	}
	n, err := hf.f.ReadAt(buf, off)
	if errors.Is(err, io.EOF) {
		return n, 0
	}
	return n, osErrToSysErrno(err)
}

func truncateTo(size int64) func(*os.File) (int, error) {
	return func(f *os.File) (int, error) { return 0, f.Truncate(size) }
}

func (hf *confinedTempFile) currentRel() string {
	hf.fs.mu.Lock()
	defer hf.fs.mu.Unlock()
	return hf.rel
}

func (hf *confinedTempFile) Write(buf []byte) (int, experimentalsys.Errno) {
	if errno := hf.checkWriteAllowed(); errno != 0 {
		return 0, errno
	}
	if len(buf) == 0 {
		return 0, 0
	}
	if hf.fs.Files != nil {
		if rel := hf.currentRel(); rel != "" && hf.fs.Files.BeforeWrite(rel) != nil {
			return 0, experimentalsys.EIO
		}
	}
	n, err := hf.f.alter(func(f *os.File) (int, error) { return f.Write(buf) })
	if n > 0 && hf.fs.Files != nil {
		if rel := hf.currentRel(); rel != "" {
			hf.fs.Files.Changed(rel, false)
		}
	}
	return n, osErrToSysErrno(err)
}

func (hf *confinedTempFile) Pwrite(buf []byte, off int64) (int, experimentalsys.Errno) {
	if errno := hf.checkWriteAllowed(); errno != 0 {
		return 0, errno
	}
	if len(buf) == 0 {
		return 0, 0
	}
	if hf.fs.Files != nil {
		if rel := hf.currentRel(); rel != "" && hf.fs.Files.BeforeWrite(rel) != nil {
			return 0, experimentalsys.EIO
		}
	}
	n, err := hf.f.alter(func(f *os.File) (int, error) { return f.WriteAt(buf, off) })
	if n > 0 && hf.fs.Files != nil {
		if rel := hf.currentRel(); rel != "" {
			hf.fs.Files.Changed(rel, false)
		}
	}
	return n, osErrToSysErrno(err)
}

//nolint:govet // The Wazero filesystem interface returns a WASI errno.
func (hf *confinedTempFile) Seek(off int64, whence int) (int64, experimentalsys.Errno) {
	if errno := hf.fs.checkReady(); errno != 0 {
		return 0, errno
	}
	pos, err := hf.f.Seek(off, whence)
	return pos, osErrToSysErrno(err)
}

func (hf *confinedTempFile) Truncate(size int64) experimentalsys.Errno {
	if errno := hf.checkWriteAllowed(); errno != 0 {
		return errno
	}
	_, err := hf.f.alter(truncateTo(size))
	if err == nil && hf.fs.Files != nil {
		if rel := hf.currentRel(); rel != "" {
			hf.fs.Files.Changed(rel, size == 0)
		}
	}
	return osErrToSysErrno(err)
}

func (hf *confinedTempFile) Sync() experimentalsys.Errno {
	if hf.readOnly {
		return 0
	}
	if errno := hf.fs.checkReady(); errno != 0 {
		return errno
	}
	return osErrToSysErrno(hf.f.Sync())
}

func (hf *confinedTempFile) Datasync() experimentalsys.Errno { return hf.Sync() }

func (hf *confinedTempFile) Utimens(atim, mtim int64) experimentalsys.Errno {
	if errno := hf.checkWriteAllowed(); errno != 0 {
		return errno
	}
	openedInfo, err := hf.f.Stat()
	if err != nil {
		return osErrToSysErrno(err)
	}
	rel := hf.currentRel()
	if rel == "" {
		return experimentalsys.EACCES
	}
	relOS := filepath.FromSlash(rel)
	curInfo, err := hf.fs.root.Lstat(relOS)
	if err != nil {
		return osErrToSysErrno(err)
	}
	if !os.SameFile(openedInfo, curInfo) {
		return experimentalsys.EACCES
	}
	aTime, mTime := resolveConfinedTimes(openedInfo, atim, mtim)
	return hf.fs.alter(func(root *os.Root) error { return root.Chtimes(relOS, aTime, mTime) })
}

func (hf *confinedTempFile) Readdir(n int) ([]experimentalsys.Dirent, experimentalsys.Errno) {
	if errno := hf.fs.checkReady(); errno != 0 {
		return nil, errno
	}
	entries, err := hf.f.ReadDir(n)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, osErrToSysErrno(err)
	}
	out := make([]experimentalsys.Dirent, 0, len(entries))
	for _, de := range entries {
		var ino uint64
		if info, ierr := de.Info(); ierr == nil {
			if _, i, ok := fspath.StatDevIno(info); ok {
				ino = i
			}
		}
		out = append(out, experimentalsys.Dirent{
			Ino:  ino,
			Name: de.Name(),
			Type: de.Type(),
		})
	}
	return out, 0
}

func (hf *confinedTempFile) Close() experimentalsys.Errno {
	hf.fs.mu.Lock()
	delete(hf.fs.openFiles, hf)
	hf.fs.mu.Unlock()
	return osErrToSysErrno(hf.f.Close())
}
