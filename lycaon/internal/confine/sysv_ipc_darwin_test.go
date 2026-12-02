//go:build darwin

package confine_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"syscall"
	"testing"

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

func errnoInt(err error) int {
	var e syscall.Errno
	if errors.As(err, &e) {
		return int(e)
	}
	return 0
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
	if data, err := confinetest.SysVShmRead(shmID, len(sysvForeignSeed)); err != nil {
		res.ShmReadErrno = errnoInt(err)
	} else {
		res.ShmRead = string(data)
	}
	if err := confinetest.SysVShmWrite(shmID, []byte(sysvForeignWritten)); err != nil {
		res.ShmWriteErrno = errnoInt(err)
	} else {
		res.ShmWriteOK = true
	}
	if val, err := confinetest.SysVSemGetVal(semID); err != nil {
		res.SemBeforeErrno = errnoInt(err)
	} else {
		res.SemBefore = val
	}
	if err := confinetest.SysVSemAdd(semID, 1); err != nil {
		res.SemRaiseErrno = errnoInt(err)
	} else {
		res.SemRaiseOK = true
	}
	if val, err := confinetest.SysVSemGetVal(semID); err != nil {
		res.SemAfterErrno = errnoInt(err)
	} else {
		res.SemAfter = val
	}
	if err := confinetest.SysVSemRemove(semID); err != nil {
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

	shmID, err := confinetest.SysVShmCreate(4096)
	testutil.FailErr(t, "create host SysV segment", err)
	shmRemoved := false
	t.Cleanup(func() {
		if !shmRemoved {
			_ = confinetest.SysVShmRemove(shmID)
		}
	})
	testutil.FailErr(t, "seed host SysV segment", confinetest.SysVShmWrite(shmID, []byte(sysvForeignSeed)))

	semID, err := confinetest.SysVSemCreate()
	testutil.FailErr(t, "create host SysV semaphore", err)
	t.Cleanup(func() { _ = confinetest.SysVSemRemove(semID) })
	testutil.FailErr(t, "initialize host SysV semaphore", confinetest.SysVSemSetVal(semID, 0))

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

	outsideAfter, err := confinetest.SysVShmRead(shmID, len(sysvForeignWritten))
	testutil.FailErr(t, "read host SysV segment after confined write", err)
	testutil.FailErr(t, "remove host SysV segment", confinetest.SysVShmRemove(shmID))
	shmRemoved = true

	_, outsideSemErr := confinetest.SysVSemGetVal(semID)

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
