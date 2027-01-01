//go:build linux

package linuxsandbox

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/pathrule"
)

// The performer's side of each call: it pins the parent of every name the
// call would create, link, or move, decides the name against the floors, and
// performs the call on what it pinned.

// perform decides and runs one call; it returns an opened descriptor, or -1.
func (f creationFloors) perform(call pathCall, dirs []int) (pathResult, int) {
	result, opened := f.performCall(call, dirs)
	if call.Op == callOpen && len(f.rules) > 0 {
		return f.withoutRuledReads(result, opened)
	}
	return result, opened
}

// withoutRuledReads gives up an opened file that a path rule keeps from being
// read. It looks at what was opened, so no change to the name can pass it.
func (f creationFloors) withoutRuledReads(result pathResult, opened int) (pathResult, int) {
	fd := opened
	if result.waiting != nil {
		fd = max(result.waiting.pin, result.waiting.reader)
	}
	if fd < 0 {
		return result, opened
	}
	where, err := objectPath(fd)
	refusal := &Refusal{Operation: refusalRead, Target: where}
	ruled := f.ruledName(fd, "", pathrule.Read)
	switch {
	case err != nil:
		refusal = &Refusal{Unexamined: true}
	case ruled != "":
		refusal.Target = ruled
	case !f.ruleHolds(where, pathrule.Read) && where != ownMemory():
		return result, opened
	}
	if result.waiting != nil {
		result.waiting.close()
	} else {
		_ = unix.Close(opened)
	}
	return pathResult{Errno: int(unix.EACCES), Refusal: refusal}, -1
}

// ownMemory is this process's memory file, which a link to /proc/self/mem
// leads to when this process follows it for a caller.
func ownMemory() string { return "/proc/" + strconv.Itoa(os.Getpid()) + "/mem" }

func (f creationFloors) performCall(call pathCall, dirs []int) (pathResult, int) {
	dir := func(i int) int {
		if i < len(dirs) {
			return dirs[i]
		}
		return unix.AT_FDCWD
	}
	unix.Umask(int(call.Umask & 0o777))
	if !strings.ContainsRune(call.Path, '/') {
		if result, opened, done := f.createPlainName(dir(0), call); done {
			return result.withCreationKind(call.Op), opened
		}
	}
	switch call.Op {
	case callMetadata:
		return f.metadata(dir(0), call), -1
	case callSessionBind:
		return f.bindSessionSocket(call, dirs), -1
	case callOpen:
		return f.open(dir(0), call)
	case callMkdir, callMknod, callSymlink:
		return f.create(dir(0), call).withCreationKind(call.Op), -1
	case callLink:
		return f.link(dir(0), dir(1), call), -1
	case callRename:
		return f.rename(dir(0), dir(1), call), -1
	case callUnlink:
		return f.unlink(dir(0), call), -1
	case callTruncate:
		return f.truncate(dir(0), call), -1
	}
	return pathResult{Errno: int(unix.ENOSYS)}, -1
}

func (result pathResult) withCreationKind(operation string) pathResult {
	if operation == callMkdir && result.Refusal != nil {
		result.Refusal.CreatesDirectory = true
	}
	return result
}

// createPlainName performs a call on a name the floors allow where it is
// directly on the caller's directory, with this copy of its
// path. An open that would follow a final symlink is attempted without
// following; a symlink there takes the full decision, since its target is the
// name that would be created or written.
func (f creationFloors) createPlainName(dirfd int, call pathCall) (pathResult, int, bool) {
	switch call.Op {
	case callOpen:
		if call.Flags&openWriteFlags == 0 {
			return pathResult{}, -1, false
		}
	case callMkdir, callMknod, callSymlink, callUnlink:
	default:
		return pathResult{}, -1, false
	}
	base := filepath.Base(strings.TrimRight(call.Path, "/"))
	if base == "." || base == ".." || base == "/" {
		return pathResult{}, -1, false
	}
	where, err := folderPath(dirfd)
	if err != nil || !filepath.IsAbs(where) {
		return pathResult{}, -1, false
	}
	p := parent{fd: dirfd, base: base, path: joinName(where, base)}
	if f.refusesCall(call.Op, p.path) {
		return pathResult{}, -1, false
	}
	switch call.Op {
	case callOpen:
		if ruled := f.ruledName(dirfd, base, pathrule.Write); ruled != "" {
			return ruledRefusal(refusalCreate, ruled), -1, true
		}
		follows := call.Flags&unix.O_NOFOLLOW == 0 && call.Resolve&unix.RESOLVE_NO_SYMLINKS == 0
		how := unix.OpenHow{Flags: call.Flags | unix.O_NOFOLLOW, Mode: uint64(call.Mode), Resolve: call.Resolve}
		fd, waiting, err := openOrWait(dirfd, call.Path, how)
		if follows && errors.Is(err, unix.ELOOP) {
			return pathResult{}, -1, false
		}
		result := f.writeResult(err, refusalCreate, p)
		result.waiting = waiting
		return result, fd, true
	case callMkdir:
		return f.writeResult(unix.Mkdirat(dirfd, call.Path, call.Mode), refusalCreate, p), -1, true
	case callMknod:
		return f.writeResult(unix.Mknodat(dirfd, call.Path, call.Mode, int(call.Dev)), refusalCreate, p), -1, true
	case callSymlink:
		return f.writeResult(unix.Symlinkat(call.Content, dirfd, call.Path), refusalCreate, p), -1, true
	case callUnlink:
		return f.writeResult(unix.Unlinkat(dirfd, call.Path, int(call.Flags)), refusalUnlink, p), -1, true
	}
	return pathResult{}, -1, false
}

