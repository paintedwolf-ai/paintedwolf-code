package stoptest

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	callStop    = unix.SIGTRAP | 0x80
	callEntered = 1
)

// callInfo is the kernel's struct ptrace_syscall_info for a call that is about to run.
type callInfo struct {
	op     uint8
	_      [3]uint8
	_      uint32
	_, _   uint64
	number uint64
	args   [6]uint64
}

// trace runs cmd and ends it before its change number step. It returns the name of that change, or
// how the process ended when it made fewer.
func trace(cmd *exec.Cmd, step int) (string, unix.WaitStatus, error) {
	// The kernel ties a traced process to the thread that started it.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	cmd.SysProcAttr = &syscall.SysProcAttr{Ptrace: true}
	if err := cmd.Start(); err != nil {
		return "", 0, err
	}
	root := cmd.Process.Pid
	defer func() { _ = cmd.Process.Release() }()
	var status, ended unix.WaitStatus
	if _, err := wait(root, &status); err != nil {
		return "", 0, err
	}
	const options = unix.PTRACE_O_TRACESYSGOOD | unix.PTRACE_O_EXITKILL | unix.PTRACE_O_TRACEEXEC |
		unix.PTRACE_O_TRACECLONE | unix.PTRACE_O_TRACEFORK | unix.PTRACE_O_TRACEVFORK
	if err := unix.PtraceSetOptions(root, options); err != nil {
		return "", 0, errors.Join(err, unix.Kill(root, unix.SIGKILL))
	}
	changes := changeCounter{}
	seen := map[int]bool{root: true}
	stoppedAt := ""
	goOn := func(pid int, signal unix.Signal) error {
		if stoppedAt != "" {
			_ = unix.Kill(pid, unix.SIGKILL)
		}
		if err := unix.PtraceSyscall(pid, int(signal)); err != nil && !errors.Is(err, unix.ESRCH) {
			return err
		}
		return nil
	}
	if err := goOn(root, 0); err != nil {
		return "", 0, err
	}
	for {
		pid, err := wait(-1, &status)
		if errors.Is(err, unix.ECHILD) {
			return stoppedAt, ended, nil
		}
		if err != nil {
			return "", 0, err
		}
		if !status.Stopped() {
			if pid == root {
				ended = status
			}
			delete(seen, pid)
			continue
		}
		var signal unix.Signal
		switch stop := status.StopSignal(); {
		case stop == callStop:
			name, err := changes.enter(pid)
			if err != nil {
				return "", 0, err
			}
			if name != "" && stoppedAt == "" && changes.count > step {
				stoppedAt = name
				for other := range seen {
					_ = unix.Kill(other, unix.SIGKILL)
				}
			}
		case stop == unix.SIGTRAP, !seen[pid]:
			// An event of the trace, or the first stop of a new thread or process.
		default:
			signal = stop
		}
		seen[pid] = true
		if err := goOn(pid, signal); err != nil {
			return "", 0, err
		}
	}
}

func wait(pid int, status *unix.WaitStatus) (int, error) {
	for {
		// Only this thread's children: other tests wait for their own.
		got, err := unix.Wait4(pid, status, unix.WALL|unix.WNOTHREAD, nil)
		if !errors.Is(err, unix.EINTR) {
			return got, err
		}
	}
}

// changeCounter counts the calls that change a file while the operation runs.
type changeCounter struct {
	running bool
	count   int
	// written is the file of the last write, and writes how often it was written in a row.
	written string
	writes  int
}

// enter names the change that a call at its entry is about to make.
func (c *changeCounter) enter(pid int) (string, error) {
	var info callInfo
	_, _, errno := unix.Syscall6(unix.SYS_PTRACE, unix.PTRACE_GET_SYSCALL_INFO, uintptr(pid),
		unsafe.Sizeof(info), uintptr(unsafe.Pointer(&info)), 0, 0)
	if errno == unix.ESRCH {
		return "", nil
	}
	if errno != 0 {
		return "", fmt.Errorf("read traced call: %w", errno)
	}
	if info.op != callEntered {
		return "", nil
	}
	if info.number == unix.SYS_CLOSE && info.args[0] == markBegin {
		c.running = true
	}
	if info.number == unix.SYS_CLOSE && info.args[0] == markEnd {
		c.running = false
	}
	if !c.running {
		return "", nil
	}
	if separatesWrites(info) {
		c.written = ""
		return "", nil
	}
	call, ok := changeCalls[info.number]
	if !ok || (call.changes != nil && !call.changes(pid, info)) {
		return "", nil
	}
	name := call.name
	if call.path >= 0 {
		name += " " + readString(pid, info.args[call.path])
	}
	if call.written < 0 {
		c.written = ""
		c.count++
		return name, nil
	}
	file := descriptorFile(pid, info.args[call.written])
	if file == "" {
		return "", nil
	}
	if file != c.written {
		c.written, c.writes = file, 0
	}
	c.writes++
	if c.writes > 2 {
		// The first two stand for the rest: nothing written, and a part of it.
		return "", nil
	}
	c.count++
	return name + " " + file, nil
}

// separatesWrites reports a flush or a change of a lock: one transaction can end there and another
// begin.
func separatesWrites(info callInfo) bool {
	switch info.number {
	case unix.SYS_FSYNC, unix.SYS_FDATASYNC, unix.SYS_FLOCK:
		return true
	case unix.SYS_FCNTL:
		return slices.Contains([]uint64{unix.F_SETLK, unix.F_SETLKW, unix.F_OFD_SETLK, unix.F_OFD_SETLKW}, info.args[1])
	}
	return false
}

