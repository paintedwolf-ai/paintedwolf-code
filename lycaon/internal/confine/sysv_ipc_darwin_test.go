//go:build darwin

package confine_test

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
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"syscall"
	"testing"
	"unsafe"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/confinetest"
	"github.com/lycaon/lycaon/internal/testutil"
)

const (
	sysvForeignSeed    = "host-seed"
	sysvForeignWritten = "confined!"
)

type sysvForeignResult struct {
	ShmRead        string `json:"shm_read"`
	ShmReadErrno   int    `json:"shm_read_errno"`
	ShmWriteOK     bool   `json:"shm_write_ok"`
	ShmWriteErrno  int    `json:"shm_write_errno"`
	SemBefore      int    `json:"sem_before"`
	SemBeforeErrno int    `json:"sem_before_errno"`
	SemRaiseOK     bool   `json:"sem_raise_ok"`
	SemRaiseErrno  int    `json:"sem_raise_errno"`
	SemAfter       int    `json:"sem_after"`
	SemAfterErrno  int    `json:"sem_after_errno"`
	SemRemoveOK    bool   `json:"sem_remove_ok"`
	SemRemoveErrno int    `json:"sem_remove_errno"`
}

func sysvErrno(code C.int) error {
	if code == 0 {
		return nil
	}
	return syscall.Errno(code)
}

func errnoInt(err error) int {
	var e syscall.Errno
	if errors.As(err, &e) {
		return int(e)
	}
	return 0
}

func sysvShmCreate(size int) (int, error) {
	var code C.int
	id := C.pw_shm_create(C.size_t(size), &code)
	if id < 0 {
		return -1, sysvErrno(code)
	}
	return int(id), nil
}

func sysvShmWrite(id int, data []byte) error {
	if len(data) == 0 {
		return nil
	}
	var code C.int
	if C.pw_shm_write(C.int(id), unsafe.Pointer(&data[0]), C.size_t(len(data)), &code) < 0 {
		return sysvErrno(code)
	}
	return nil
}