// parent is a name's directory, pinned, and the name's last component.
type parent struct {
	fd   int
	base string
	// path is where the name is now, in the sandbox's view.
	path string
}

func (p parent) close() {
	if p.fd >= 0 {
		_ = unix.Close(p.fd)
	}
}

// errPlainName marks a last component that names no new entry: "." or "..".
var errPlainName = errors.New("last component creates nothing")

// resolveParent pins the directory a path's last component lives in. Its
// resolution follows the caller's own rules for openat2.
func resolveParent(dirfd int, path string, resolve uint64) (parent, error) {
	trimmed := strings.TrimRight(path, "/")
	if trimmed == "" {
		return parent{fd: -1}, errPlainName
	}
	dirPart, base := ".", trimmed
	if i := strings.LastIndexByte(trimmed, '/'); i >= 0 {
		dirPart, base = trimmed[:i], trimmed[i+1:]
		if dirPart == "" {
			dirPart = "/"
		}
	}
	if base == "." || base == ".." {
		return parent{fd: -1}, errPlainName
	}
	how := unix.OpenHow{Flags: unix.O_PATH | unix.O_DIRECTORY | unix.O_CLOEXEC, Resolve: resolve}
	fd, err := unix.Openat2(dirfd, dirPart, &how)
	if err != nil {
		return parent{fd: -1}, err
	}
	where, err := folderPath(fd)
	if err != nil {
		_ = unix.Close(fd)
		return parent{fd: -1}, err
	}
	return parent{fd: fd, base: base, path: joinName(where, base)}, nil
}

