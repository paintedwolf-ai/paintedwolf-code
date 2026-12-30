//go:build linux

package fuselinux_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter/fuselinux"
)

func TestMountedOwnProcessOpenAndCreateEmitNoFlushAcrossExec(t *testing.T) {
	adp := fuselinux.New(fuselinux.Config{})
	tmp := t.TempDir()
	trunkDir, backingDir, runtimeDir := filepath.Join(tmp, "trunk"), filepath.Join(tmp, "backing"), filepath.Join(tmp, "runtime")
	for _, d := range []string{trunkDir, backingDir, runtimeDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	if err := os.WriteFile(filepath.Join(trunkDir, "existing.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatalf("seed existing.txt: %v", err)
	}

	const viewID = "view-own-process-noflush"
	prep, err := adp.Prepare(t.Context(), adapter.PrepareRequest{
		ViewID: viewID, BackingDir: backingDir, RuntimeDir: runtimeDir,
		Grants: []adapter.RootGrant{{RootID: "primary", Label: "primary", SourcePath: trunkDir, IsPrimary: true}},
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	t.Cleanup(func() { _, _ = adp.Release(t.Context(), viewID) })

	srv := adp.ServerForView(viewID)
	if srv == nil {
		t.Fatal("ServerForView returned nil")
	}
	before := srv.FlushCountForTest()

	// Open and create from a worker OS thread so both main-process and non-main-thread
	// opens are covered, then hold both descriptors open across a subprocess exec.
	openDone := make(chan struct{})
	var opened, created *os.File
	var openErr, createErr error
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer close(openDone)
		opened, openErr = os.Open(filepath.Join(prep.PrimaryWorkPath, "existing.txt"))
		if openErr != nil {
			return
		}
		created, createErr = os.OpenFile(filepath.Join(prep.PrimaryWorkPath, "created.txt"), os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	}()
	<-openDone
	if openErr != nil {
		t.Fatalf("open existing.txt: %v", openErr)
	}
	defer func() { _ = opened.Close() }()
	if createErr != nil {
		t.Fatalf("create created.txt: %v", createErr)
	}
	defer func() { _ = created.Close() }()

	if _, err := created.WriteString("written"); err != nil {
		t.Fatalf("write created.txt: %v", err)
	}

	cmd := exec.CommandContext(t.Context(), "/bin/true")
	if err := cmd.Run(); err != nil {
		t.Fatalf("run /bin/true while holding mounted files open: %v", err)
	}

	if err := opened.Close(); err != nil {
		t.Fatalf("close existing.txt: %v", err)
	}
	if err := created.Close(); err != nil {
		t.Fatalf("close created.txt: %v", err)
	}

	if got := srv.FlushCountForTest(); got != before {
		t.Fatalf("FUSE_FLUSH count grew from %d to %d during own-process open/create/exec/close; want no flushes from the engine process", before, got)
	}
}

func TestMountedExternalProcessPOSIXLockReleasedOnCloseFlush(t *testing.T) {
	adp := fuselinux.New(fuselinux.Config{})
	tmp := t.TempDir()
	trunkDir, backingDir, runtimeDir := filepath.Join(tmp, "trunk"), filepath.Join(tmp, "backing"), filepath.Join(tmp, "runtime")
	for _, d := range []string{trunkDir, backingDir, runtimeDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", d, err)
		}
	}
	if err := os.WriteFile(filepath.Join(trunkDir, "locked.bin"), make([]byte, 256), 0o644); err != nil {
		t.Fatalf("seed locked.bin: %v", err)
	}

	const viewID = "view-external-process-flush-lock"
	prep, err := adp.Prepare(t.Context(), adapter.PrepareRequest{
		ViewID: viewID, BackingDir: backingDir, RuntimeDir: runtimeDir,
		Grants: []adapter.RootGrant{{RootID: "primary", Label: "primary", SourcePath: trunkDir, IsPrimary: true}},
	})
	if err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	t.Cleanup(func() { _, _ = adp.Release(t.Context(), viewID) })

	srv := adp.ServerForView(viewID)
	if srv == nil {
		t.Fatal("ServerForView returned nil")
	}

	procA := startLockWorkerProc(t, "procA")
	procB := startLockWorkerProc(t, "procB")
	lockFile := filepath.Join(prep.PrimaryWorkPath, "locked.bin")

	before := srv.FlushCountForTest()
	procA.exec("OPEN fd1 "+lockFile, "OK ")
	procB.exec("OPEN fd1 "+lockFile, "OK ")

	procA.exec("SETLK fd1 WRLCK 0 64", "OK")
	procB.exec("SETLK fd1 WRLCK 0 64", "CONFLICT")

	procA.exec("CLOSE fd1", "OK")
	if got := srv.FlushCountForTest(); got <= before {
		t.Fatalf("FUSE_FLUSH count stayed at %d after external process close; want external closes to flush", got)
	}

	procB.exec("GETLK fd1 WRLCK 0 64", "UNLCK")
	procB.exec("SETLK fd1 WRLCK 0 64", "OK")
	procB.exec("SETLK fd1 UNLCK 0 64", "OK")
	procB.exec("CLOSE fd1", "OK")
}
