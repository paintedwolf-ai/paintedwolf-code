//go:build darwin

package confinetest

/*
#include <errno.h>
#include <stddef.h>
#include <string.h>
#include <sys/ipc.h>
#include <sys/sem.h>
#include <sys/shm.h>

static int pw_shm_create(size_t size, int *out_errno) {
	int id = shmget(IPC_PRIVATE, size, IPC_CREAT | 0600);
	*out_errno = (id < 0) ? errno : 0;
	return id;
}

static int pw_shm_write(int id, const void *buf, size_t n, int *out_errno) {
	void *p = shmat(id, NULL, 0);
	if (p == (void *)-1) {
		*out_errno = errno;
		return -1;
	}
	memcpy(p, buf, n);
	if (shmdt(p) < 0) {
		*out_errno = errno;
		return -1;
	}
	*out_errno = 0;
	return 0;
}

static int pw_shm_read(int id, void *buf, size_t n, int *out_errno) {
	void *p = shmat(id, NULL, SHM_RDONLY);
	if (p == (void *)-1) {
		*out_errno = errno;
		return -1;
	}
	memcpy(buf, p, n);
	if (shmdt(p) < 0) {
		*out_errno = errno;
		return -1;
	}
	*out_errno = 0;
	return 0;
}

static int pw_shm_remove(int id, int *out_errno) {
	int rc = shmctl(id, IPC_RMID, NULL);
	*out_errno = (rc < 0) ? errno : 0;
	return rc;
}

static int pw_sem_create(int *out_errno) {
	int id = semget(IPC_PRIVATE, 1, IPC_CREAT | 0600);
	*out_errno = (id < 0) ? errno : 0;
	return id;
}

static int pw_sem_getval(int id, int *out_errno) {
	int v = semctl(id, 0, GETVAL);
	*out_errno = (v < 0) ? errno : 0;
	return v;
}

static int pw_sem_setval(int id, int val, int *out_errno) {
	union semun arg;
	arg.val = val;
	int rc = semctl(id, 0, SETVAL, arg);
	*out_errno = (rc < 0) ? errno : 0;
	return rc;
}

static int pw_sem_add(int id, short delta, int *out_errno) {
	struct sembuf op;
	op.sem_num = 0;
	op.sem_op = delta;
	op.sem_flg = 0;
	int rc = semop(id, &op, 1);
	*out_errno = (rc < 0) ? errno : 0;
	return rc;
}

static int pw_sem_remove(int id, int *out_errno) {
	int rc = semctl(id, 0, IPC_RMID);
	*out_errno = (rc < 0) ? errno : 0;
	return rc;
}
*/
import "C"

import (
	"syscall"
	"unsafe"
)

func sysvErrno(code C.int) error {
	if code == 0 {
		return nil
	}
	return syscall.Errno(code)
}

// SysVShmCreate creates a private mode-0600 SysV shared-memory segment.
func SysVShmCreate(size int) (int, error) {
	var code C.int
	id := C.pw_shm_create(C.size_t(size), &code)
	if id < 0 {
		return -1, sysvErrno(code)
	}
	return int(id), nil
}

// SysVShmWrite attaches a SysV shared-memory segment read-write, writes data, and detaches.
func SysVShmWrite(id int, data []byte) error {
	if len(data) == 0 {
		return nil
	}
	var code C.int
	if C.pw_shm_write(C.int(id), unsafe.Pointer(&data[0]), C.size_t(len(data)), &code) < 0 {
		return sysvErrno(code)
	}
	return nil
}

// SysVShmRead attaches a SysV shared-memory segment read-only, reads n bytes, and detaches.
func SysVShmRead(id, n int) ([]byte, error) {
	if n == 0 {
		return nil, nil
	}
	out := make([]byte, n)
	var code C.int
	if C.pw_shm_read(C.int(id), unsafe.Pointer(&out[0]), C.size_t(n), &code) < 0 {
		return nil, sysvErrno(code)
	}
	return out, nil
}

// SysVShmRemove removes a SysV shared-memory segment via IPC_RMID.
func SysVShmRemove(id int) error {
	var code C.int
	if C.pw_shm_remove(C.int(id), &code) < 0 {
		return sysvErrno(code)
	}
	return nil
}

// SysVSemCreate creates a private mode-0600 single-semaphore SysV set.
func SysVSemCreate() (int, error) {
	var code C.int
	id := C.pw_sem_create(&code)
	if id < 0 {
		return -1, sysvErrno(code)
	}
	return int(id), nil
}

// SysVSemGetVal reads semaphore 0's value via GETVAL.
func SysVSemGetVal(id int) (int, error) {
	var code C.int
	val := C.pw_sem_getval(C.int(id), &code)
	if val < 0 {
		return -1, sysvErrno(code)
	}
	return int(val), nil
}

// SysVSemSetVal sets semaphore 0's value via SETVAL.
func SysVSemSetVal(id, val int) error {
	var code C.int
	if C.pw_sem_setval(C.int(id), C.int(val), &code) < 0 {
		return sysvErrno(code)
	}
	return nil
}

// SysVSemAdd applies a signed delta to semaphore 0 via semop.
func SysVSemAdd(id int, delta int16) error {
	var code C.int
	if C.pw_sem_add(C.int(id), C.short(delta), &code) < 0 {
		return sysvErrno(code)
	}
	return nil
}

// SysVSemRemove removes a SysV semaphore set via IPC_RMID.
func SysVSemRemove(id int) error {
	var code C.int
	if C.pw_sem_remove(C.int(id), &code) < 0 {
		return sysvErrno(code)
	}
	return nil
}
