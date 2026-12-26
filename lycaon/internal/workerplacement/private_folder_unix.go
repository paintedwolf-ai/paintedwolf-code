//go:build darwin || linux

package workerplacement

import (
	"io"
	"os"
	"syscall"

	"golang.org/x/sys/unix"
)

func privateOwner(info os.FileInfo, uid int) bool {
	stat, ok := info.Sys().(*syscall.Stat_t)
	return ok && int(stat.Uid) == uid && info.Mode().Perm()&0o077 == 0
}

func readPrivateFile(folder *os.Root, name string) ([]byte, error) {
	dir, err := folder.Open(".")
	if err != nil {
		return nil, err
	}
	defer func() { _ = dir.Close() }()
	file, err := unix.Openat(int(dir.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	handle := os.NewFile(uintptr(file), name)
	defer func() { _ = handle.Close() }()
	return io.ReadAll(handle)
}
