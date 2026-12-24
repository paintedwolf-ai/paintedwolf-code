//go:build linux

package linuxsandbox

import (
	"os"
	"strconv"

	"golang.org/x/sys/unix"
)

// devNodes are the host device nodes a confined process may use.
var devNodes = []string{"null", "zero", "full", "random", "urandom", "tty"}

// mountDev replaces /dev with a curated set: the standard character devices,
// pseudo-terminals, a fresh shared-memory tmpfs, and the descriptor links. Raw
// disks and other devices are absent rather than denied.
//
// A command gets its own devpts instance, which holds the terminals it
// allocates and no others. A terminal it is started on belongs to the host's
// instance; it alone is added, as /dev/console, so programs can find its name.
func mountDev() error {
	clones := map[string]int{}
	defer func() {
		for _, fd := range clones {
			_ = unix.Close(fd)
		}
	}()
	sources := map[string]string{}
	for _, name := range devNodes {
		sources[name] = "/dev/" + name
	}
	if terminal := hostTerminalOnStandardStreams(); terminal != "" {
		sources["console"] = terminal
	}
	for name, source := range sources {
		fd, err := unix.OpenTree(unix.AT_FDCWD, source, unix.OPEN_TREE_CLONE|unix.O_CLOEXEC)
		if err != nil {
			return mountFailure(source, err)
		}
		clones[name] = fd
	}
	pts, err := newDevpts()
	if err != nil {
		return mountFailure("/dev/pts", err)
	}
	clones["pts"] = pts
	dev, err := newTmpfs("0755", maskTmpfsSize)
	if err != nil {
		return mountFailure("/dev", err)
	}
	defer func() { _ = unix.Close(dev) }()
	if err := unix.MoveMount(dev, "", unix.AT_FDCWD, "/dev", unix.MOVE_MOUNT_F_EMPTY_PATH); err != nil {
		return mountFailure("/dev", err)
	}
	for name, fd := range clones {
		target := "/dev/" + name
		if name == "pts" {
			if err := os.Mkdir(target, 0o755); err != nil {
				return mountFailure(target, err)
			}
		} else {
			if err := createPlaceholder(target, 0o666); err != nil {
				return mountFailure(target, err)
			}
		}
		if err := unix.MoveMount(fd, "", unix.AT_FDCWD, target, unix.MOVE_MOUNT_F_EMPTY_PATH); err != nil {
			return mountFailure(target, err)
		}
	}
	for link, target := range map[string]string{"ptmx": "pts/ptmx", "fd": "/proc/self/fd", "stdin": "/proc/self/fd/0", "stdout": "/proc/self/fd/1", "stderr": "/proc/self/fd/2"} {
		if err := os.Symlink(target, "/dev/"+link); err != nil {
			return mountFailure("/dev/"+link, err)
		}
	}
	if err := os.Mkdir("/dev/shm", 0o1777); err != nil {
		return mountFailure("/dev/shm", err)
	}
	shm, err := newTmpfs("1777", sharedMemorySize)
	if err != nil {
		return mountFailure("/dev/shm", err)
	}
	defer func() { _ = unix.Close(shm) }()
	if err := unix.MoveMount(shm, "", unix.AT_FDCWD, "/dev/shm", unix.MOVE_MOUNT_F_EMPTY_PATH); err != nil {
		return mountFailure("/dev/shm", err)
	}
	if err := setReadOnlyAt("/dev"); err != nil {
		return mountFailure("/dev", err)
	}
	return nil
}

// unixPtySlaveMajors are the device majors of pseudo-terminal slaves.
const (
	unixPtySlaveMajorFirst = 136
	unixPtySlaveMajorLast  = 143
)

// hostTerminalOnStandardStreams returns the path of a pseudo-terminal slave on
// a standard stream, which can only have come from outside this mount
// namespace, or "" without one.
func hostTerminalOnStandardStreams() string {
	for fd := range 3 {
		var stream, named unix.Stat_t
		if unix.Fstat(fd, &stream) != nil || stream.Mode&unix.S_IFMT != unix.S_IFCHR {
			continue
		}
		major, minor := unix.Major(uint64(stream.Rdev)), unix.Minor(uint64(stream.Rdev))
		if major < unixPtySlaveMajorFirst || major > unixPtySlaveMajorLast {
			continue
		}
		path := "/dev/pts/" + strconv.FormatUint(uint64(major-unixPtySlaveMajorFirst)<<8|uint64(minor), 10)
		if unix.Stat(path, &named) == nil && named.Dev == stream.Dev && named.Ino == stream.Ino {
			return path
		}
	}
	return ""
}

// newDevpts creates a devpts instance only this sandbox can reach.
func newDevpts() (int, error) {
	fs, err := unix.Fsopen("devpts", unix.FSOPEN_CLOEXEC)
	if err != nil {
		return -1, err
	}
	defer func() { _ = unix.Close(fs) }()
	for key, value := range map[string]string{"ptmxmode": "0666", "mode": "0600"} {
		if err := unix.FsconfigSetString(fs, key, value); err != nil {
			return -1, err
		}
	}
	if err := unix.FsconfigCreate(fs); err != nil {
		return -1, err
	}
	return unix.Fsmount(fs, unix.FSMOUNT_CLOEXEC, unix.MOUNT_ATTR_NOSUID|unix.MOUNT_ATTR_NOEXEC)
}
