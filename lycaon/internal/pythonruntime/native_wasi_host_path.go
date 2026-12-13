package pythonruntime

import (
	"math"
	"path"
	"strings"

	experimentalsys "github.com/tetratelabs/wazero/experimental/sys"
	"github.com/tetratelabs/wazero/sys"
)

func resolveDirRelPath(entry *nativeFD, rawRel string) (string, uint32) {
	if strings.ContainsRune(rawRel, 0) {
		return "", wasiErrnoInval
	}
	if strings.HasPrefix(rawRel, "/") {
		return "", wasiErrnoPerm
	}
	if rawRel == "" || rawRel == "." {
		if entry.relPath == "" {
			return ".", wasiErrnoSuccess
		}
		return entry.relPath, wasiErrnoSuccess
	}
	cleanedRel := path.Clean(rawRel)
	if cleanedRel == ".." || strings.HasPrefix(cleanedRel, "../") {
		return "", wasiErrnoPerm
	}
	base := entry.relPath
	if base == "" || base == "." {
		if cleanedRel == "." {
			return ".", wasiErrnoSuccess
		}
		return cleanedRel, wasiErrnoSuccess
	}
	joined := path.Clean(base + "/" + cleanedRel)
	if joined == ".." || strings.HasPrefix(joined, "../") {
		return "", wasiErrnoPerm
	}
	return joined, wasiErrnoSuccess
}

func (h *nativeWASIHost) handlePathOpen(mem []byte, args []uint64) uint32 {
	if len(args) < 9 {
		return wasiErrnoInval
	}
	dirEntry, ok := h.getFD(wasiWord(args[0]))
	if !ok || !dirEntry.isDir {
		return wasiErrnoBadf
	}
	dirflags := wasiWord(args[1])
	pathBytes, ok := memSlice(mem, wasiWord(args[2]), wasiWord(args[3]))
	if !ok {
		return wasiErrnoFault
	}
	oflags := wasiWord(args[4])
	rightsBase := args[5]
	fdflags := wasiWord(args[7])
	if fdflags > math.MaxUint16 {
		return wasiErrnoInval
	}
	outFDPtr := wasiWord(args[8])

	rel, relErr := resolveDirRelPath(dirEntry, string(pathBytes))
	if relErr != wasiErrnoSuccess {
		return relErr
	}

	var sysOflag experimentalsys.Oflag
	isDirOpen := oflags&wasiOflagDirectory != 0
	wantRead := rightsBase&wasiRightFdRead != 0
	wantWrite := !isDirOpen && (rightsBase&wasiRightFdWrite != 0 || oflags&(wasiOflagCreat|wasiOflagTrunc) != 0 || fdflags&wasiFdflagAppend != 0)
	switch {
	case wantRead && wantWrite:
		sysOflag = experimentalsys.O_RDWR
	case wantWrite:
		sysOflag = experimentalsys.O_WRONLY
	default:
		sysOflag = experimentalsys.O_RDONLY
	}
	if oflags&wasiOflagCreat != 0 {
		sysOflag |= experimentalsys.O_CREAT
	}
	if oflags&wasiOflagExcl != 0 {
		sysOflag |= experimentalsys.O_EXCL
	}
	if oflags&wasiOflagTrunc != 0 {
		sysOflag |= experimentalsys.O_TRUNC
	}
	if oflags&wasiOflagDirectory != 0 {
		sysOflag |= experimentalsys.O_DIRECTORY
	}
	if fdflags&wasiFdflagAppend != 0 {
		sysOflag |= experimentalsys.O_APPEND
	}
	if dirflags&1 == 0 {
		sysOflag |= experimentalsys.O_NOFOLLOW
	}

	f, errno := dirEntry.fs.OpenFile(rel, sysOflag, 0o644)
	if errno != 0 {
		return sysErrnoToWASI(errno)
	}
	isDir := oflags&wasiOflagDirectory != 0
	if !isDir {
		if st, serr := f.Stat(); serr == 0 && st.Mode.IsDir() {
			isDir = true
		}
	}

	h.mu.Lock()
	newFD := h.nextFD
	h.nextFD++
	h.fds[newFD] = &nativeFD{
		fs:      dirEntry.fs,
		relPath: rel,
		file:    f,
		isDir:   isDir,
		fdflags: uint16(fdflags),
	}
	h.mu.Unlock()

	if !putU32(mem, outFDPtr, newFD) {
		return wasiErrnoFault
	}
	return wasiErrnoSuccess
}