// folderPath names a pinned directory in the sandbox's view. The kernel spells
// no path longer than a page; for a directory below that, the answer is the
// nearest ancestor it can spell with "..." beneath. A protected location is
// shorter, so one that holds the directory holds that ancestor too.
func folderPath(fd int) (string, error) {
	where, err := objectPath(fd)
	if !errors.Is(err, unix.ENAMETOOLONG) {
		return where, err
	}
	for at := fd; ; {
		above, err := unix.Openat(at, "..", unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if at != fd {
			_ = unix.Close(at)
		}
		if err != nil {
			return "", err
		}
		where, err = objectPath(above)
		if !errors.Is(err, unix.ENAMETOOLONG) {
			_ = unix.Close(above)
			return joinName(where, unspelledFolder), err
		}
		at = above
	}
}

// objectPath names what a descriptor holds, where the kernel can spell it.
func objectPath(fd int) (string, error) {
	return os.Readlink("/proc/self/fd/" + strconv.Itoa(fd))
}

// entryPath names what fd holds after dir and path led to it.
func entryPath(fd, dir int, path string) (string, error) {
	where, err := objectPath(fd)
	if !errors.Is(err, unix.ENAMETOOLONG) {
		return where, err
	}
	p, err := resolveParent(dir, path, 0)
	if errors.Is(err, errPlainName) {
		return folderPath(fd)
	}
	p.close()
	return p.path, err
}

func joinName(dir, base string) string {
	if dir == "/" {
		return "/" + base
	}
	return dir + "/" + base
}

// maxSymlinkHops matches the kernel's bound on followed links.
const maxSymlinkHops = 40

// followFinal resolves a final component that is a symlink, as an open that
// creates would follow it, so the floors see the name it would create.
func followFinal(p parent) (parent, error) {
	for hops := 0; hops < maxSymlinkHops; hops++ {
		if !isSymlinkAt(p.fd, p.base) {
			return p, nil
		}
		target, err := readlinkat(p.fd, p.base)
		if err != nil {
			return p, err
		}
		from := p.fd
		if strings.HasPrefix(target, "/") {
			from = unix.AT_FDCWD
		}
		next, err := resolveParent(from, target, 0)
		p.close()
		if err != nil {
			return parent{fd: -1}, err
		}
		p = next
	}
	p.close()
	return parent{fd: -1}, unix.ELOOP
}

func isSymlinkAt(dirfd int, name string) bool {
	var st unix.Stat_t
	return unix.Fstatat(dirfd, name, &st, unix.AT_SYMLINK_NOFOLLOW) == nil && st.Mode&unix.S_IFMT == unix.S_IFLNK
}

func readlinkat(dirfd int, name string) (string, error) {
	buf := make([]byte, unix.PathMax)
	n, err := unix.Readlinkat(dirfd, name, buf)
	if err != nil {
		return "", err
	}
	return string(buf[:n]), nil
}

// refusal records a floor's refusal in the macOS kernel's vocabulary. Where a
// mask already makes the location read-only the answer is the kernel's own,
// EROFS; a location no mask covers yet answers EACCES.
func refusal(operation string, p parent) pathResult {
	errno := unix.EACCES
	if readOnlyMount(p.fd, "") || readOnlyMount(p.fd, p.base) {
		errno = unix.EROFS
	}
	return pathResult{Errno: int(errno), Refusal: &Refusal{Operation: operation, Target: p.path}}
}

// readOnlyMount reports whether the entry, or the directory itself when name
// is empty, lies on a read-only mount.
func readOnlyMount(dirfd int, name string) bool {
	fd := dirfd
	if name != "" {
		opened, err := unix.Openat(dirfd, name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			return false
		}
		defer func() { _ = unix.Close(opened) }()
		fd = opened
	}
	var st unix.Statfs_t
	return unix.Fstatfs(fd, &st) == nil && st.Flags&unix.ST_RDONLY != 0
}

const (
	refusalCreate = "file-write-create"
	refusalUnlink = "file-write-unlink"
	refusalRead   = "file-read-data"
)

func errnoResult(err error) pathResult {
	if err == nil {
		return pathResult{}
	}
	return pathResult{Errno: int(errnoOf(err, unix.EIO))}
}

// readableHandle exchanges a path handle for one that also reads. The kernel
// gives a caller no path handle that another process opened. A folder or file
// serves the same uses through a readable one. This process opens it under the
// caller's own mounts and Landlock rules, and refuses read-denied locations so
// a late-appearing protected folder cannot be opened for listing either. For
// anything else openat2 answers as on a kernel that lacks it.
func (f creationFloors) readableHandle(fd int) (int, error) {
	defer func() { _ = unix.Close(fd) }()
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return -1, err
	}
	if kind := st.Mode & unix.S_IFMT; kind != unix.S_IFDIR && kind != unix.S_IFREG {
		return -1, unix.ENOSYS
	}
	where, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(fd))
	if err != nil {
		return -1, err
	}
	if f.hidesReadPath(where) {
		return -1, unix.EACCES
	}
	return unix.Open("/proc/self/fd/"+strconv.Itoa(fd), unix.O_RDONLY|unix.O_CLOEXEC, 0)
}

