//go:build linux

package confine_test

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/unix"
)

type linuxSysVSembuf struct {
	Num uint16
	Op  int16
	Flg int16
}

func sysvShmCreate(size int) (int, error) {
	return unix.SysvShmGet(unix.IPC_PRIVATE, size, unix.IPC_CREAT|0o600)
}

func sysvShmWrite(id int, data []byte) error {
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

func sysvShmRead(id, n int) ([]byte, error) {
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

func sysvShmRemove(id int) error {
	_, err := unix.SysvShmCtl(id, unix.IPC_RMID, nil)
	return err
}

func sysvSemCreate() (int, error) {
	id, err := ipcCall(unix.SYS_SEMGET, unix.IPC_PRIVATE, 1, unix.IPC_CREAT|0o600, 0)
	if err != nil {
		return -1, err
	}
	return int(id), nil
}

func sysvSemGetVal(id int) (int, error) {
	val, err := ipcCall(unix.SYS_SEMCTL, uintptr(id), 0, semGetValue, 0)
	if err != nil {
		return -1, err
	}
	return int(val), nil
}

func sysvSemAdd(id int, delta int16) error {
	op := linuxSysVSembuf{Num: 0, Op: delta, Flg: 0}
	_, _, errno := unix.Syscall(unix.SYS_SEMOP, uintptr(id), uintptr(unsafe.Pointer(&op)), 1)
	if errno != 0 {
		return errno
	}
	return nil
}

func sysvSemRemove(id int) error {
	_, err := ipcCall(unix.SYS_SEMCTL, uintptr(id), 0, unix.IPC_RMID, 0)
	return err
}

func runPlatformSysVForeignProbe() error {
	return errSysVForeignUnsupported
}