func (h *nativeWASIHost) handlePathFilestatGet(mem []byte, args []uint64) uint32 {
	if len(args) < 5 {
		return wasiErrnoInval
	}
	dirEntry, ok := h.getFD(wasiWord(args[0]))
	if !ok || !dirEntry.isDir {
		return wasiErrnoBadf
	}
	flags := wasiWord(args[1])
	pathBytes, ok := memSlice(mem, wasiWord(args[2]), wasiWord(args[3]))
	if !ok {
		return wasiErrnoFault
	}
	rel, relErr := resolveDirRelPath(dirEntry, string(pathBytes))
	if relErr != wasiErrnoSuccess {
		return relErr
	}
	var (
		st    sys.Stat_t
		errno experimentalsys.Errno
	)
	if flags&1 != 0 {
		st, errno = dirEntry.fs.Stat(rel)
	} else {
		st, errno = dirEntry.fs.Lstat(rel)
	}
	if errno != 0 {
		return sysErrnoToWASI(errno)
	}
	if !writeFilestat(mem, wasiWord(args[4]), st) {
		return wasiErrnoFault
	}
	return wasiErrnoSuccess
}

func (h *nativeWASIHost) handlePathFilestatSetTimes(mem []byte, args []uint64) uint32 {
	if len(args) < 7 {
		return wasiErrnoInval
	}
	dirEntry, ok := h.getFD(wasiWord(args[0]))
	if !ok || !dirEntry.isDir {
		return wasiErrnoBadf
	}
	lookupFlags := wasiWord(args[1])
	if !validateWASILookupFlags(lookupFlags) {
		return wasiErrnoInval
	}
	pathBytes, ok := memSlice(mem, wasiWord(args[2]), wasiWord(args[3]))
	if !ok {
		return wasiErrnoFault
	}
	rel, relErr := resolveDirRelPath(dirEntry, string(pathBytes))
	if relErr != wasiErrnoSuccess {
		return relErr
	}
	atim, mtim, validTimes := resolveWASITimesChecked(h.clock, wasiDuration(args[4]).Nanoseconds(), wasiDuration(args[5]).Nanoseconds(), wasiWord(args[6]))
	if !validTimes {
		return wasiErrnoInval
	}
	follow := lookupFlags&wasiLookupSymlinkFollow != 0
	if ufs, ok := dirEntry.fs.(utimensFollowFS); ok {
		return sysErrnoToWASI(ufs.UtimensWithFollow(rel, atim, mtim, follow))
	}
	return sysErrnoToWASI(dirEntry.fs.Utimens(rel, atim, mtim))
}

func (h *nativeWASIHost) handlePathSimple(mem []byte, args []uint64, op string) uint32 {
	if len(args) < 3 {
		return wasiErrnoInval
	}
	dirEntry, ok := h.getFD(wasiWord(args[0]))
	if !ok || !dirEntry.isDir {
		return wasiErrnoBadf
	}
	pathBytes, ok := memSlice(mem, wasiWord(args[1]), wasiWord(args[2]))
	if !ok {
		return wasiErrnoFault
	}
	rel, relErr := resolveDirRelPath(dirEntry, string(pathBytes))
	if relErr != wasiErrnoSuccess {
		return relErr
	}
	switch op {
	case "mkdir":
		return sysErrnoToWASI(dirEntry.fs.Mkdir(rel, 0o755))
	case "rmdir":
		return sysErrnoToWASI(dirEntry.fs.Rmdir(rel))
	case "unlink":
		return sysErrnoToWASI(dirEntry.fs.Unlink(rel))
	default:
		return wasiErrnoNosys
	}
}

func (h *nativeWASIHost) handlePathRename(mem []byte, args []uint64) uint32 {
	if len(args) < 6 {
		return wasiErrnoInval
	}
	oldDir, ok := h.getFD(wasiWord(args[0]))
	if !ok || !oldDir.isDir {
		return wasiErrnoBadf
	}
	newDir, ok := h.getFD(wasiWord(args[3]))
	if !ok || !newDir.isDir {
		return wasiErrnoBadf
	}
	if oldDir.fs != newDir.fs {
		return wasiErrnoXdev
	}
	oldBytes, ok := memSlice(mem, wasiWord(args[1]), wasiWord(args[2]))
	if !ok {
		return wasiErrnoFault
	}
	newBytes, ok := memSlice(mem, wasiWord(args[4]), wasiWord(args[5]))
	if !ok {
		return wasiErrnoFault
	}
	oldRel, err1 := resolveDirRelPath(oldDir, string(oldBytes))
	if err1 != wasiErrnoSuccess {
		return err1
	}
	newRel, err2 := resolveDirRelPath(newDir, string(newBytes))
	if err2 != wasiErrnoSuccess {
		return err2
	}
	if wsFS, ok := oldDir.fs.(*WorkspaceSysFS); ok {
		return runtimeErrnoToWASI(wsFS.RenameErrno(oldRel, newRel))
	}
	return sysErrnoToWASI(oldDir.fs.Rename(oldRel, newRel))
}

func runtimeErrnoToWASI(e Errno) uint32 {
	switch e {
	case ErrnoSuccess:
		return wasiErrnoSuccess
	case ErrnoEXDEV:
		return wasiErrnoXdev
	default:
		return sysErrnoToWASI(ErrnoToSys(e))
	}
}

