//go:build linux

package confinetest

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestLinuxSysVHelpersRoundTripAndErrors(t *testing.T) {
	shmID, err := SysVShmCreate(4096)
	testutil.FailErr(t, "create SysV segment", err)
	shmRemoved := false
	t.Cleanup(func() {
		if !shmRemoved {
			_ = SysVShmRemove(shmID)
		}
	})

	testutil.FailErr(t, "write SysV segment", SysVShmWrite(shmID, []byte("hello")))
	got, err := SysVShmRead(shmID, 5)
	testutil.FailErr(t, "read SysV segment", err)
	if string(got) != "hello" {
		t.Fatalf("read = %q, want %q", string(got), "hello")
	}
	if err := SysVShmWrite(shmID, make([]byte, 8192)); err == nil {
		t.Fatal("oversized SysV write succeeded")
	}
	if _, err := SysVShmRead(shmID, 8192); err == nil {
		t.Fatal("oversized SysV read succeeded")
	}
	testutil.FailErr(t, "remove SysV segment", SysVShmRemove(shmID))
	shmRemoved = true

	if err := SysVShmWrite(-1, []byte("x")); err == nil {
		t.Fatal("SysV write on invalid id succeeded")
	}
	if _, err := SysVShmRead(-1, 1); err == nil {
		t.Fatal("SysV read on invalid id succeeded")
	}

	semID, err := SysVSemCreate()
	testutil.FailErr(t, "create SysV semaphore", err)
	semRemoved := false
	t.Cleanup(func() {
		if !semRemoved {
			_ = SysVSemRemove(semID)
		}
	})

	testutil.FailErr(t, "set SysV semaphore value", SysVSemSetVal(semID, 2))
	val, err := SysVSemGetVal(semID)
	testutil.FailErr(t, "get SysV semaphore value", err)
	if val != 2 {
		t.Fatalf("sem value = %d, want 2", val)
	}
	testutil.FailErr(t, "raise SysV semaphore value", SysVSemAdd(semID, 1))
	val, err = SysVSemGetVal(semID)
	testutil.FailErr(t, "get raised SysV semaphore value", err)
	if val != 3 {
		t.Fatalf("raised sem value = %d, want 3", val)
	}
	testutil.FailErr(t, "remove SysV semaphore", SysVSemRemove(semID))
	semRemoved = true

	if _, err := SysVSemGetVal(-1); err == nil {
		t.Fatal("SysV sem getval on invalid id succeeded")
	}
	if err := SysVSemSetVal(-1, 0); err == nil {
		t.Fatal("SysV sem setval on invalid id succeeded")
	}
	if err := SysVSemAdd(-1, 1); err == nil {
		t.Fatal("SysV sem add on invalid id succeeded")
	}
	if err := SysVSemRemove(-1); err == nil {
		t.Fatal("SysV sem remove on invalid id succeeded")
	}
}