func (f creationFloors) open(dirfd int, call pathCall) (pathResult, int) {
	how := unix.OpenHow{Flags: call.Flags, Mode: uint64(call.Mode), Resolve: call.Resolve}
	writes := call.Flags&unix.O_ACCMODE != unix.O_RDONLY || call.Flags&unix.O_TRUNC != 0
	if call.Flags&unix.O_CREAT == 0 && !writes {
		// An openat2 that neither creates nor writes is the caller's own open.
		fd, waiting, err := openOrWait(dirfd, call.Path, how)
		if err == nil && call.Flags&unix.O_PATH != 0 {
			fd, err = f.readableHandle(fd)
		}
		result := errnoResult(err)
		result.waiting = waiting
		return result, fd
	}
	p, err := resolveParent(dirfd, call.Path, call.Resolve)
	if errors.Is(err, errPlainName) || (err == nil && strings.HasSuffix(call.Path, "/")) {
		if err == nil && f.refuses(createEntry, p.path) {
			defer p.close()
			return refusal(refusalCreate, p), -1
		}
		p.close()
		fd, err := unix.Openat2(dirfd, call.Path, &how)
		return errnoResult(err), fd
	}
	if err != nil {
		return errnoResult(err), -1
	}
	if call.Flags&(unix.O_NOFOLLOW|unix.O_EXCL) == 0 && call.Resolve&unix.RESOLVE_NO_SYMLINKS == 0 {
		if p, err = followFinal(p); err != nil {
			return errnoResult(err), -1
		}
	}
	defer p.close()
	var st unix.Stat_t
	exists := unix.Fstatat(p.fd, p.base, &st, unix.AT_SYMLINK_NOFOLLOW) == nil
	if (!exists || writes) && f.refuses(createEntry, p.path) {
		return refusal(refusalCreate, p), -1
	}
	if ruled := f.ruledName(p.fd, p.base, pathrule.Write); writes && ruled != "" {
		return ruledRefusal(refusalCreate, ruled), -1
	}
	// The final component was resolved above; a symlink swapped in since then
	// fails rather than redirecting the open.
	final := unix.OpenHow{Flags: call.Flags | unix.O_NOFOLLOW, Mode: uint64(call.Mode), Resolve: call.Resolve & unix.RESOLVE_NO_XDEV}
	fd, waiting, err := openOrWait(p.fd, p.base, final)
	result := f.writeResult(err, refusalCreate, p)
	result.waiting = waiting
	return result, fd
}

func (f creationFloors) create(dirfd int, call pathCall) pathResult {
	p, err := resolveParent(dirfd, call.Path, 0)
	if errors.Is(err, errPlainName) {
		return errnoResult(plainCreate(dirfd, call))
	}
	if err != nil {
		return errnoResult(err)
	}
	defer p.close()
	if f.refusesCall(call.Op, p.path) {
		return refusal(refusalCreate, p)
	}
	switch call.Op {
	case callMkdir:
		return f.writeResult(unix.Mkdirat(p.fd, p.base, call.Mode), refusalCreate, p)
	case callMknod:
		return f.writeResult(unix.Mknodat(p.fd, p.base, call.Mode, int(call.Dev)), refusalCreate, p)
	default:
		return f.writeResult(unix.Symlinkat(call.Content, p.fd, p.base), refusalCreate, p)
	}
}

// plainCreate runs a create whose last component is "." or "..", which can
// only fail; the caller's own spelling chooses which error.
func plainCreate(dirfd int, call pathCall) error {
	switch call.Op {
	case callMkdir:
		return unix.Mkdirat(dirfd, call.Path, call.Mode)
	case callMknod:
		return unix.Mknodat(dirfd, call.Path, call.Mode, int(call.Dev))
	default:
		return unix.Symlinkat(call.Content, dirfd, call.Path)
	}
}

func (f creationFloors) link(olddir, newdir int, call pathCall) pathResult {
	linkDir, linkName, linkFlags := olddir, call.Path, int(call.Flags)
	if call.Path == "" && call.Flags&unix.AT_EMPTY_PATH != 0 {
		where, err := entryPath(olddir, olddir, "")
		if err != nil {
			return errnoResult(err)
		}
		if f.refuses(renameSource, where) {
			return pathResult{Errno: int(unix.EACCES), Refusal: &Refusal{Operation: refusalCreate, Target: strings.TrimSuffix(where, " (deleted)")}}
		}
	} else {
		old, err := resolveParent(olddir, call.Path, 0)
		if errors.Is(err, errPlainName) {
			return errnoResult(unix.Linkat(olddir, call.Path, newdir, call.NewPath, int(call.Flags)))
		}
		if err != nil {
			return errnoResult(err)
		}
		defer func() { old.close() }()
		if f.refuses(renameSource, old.path) {
			return refusal(refusalCreate, old)
		}
		linkDir, linkName = old.fd, old.base
		if call.Flags&unix.AT_SYMLINK_FOLLOW != 0 && isSymlinkAt(old.fd, old.base) {
			resolved, err := followFinal(old)
			if err != nil {
				return errnoResult(err)
			}
			old = resolved
			if f.refuses(renameSource, old.path) {
				return refusal(refusalCreate, old)
			}
			var st unix.Stat_t
			if unix.Fstatat(old.fd, old.base, &st, unix.AT_SYMLINK_NOFOLLOW) == nil {
				linkDir, linkName = old.fd, old.base
				linkFlags &^= unix.AT_SYMLINK_FOLLOW
			} else {
				// Procfs magic link to an unlinked O_TMPFILE descriptor: let
				// the kernel link from the caller's original link path.
				linkDir, linkName = olddir, call.Path
			}
		}
	}
	p, err := resolveParent(newdir, call.NewPath, 0)
	if errors.Is(err, errPlainName) {
		return errnoResult(unix.Linkat(linkDir, linkName, newdir, call.NewPath, linkFlags))
	}
	if err != nil {
		return errnoResult(err)
	}
	defer p.close()
	if f.refuses(placeEntry, p.path) {
		return refusal(refusalCreate, p)
	}
	return f.writeResult(unix.Linkat(linkDir, linkName, p.fd, p.base, linkFlags), refusalCreate, p)
}

