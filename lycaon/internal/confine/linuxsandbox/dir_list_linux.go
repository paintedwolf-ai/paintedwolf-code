//go:build linux

package linuxsandbox

import (
	"errors"
	"os"
	"slices"
	"strconv"
	"unsafe"

	"golang.org/x/sys/unix"
)

// maxGetdentsBuf bounds the directory listing buffer copied per call.
const maxGetdentsBuf = 256 << 10

func dirListSyscalls() []uint32 {
	if legacyGetdents != 0 {
		return []uint32{unix.SYS_GETDENTS64, legacyGetdents}
	}
	return []uint32{unix.SYS_GETDENTS64}
}

func isDirListCall(nr int32) bool {
	n := uint32(nr)
	return n == unix.SYS_GETDENTS64 || (legacyGetdents != 0 && n == legacyGetdents)
}

// performDirList pins the caller's directory descriptor, refuses listing any
// read-denied location (including one that appeared after launch), reports a
// closed folder that an empty listing would misrepresent, and runs
// the listing call itself on the pinned descriptor so no concurrent thread can
// swap the descriptor between check and read.
func (s *supervisor) performDirList(target *targetProcess, n seccompNotif) (int64, unix.Errno, bool) {
	fd := int(int32(n.Args[0]))
	dirfd, err := unix.PidfdGetfd(target.pidfd, fd, 0)
	if err != nil {
		return 0, errnoOf(err, unix.EBADF), errors.Is(err, unix.EBADF)
	}
	defer func() { _ = unix.Close(dirfd) }()
	where, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(dirfd))
	if err != nil {
		return 0, unix.EACCES, true
	}
	if isPlaceholderDir(dirfd, s.maskDevs) {
		if s.fs.closesFolder(where) {
			s.refusals.report(Refusal{Operation: refusalRead, Target: where, Process: target.comm()})
			return 0, unix.EACCES, true
		}
	} else if s.fs.hidesReadPath(where) {
		return 0, unix.EACCES, true
	}
	count := uint64(uint32(n.Args[2]))
	if count == 0 {
		res, errno := rawResult(unix.Syscall(uintptr(n.Nr), uintptr(dirfd), 0, 0))
		return res, errno, true
	}
	size := int(min(count, maxGetdentsBuf))
	buf := make([]byte, size)
	r1, _, errno := unix.Syscall(uintptr(n.Nr), uintptr(dirfd), uintptr(unsafe.Pointer(&buf[0])), uintptr(size))
	if errno != 0 {
		return 0, errno, true
	}
	got := int(r1)
	if got == 0 {
		return 0, 0, true
	}
	if !target.valid() {
		return 0, unix.EINTR, true
	}
	local := []unix.Iovec{{Base: &buf[0], Len: uint64(got)}}
	remote := []unix.RemoteIovec{{Base: uintptr(n.Args[1]), Len: got}}
	written, err := unix.ProcessVMWritev(target.pid, local, remote, 0)
	if err != nil {
		return 0, errnoOf(err, unix.EFAULT), true
	}
	if written != got {
		return 0, unix.EFAULT, true
	}
	return int64(got), 0, true
}

// isPlaceholderDir reports whether fd lies on one of the read-only tmpfs
// placeholders mounted over hidden directories that existed at launch.
func isPlaceholderDir(fd int, maskDevs []uint64) bool {
	if len(maskDevs) == 0 {
		return false
	}
	var st unix.Stat_t
	return unix.Fstat(fd, &st) == nil && slices.Contains(maskDevs, st.Dev)
}
