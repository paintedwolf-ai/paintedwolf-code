//go:build linux

package confinetest

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/unix"
)

const (
	linuxSemGetVal = 12
	linuxSemSetVal = 16
)

type linuxSembuf struct {
	Num uint16
	Op  int16
	Flg int16
}

func sysvCall(call, id, arg, flags, data uintptr) (uintptr, error) {
	r, _, errno := unix.Syscall6(call, id, arg, flags, data, 0, 0)
	if errno != 0 {
		return r, errno
	}
	return r, nil
}

// SysVShmCreate creates a private mode-0600 SysV shared-memory segment.
func SysVShmCreate(size int) (int, error) {
	return unix.SysvShmGet(unix.IPC_PRIVATE, size, unix.IPC_CREAT|0o600)
}

// SysVShmWrite attaches a SysV shared-memory segment read-write, writes data, and detaches.
func SysVShmWrite(id int, data []byte) error {
	mem, err := unix.SysvShmAttach(id, 0, 0)
	if err != nil {
		return err
	}
	if len(data) > len(mem) {
		_ = unix.SysvShmDetach(mem)
		return fmt.Errorf("write length %d exceeds segment %d", len(data), len(mem))
	}
	copy(mem, data)
	return unix.SysvShmDetach(mem)
}

// SysVShmRead attaches a SysV shared-memory segment read-only, reads n bytes, and detaches.
func SysVShmRead(id, n int) ([]byte, error) {
	mem, err := unix.SysvShmAttach(id, 0, unix.SHM_RDONLY)
	if err != nil {
		return nil, err
	}
	if n > len(mem) {
		_ = unix.SysvShmDetach(mem)
		return nil, fmt.Errorf("read length %d exceeds segment %d", n, len(mem))
	}
	out := append([]byte(nil), mem[:n]...)
	if err := unix.SysvShmDetach(mem); err != nil {
		return nil, err
	}
	return out, nil
}

// SysVShmRemove removes a SysV shared-memory segment via IPC_RMID.
func SysVShmRemove(id int) error {
	_, err := unix.SysvShmCtl(id, unix.IPC_RMID, nil)
	return err
}

// SysVSemCreate creates a private mode-0600 single-semaphore SysV set.
func SysVSemCreate() (int, error) {
	id, err := sysvCall(unix.SYS_SEMGET, unix.IPC_PRIVATE, 1, unix.IPC_CREAT|0o600, 0)
	if err != nil {
		return -1, err
	}
	return int(id), nil
}

// SysVSemGetVal reads semaphore 0's value via GETVAL.
func SysVSemGetVal(id int) (int, error) {
	val, err := sysvCall(unix.SYS_SEMCTL, uintptr(id), 0, linuxSemGetVal, 0)
	if err != nil {
		return -1, err
	}
	return int(val), nil
}

// SysVSemSetVal sets semaphore 0's value via SETVAL.
func SysVSemSetVal(id, val int) error {
	_, err := sysvCall(unix.SYS_SEMCTL, uintptr(id), 0, linuxSemSetVal, uintptr(val))
	return err
}

// SysVSemAdd applies a signed delta to semaphore 0 via semop.
func SysVSemAdd(id int, delta int16) error {
	op := linuxSembuf{Num: 0, Op: delta, Flg: 0}
	_, _, errno := unix.Syscall(unix.SYS_SEMOP, uintptr(id), uintptr(unsafe.Pointer(&op)), 1)
	if errno != 0 {
		return errno
	}
	return nil
}

// SysVSemRemove removes a SysV semaphore set via IPC_RMID.
func SysVSemRemove(id int) error {
	_, err := sysvCall(unix.SYS_SEMCTL, uintptr(id), 0, unix.IPC_RMID, 0)
	return err
}