func (f creationFloors) rename(olddir, newdir int, call pathCall) pathResult {
	old, err := resolveParent(olddir, call.Path, 0)
	if errors.Is(err, errPlainName) {
		return errnoResult(unix.Renameat2(olddir, call.Path, newdir, call.NewPath, uint(call.Flags)))
	}
	if err != nil {
		return errnoResult(err)
	}
	defer old.close()
	target, err := resolveParent(newdir, call.NewPath, 0)
	if errors.Is(err, errPlainName) {
		return errnoResult(unix.Renameat2(olddir, call.Path, newdir, call.NewPath, uint(call.Flags)))
	}
	if err != nil {
		return errnoResult(err)
	}
	defer target.close()
	exchange := call.Flags&unix.RENAME_EXCHANGE != 0
	if pin := f.pinnedAncestorForMove(old.path, exchange); pin != "" {
		old.path = pin
		return refusal(refusalUnlink, old)
	}
	if pin := f.pinnedAncestorForMove(target.path, true); pin != "" {
		target.path = pin
		return refusal(refusalUnlink, target)
	}
	crosses := f.crossesNamedFloor(old.path, target.path)
	switch {
	case f.refuses(renameSource, old.path), exchange && f.refuses(renameSource, target.path):
		return refusal(refusalUnlink, old)
	case f.refuses(placeEntry, target.path), exchange && f.refuses(placeEntry, old.path):
		return refusal(refusalCreate, target)
	case (exchange || crosses) && f.dirHoldsNamedFloor(old):
		if exchange {
			return refusal(refusalCreate, target)
		}
		return refusal(refusalUnlink, old)
	case exchange && f.dirHoldsNamedFloor(target):
		return refusal(refusalCreate, target)
	case f.moveCarriesRuled(old, target.path), exchange && f.moveCarriesRuled(target, old.path):
		return refusal(refusalUnlink, old)
	}
	err = unix.Renameat2(old.fd, old.base, target.fd, target.base, uint(call.Flags))
	return f.writeResult(err, refusalCreate, target, old)
}

// dirHoldsNamedFloor reports whether p names an existing directory containing
// any entry whose basename matches a NamedFloor.
func (f creationFloors) dirHoldsNamedFloor(p parent) bool {
	return len(f.names) > 0 && anyBelow(p, func(path string) bool {
		return f.isNamedFloorBase(filepath.Base(path)) && !f.exactGrant(path)
	})
}

// moveCarriesRuled reports whether p names a folder holding an entry that a
// path rule keeps closed here or would keep closed below to.
func (f creationFloors) moveCarriesRuled(p parent, to string) bool {
	return f.moveChangesRules(p.path, to) && anyBelow(p, func(path string) bool {
		return f.ruleHolds(path, pathrule.Write) || f.ruleHolds(to+strings.TrimPrefix(path, p.path), pathrule.Write)
	})
}

// anyBelow reports whether p names an existing folder with an entry below it
// that found accepts, or with more than it looks through.
func anyBelow(p parent, found func(path string) bool) bool {
	var st unix.Stat_t
	if unix.Fstatat(p.fd, p.base, &st, unix.AT_SYMLINK_NOFOLLOW) != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return false
	}
	rootFD, err := unix.Openat(p.fd, p.base, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return true
	}
	type dirItem struct {
		fd   int
		path string
	}
	queue := []dirItem{{fd: rootFD, path: p.path}}
	closeQueue := func() {
		for _, item := range queue {
			_ = unix.Close(item.fd)
		}
	}
	seen := 0
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		dirFile := os.NewFile(uintptr(cur.fd), cur.path)
		entries, err := dirFile.ReadDir(-1)
		if err != nil {
			_ = dirFile.Close()
			closeQueue()
			return true
		}
		for _, entry := range entries {
			seen++
			if seen > 4096 {
				_ = dirFile.Close()
				closeQueue()
				return true
			}
			name := entry.Name()
			childPath := joinName(cur.path, name)
			if found(childPath) {
				_ = dirFile.Close()
				closeQueue()
				return true
			}
			if entry.IsDir() {
				subFD, err := unix.Openat(int(dirFile.Fd()), name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
				if err != nil {
					_ = dirFile.Close()
					closeQueue()
					return true
				}
				queue = append(queue, dirItem{fd: subFD, path: childPath})
			}
		}
		_ = dirFile.Close()
	}
	return false
}