func sysvShmRead(id, n int) ([]byte, error) {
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

func sysvShmRemove(id int) error {
	var code C.int
	if C.pw_shm_remove(C.int(id), &code) < 0 {
		return sysvErrno(code)
	}
	return nil
}

func sysvSemCreate() (int, error) {
	var code C.int
	id := C.pw_sem_create(&code)
	if id < 0 {
		return -1, sysvErrno(code)
	}
	return int(id), nil
}

func sysvSemGetVal(id int) (int, error) {
	var code C.int
	val := C.pw_sem_getval(C.int(id), &code)
	if val < 0 {
		return -1, sysvErrno(code)
	}
	return int(val), nil
}

func sysvSemSetVal(id, val int) error {
	var code C.int
	if C.pw_sem_setval(C.int(id), C.int(val), &code) < 0 {
		return sysvErrno(code)
	}
	return nil
}

func sysvSemAdd(id int, delta int16) error {
	var code C.int
	if C.pw_sem_add(C.int(id), C.short(delta), &code) < 0 {
		return sysvErrno(code)
	}
	return nil
}

func sysvSemRemove(id int) error {
	var code C.int
	if C.pw_sem_remove(C.int(id), &code) < 0 {
		return sysvErrno(code)
	}
	return nil
}

func runPlatformSysVForeignProbe() error {
	shmID, err := strconv.Atoi(os.Getenv(sysvShmIDEnv))
	if err != nil {
		return fmt.Errorf("parse %s: %w", sysvShmIDEnv, err)
	}
	semID, err := strconv.Atoi(os.Getenv(sysvSemIDEnv))
	if err != nil {
		return fmt.Errorf("parse %s: %w", sysvSemIDEnv, err)
	}

	var res sysvForeignResult
	if data, err := sysvShmRead(shmID, len(sysvForeignSeed)); err != nil {
		res.ShmReadErrno = errnoInt(err)
	} else {
		res.ShmRead = string(data)
	}
	if err := sysvShmWrite(shmID, []byte(sysvForeignWritten)); err != nil {
		res.ShmWriteErrno = errnoInt(err)
	} else {
		res.ShmWriteOK = true
	}
	if val, err := sysvSemGetVal(semID); err != nil {
		res.SemBeforeErrno = errnoInt(err)
	} else {
		res.SemBefore = val
	}
	if err := sysvSemAdd(semID, 1); err != nil {
		res.SemRaiseErrno = errnoInt(err)
	} else {
		res.SemRaiseOK = true
	}
	if val, err := sysvSemGetVal(semID); err != nil {
		res.SemAfterErrno = errnoInt(err)
	} else {
		res.SemAfter = val
	}
	if err := sysvSemRemove(semID); err != nil {
		res.SemRemoveErrno = errnoInt(err)
	} else {
		res.SemRemoveOK = true
	}
	return json.NewEncoder(os.Stdout).Encode(res)
}

// TestDarwinConfinedSysVIPCReachesSameUserObjects pins the documented macOS
// SysV IPC cost so docs/security.md cannot drift from the applied profile.
func TestDarwinConfinedSysVIPCReachesSameUserObjects(t *testing.T) {
	helper := requireLiveBoundary(t)
	testBin, err := os.Executable()
	testutil.FailErr(t, "locate test executable", err)

	shmID, err := sysvShmCreate(4096)
	testutil.FailErr(t, "create host SysV segment", err)
	shmRemoved := false
	t.Cleanup(func() {
		if !shmRemoved {
			_ = sysvShmRemove(shmID)
		}
	})
	testutil.FailErr(t, "seed host SysV segment", sysvShmWrite(shmID, []byte(sysvForeignSeed)))

	semID, err := sysvSemCreate()
	testutil.FailErr(t, "create host SysV semaphore", err)
	t.Cleanup(func() { _ = sysvSemRemove(semID) })
	testutil.FailErr(t, "initialize host SysV semaphore", sysvSemSetVal(semID, 0))

	c := confine.Confinement{
		Roots:   liveBoundaryRoots(t.TempDir()),
		Network: confine.NetworkDeny,
	}
	cmd, cleanup, err := confinetest.Command(t.Context(), helper, testBin, []string{sysvTestFlag}, c)
	testutil.FailErr(t, "build confined command", err)
	cmd.Env = append(os.Environ(),
		sysvProbeEnv+"=foreign",
		sysvShmIDEnv+"="+strconv.Itoa(shmID),
		sysvSemIDEnv+"="+strconv.Itoa(semID),
	)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, runErr := cmd.Output()
	cleanup()
	if runErr != nil {
		t.Fatalf("confined foreign SysV probe failed: %v\nstdout: %s\nstderr: %s", runErr, stdout, stderr.String())
	}

	var got sysvForeignResult
	testutil.FailErr(t, "decode foreign SysV result", json.Unmarshal(stdout, &got))

	outsideAfter, err := sysvShmRead(shmID, len(sysvForeignWritten))
	testutil.FailErr(t, "read host SysV segment after confined write", err)
	testutil.FailErr(t, "remove host SysV segment", sysvShmRemove(shmID))
	shmRemoved = true

	_, outsideSemErr := sysvSemGetVal(semID)

	if got.ShmReadErrno != 0 || got.ShmRead != sysvForeignSeed {
		t.Fatalf("foreign shm read = (%q, errno=%d), want (%q, 0)", got.ShmRead, got.ShmReadErrno, sysvForeignSeed)
	}
	if got.ShmWriteErrno != 0 || !got.ShmWriteOK {
		t.Fatalf("foreign shm write = (ok=%v, errno=%d), want (true, 0)", got.ShmWriteOK, got.ShmWriteErrno)
	}
	if string(outsideAfter) != sysvForeignWritten {
		t.Fatalf("host segment after confined write = %q, want %q", string(outsideAfter), sysvForeignWritten)
	}
	if got.SemBeforeErrno != 0 || got.SemBefore != 0 {
		t.Fatalf("foreign sem before = (%d, errno=%d), want (0, 0)", got.SemBefore, got.SemBeforeErrno)
	}
	if got.SemRaiseErrno != 0 || !got.SemRaiseOK {
		t.Fatalf("foreign sem raise = (ok=%v, errno=%d), want (true, 0)", got.SemRaiseOK, got.SemRaiseErrno)
	}
	if got.SemAfterErrno != 0 || got.SemAfter != 1 {
		t.Fatalf("foreign sem after = (%d, errno=%d), want (1, 0)", got.SemAfter, got.SemAfterErrno)
	}
	if got.SemRemoveErrno != 0 || !got.SemRemoveOK {
		t.Fatalf("foreign sem remove = (ok=%v, errno=%d), want (true, 0)", got.SemRemoveOK, got.SemRemoveErrno)
	}
	if !errors.Is(outsideSemErr, syscall.EINVAL) && !errors.Is(outsideSemErr, syscall.EIDRM) {
		t.Fatalf("host sem getval after confined removal = %v, want EINVAL or EIDRM", outsideSemErr)
	}
}