// descriptorFile is the regular file behind a descriptor, or empty.
func descriptorFile(pid int, fd uint64) string {
	link := fmt.Sprintf("/proc/%d/fd/%d", pid, int32(fd))
	path, err := os.Readlink(link)
	if err != nil || strings.HasPrefix(path, "/memfd:") {
		return ""
	}
	if info, err := os.Stat(link); err != nil || !info.Mode().IsRegular() {
		return ""
	}
	return path
}

func readString(pid int, address uint64) string {
	raw := make([]byte, 256)
	n, _ := unix.PtracePeekData(pid, uintptr(address), raw)
	text, _, _ := strings.Cut(string(raw[:n]), "\x00")
	return text
}

type changeCall struct {
	name string
	// path is the argument that names the changed entry, written the one that holds the descriptor
	// of the written file; -1 for none.
	path, written int
	changes       func(pid int, info callInfo) bool
}

func entryCall(name string, path int) changeCall {
	return changeCall{name: name, path: path, written: -1}
}
func writeCall(name string, fd int) changeCall { return changeCall{name: name, path: -1, written: fd} }

func openCall(name string, path, flags int) changeCall {
	return changeCall{name: name, path: path, written: -1, changes: func(_ int, info callInfo) bool {
		return info.args[flags]&(unix.O_CREAT|unix.O_TRUNC) != 0
	}}
}

var changeCalls = map[uint64]changeCall{
	unix.SYS_OPEN:   openCall("open", 0, 1),
	unix.SYS_OPENAT: openCall("openat", 1, 2),
	unix.SYS_OPENAT2: {name: "openat2", path: 1, written: -1, changes: func(pid int, info callInfo) bool {
		var flags [8]byte
		_, _ = unix.PtracePeekData(pid, uintptr(info.args[2]), flags[:])
		return *(*uint64)(unsafe.Pointer(&flags))&(unix.O_CREAT|unix.O_TRUNC) != 0
	}},
	unix.SYS_IOCTL: {name: "ioctl clone", path: -1, written: -1, changes: func(_ int, info callInfo) bool {
		return info.args[1] == unix.FICLONE || info.args[1] == unix.FICLONERANGE
	}},
	unix.SYS_CREAT:           entryCall("creat", 0),
	unix.SYS_MKNOD:           entryCall("mknod", 0),
	unix.SYS_MKNODAT:         entryCall("mknodat", 1),
	unix.SYS_MKDIR:           entryCall("mkdir", 0),
	unix.SYS_MKDIRAT:         entryCall("mkdirat", 1),
	unix.SYS_RMDIR:           entryCall("rmdir", 0),
	unix.SYS_UNLINK:          entryCall("unlink", 0),
	unix.SYS_UNLINKAT:        entryCall("unlinkat", 1),
	unix.SYS_RENAME:          entryCall("rename", 1),
	unix.SYS_RENAMEAT:        entryCall("renameat", 3),
	unix.SYS_RENAMEAT2:       entryCall("renameat2", 3),
	unix.SYS_LINK:            entryCall("link", 1),
	unix.SYS_LINKAT:          entryCall("linkat", 3),
	unix.SYS_SYMLINK:         entryCall("symlink", 1),
	unix.SYS_SYMLINKAT:       entryCall("symlinkat", 2),
	unix.SYS_CHMOD:           entryCall("chmod", 0),
	unix.SYS_FCHMOD:          entryCall("fchmod", -1),
	unix.SYS_FCHMODAT:        entryCall("fchmodat", 1),
	unix.SYS_FCHMODAT2:       entryCall("fchmodat2", 1),
	unix.SYS_CHOWN:           entryCall("chown", 0),
	unix.SYS_LCHOWN:          entryCall("lchown", 0),
	unix.SYS_FCHOWN:          entryCall("fchown", -1),
	unix.SYS_FCHOWNAT:        entryCall("fchownat", 1),
	unix.SYS_SETXATTR:        entryCall("setxattr", 0),
	unix.SYS_LSETXATTR:       entryCall("lsetxattr", 0),
	unix.SYS_FSETXATTR:       entryCall("fsetxattr", -1),
	unix.SYS_REMOVEXATTR:     entryCall("removexattr", 0),
	unix.SYS_LREMOVEXATTR:    entryCall("lremovexattr", 0),
	unix.SYS_FREMOVEXATTR:    entryCall("fremovexattr", -1),
	unix.SYS_UTIMENSAT:       entryCall("utimensat", -1),
	unix.SYS_TRUNCATE:        entryCall("truncate", 0),
	unix.SYS_FTRUNCATE:       writeCall("ftruncate", 0),
	unix.SYS_FALLOCATE:       writeCall("fallocate", 0),
	unix.SYS_WRITE:           writeCall("write", 0),
	unix.SYS_PWRITE64:        writeCall("pwrite", 0),
	unix.SYS_WRITEV:          writeCall("writev", 0),
	unix.SYS_PWRITEV:         writeCall("pwritev", 0),
	unix.SYS_PWRITEV2:        writeCall("pwritev2", 0),
	unix.SYS_SENDFILE:        writeCall("sendfile", 0),
	unix.SYS_COPY_FILE_RANGE: writeCall("copy_file_range", 2),
	unix.SYS_SPLICE:          writeCall("splice", 2),
}