func (f creationFloors) unlink(dirfd int, call pathCall) pathResult {
	p, err := resolveParent(dirfd, call.Path, 0)
	if errors.Is(err, errPlainName) {
		return errnoResult(unix.Unlinkat(dirfd, call.Path, int(call.Flags)))
	}
	if err != nil {
		return errnoResult(err)
	}
	defer p.close()
	if pin := f.pinnedAncestorForMove(p.path, false); pin != "" {
		p.path = pin
		return refusal(refusalUnlink, p)
	}
	if f.refuses(renameSource, p.path) {
		return refusal(refusalUnlink, p)
	}
	return f.writeResult(unix.Unlinkat(p.fd, p.base, int(call.Flags)), refusalUnlink, p)
}

func (f creationFloors) truncate(dirfd int, call pathCall) pathResult {
	p, err := resolveParent(dirfd, call.Path, 0)
	if errors.Is(err, errPlainName) {
		return pathResult{Errno: int(unix.EISDIR)}
	}
	if err != nil {
		return errnoResult(err)
	}
	if p, err = followFinal(p); err != nil {
		return errnoResult(err)
	}
	defer p.close()
	if f.refuses(createEntry, p.path) {
		return refusal(refusalCreate, p)
	}
	fd, err := unix.Openat(p.fd, p.base, unix.O_WRONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return f.writeResult(err, refusalCreate, p)
	}
	defer func() { _ = unix.Close(fd) }()
	if ruled := f.ruledName(fd, "", pathrule.Write); ruled != "" {
		return ruledRefusal(refusalCreate, ruled)
	}
	return f.writeResult(unix.Ftruncate(fd, int64(call.Dev)), refusalCreate, p)
}

// Report a kernel-denied write whose pinned parent lies on a read-only mount
// beyond the granted write geometry.
func (f creationFloors) writeResult(err error, operation string, parents ...parent) pathResult {
	result := errnoResult(err)
	if !errors.Is(err, unix.EROFS) {
		return result
	}
	for _, p := range parents {
		gone := strings.HasSuffix(filepath.Dir(p.path), " (deleted)")
		if !gone && f.outsideWriteGrants(p.path) && readOnlyMount(p.fd, "") {
			result.Refusal = &Refusal{Operation: operation, Target: p.path}
			break
		}
	}
	return result
}

func (f creationFloors) outsideWriteGrants(path string) bool {
	return filepath.IsAbs(path) && !strings.HasSuffix(path, " (deleted)") &&
		!underAny(path, f.writeRoots) && !slices.Contains(f.writeFiles, path)
}

func (f creationFloors) metadata(dir int, call pathCall) pathResult {
	fd := dir
	if call.Path != "" {
		handle, err := unix.Openat(dir, call.Path, int(call.Flags)|unix.O_PATH|unix.O_CLOEXEC, 0)
		if err != nil && len(f.rules) > 0 {
			return errnoResult(err)
		}
		if err != nil {
			return pathResult{}
		}
		defer func() { _ = unix.Close(handle) }()
		fd = handle
	}
	if len(f.rules) > 0 {
		access := pathrule.Write
		if call.Content == refusalRead {
			access = pathrule.Read
		}
		if ruled := f.ruledName(fd, "", access); ruled != "" {
			return ruledRefusal(call.Content, ruled)
		}
		path, err := entryPath(fd, dir, call.Path)
		if err != nil {
			// A rule cannot be decided for a file without a name.
			return errnoResult(unix.EACCES)
		}
		if f.ruleHolds(path, access) {
			return ruledRefusal(call.Content, path)
		}
	}
	if call.Content == refusalRead || !readOnlyMount(fd, "") {
		return pathResult{}
	}
	path, err := entryPath(fd, dir, call.Path)
	if err != nil || !f.outsideWriteGrants(path) {
		return pathResult{}
	}
	return pathResult{Errno: int(unix.EROFS), Refusal: &Refusal{Operation: call.Content, Target: path}}
}