func (h *nativeWASIHost) handlePathReadlink(mem []byte, args []uint64) uint32 {
	if len(args) < 6 {
		return wasiErrnoInval
	}
	dirEntry, ok := h.getFD(wasiWord(args[0]))
	if !ok || !dirEntry.isDir {
		return wasiErrnoBadf
	}
	pathBytes, ok := memSlice(mem, wasiWord(args[1]), wasiWord(args[2]))
	if !ok {
		return wasiErrnoFault
	}
	rel, relErr := resolveDirRelPath(dirEntry, string(pathBytes))
	if relErr != wasiErrnoSuccess {
		return relErr
	}
	target, errno := dirEntry.fs.Readlink(rel)
	if errno != 0 {
		return sysErrnoToWASI(errno)
	}
	dst, ok := memSlice(mem, wasiWord(args[3]), wasiWord(args[4]))
	if !ok {
		return wasiErrnoFault
	}
	n := copy(dst, target)
	copied := uint32(0)
	if !addWASIBytes(&copied, n, wasiWord(args[4])) || !putU32(mem, wasiWord(args[5]), copied) {
		return wasiErrnoFault
	}
	return wasiErrnoSuccess
}

func (h *nativeWASIHost) handlePathLink(mem []byte, args []uint64) uint32 {
	if len(args) < 7 {
		return wasiErrnoInval
	}
	oldDir, ok := h.getFD(wasiWord(args[0]))
	if !ok || !oldDir.isDir {
		return wasiErrnoBadf
	}
	newDir, ok := h.getFD(wasiWord(args[4]))
	if !ok || !newDir.isDir {
		return wasiErrnoBadf
	}
	if oldDir.fs != newDir.fs {
		return wasiErrnoXdev
	}
	oldBytes, ok := memSlice(mem, wasiWord(args[2]), wasiWord(args[3]))
	if !ok {
		return wasiErrnoFault
	}
	newBytes, ok := memSlice(mem, wasiWord(args[5]), wasiWord(args[6]))
	if !ok {
		return wasiErrnoFault
	}
	oldRel, err1 := resolveDirRelPath(oldDir, string(oldBytes))
	if err1 != wasiErrnoSuccess {
		return err1
	}
	newRel, err2 := resolveDirRelPath(newDir, string(newBytes))
	if err2 != wasiErrnoSuccess {
		return err2
	}
	return sysErrnoToWASI(oldDir.fs.Link(oldRel, newRel))
}

func (h *nativeWASIHost) handlePathSymlink(mem []byte, args []uint64) uint32 {
	if len(args) < 5 {
		return wasiErrnoInval
	}
	dirEntry, ok := h.getFD(wasiWord(args[2]))
	if !ok || !dirEntry.isDir {
		return wasiErrnoBadf
	}
	oldBytes, ok := memSlice(mem, wasiWord(args[0]), wasiWord(args[1]))
	if !ok {
		return wasiErrnoFault
	}
	newBytes, ok := memSlice(mem, wasiWord(args[3]), wasiWord(args[4]))
	if !ok {
		return wasiErrnoFault
	}
	newRel, relErr := resolveDirRelPath(dirEntry, string(newBytes))
	if relErr != wasiErrnoSuccess {
		return relErr
	}
	return sysErrnoToWASI(dirEntry.fs.Symlink(string(oldBytes), newRel))
}

func resolveWasiTimes(clk Clock, atim, mtim int64, fstFlags uint32) (int64, int64) {
	now := clk.Now().UnixNano()
	outA := experimentalsys.UTIME_OMIT
	outM := experimentalsys.UTIME_OMIT
	if fstFlags&1 != 0 {
		outA = atim
	} else if fstFlags&2 != 0 {
		outA = now
	}
	if fstFlags&4 != 0 {
		outM = mtim
	} else if fstFlags&8 != 0 {
		outM = now
	}
	return outA, outM
}

func sysErrnoToWASI(e experimentalsys.Errno) uint32 {
	switch e {
	case 0:
		return wasiErrnoSuccess
	case experimentalsys.EACCES:
		return wasiErrnoAcces
	case experimentalsys.EAGAIN:
		return wasiErrnoAgain
	case experimentalsys.EBADF:
		return wasiErrnoBadf
	case experimentalsys.EEXIST:
		return wasiErrnoExist
	case experimentalsys.EINVAL:
		return wasiErrnoInval
	case experimentalsys.EIO:
		return wasiErrnoIO
	case experimentalsys.EISDIR:
		return wasiErrnoIsdir
	case experimentalsys.ENOENT:
		return wasiErrnoNoent
	case experimentalsys.ENOSYS:
		return wasiErrnoNosys
	case experimentalsys.ENOTDIR:
		return wasiErrnoNotdir
	case experimentalsys.ENOTEMPTY:
		return wasiErrnoNotempty
	case experimentalsys.ENOTSUP:
		return wasiErrnoNotsup
	case experimentalsys.EPERM:
		return wasiErrnoPerm
	case experimentalsys.EROFS:
		return wasiErrnoRofs
	default:
		return wasiErrnoIO
	}
}

// hostDirSysFS adapts a local host directory (read-only image stdlib/packages
// or writable per-invocation scratch) to experimentalsys.FS for nativeWASIHost.
