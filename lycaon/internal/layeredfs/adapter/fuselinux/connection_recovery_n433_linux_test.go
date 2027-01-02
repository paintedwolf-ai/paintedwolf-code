//go:build linux

package fuselinux

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSettleRecordedConnectionAbsentMountRefusesWhileOtherServerAlive(t *testing.T) {
	other := exec.Command("/bin/sleep", "60")
	testutil.FailErr(t, "start other process", other.Start())
	t.Cleanup(func() {
		_ = other.Process.Kill()
		_ = other.Wait()
	})
	server, err := adapter.CurrentProcessIdentity(other.Process.Pid)
	testutil.FailErr(t, "other process identity", err)

	adp := New(Config{HostOS: "linux"})
	rec := adapter.RecordedConnection{
		AdapterID: adapter.AdapterFUSELinux,
		ViewID:    "view-absent-other-alive",
		RootID:    "root-1",
		MountPath: filepath.Join(t.TempDir(), "not-mounted"),
		FSName:    "lycaon-fuse-test",
		OwnerUID:  uint32(os.Getuid()),
		Server:    server,
	}
	got, err := adp.SettleRecordedConnection(t.Context(), rec)
	testutil.FailErr(t, "settle recorded connection", err)
	if got.Disposition != adapter.ConnectionServerAlive {
		t.Fatalf("disposition = %q (settled=%t), want %q", got.Disposition, got.Settled(), adapter.ConnectionServerAlive)
	}
	if got.Settled() {
		t.Fatal("absent mount with another live server must not count as settled")
	}
}

func TestSettleRecordedConnectionOwnProcessMountGoneAndReleasedRecord(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()
	trunk := filepath.Join(tmp, "trunk")
	testutil.FailErr(t, "mkdir trunk", os.MkdirAll(trunk, 0o755))
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(trunk, "f.txt"), []byte("x\n"), 0o644))

	adp := New(Config{})
	if _, err := adp.Probe(ctx, adapter.ProbeConfig{}); err != nil {
		t.Skipf("FUSE unavailable on this host: %v", err)
	}

	// Case 1: Mount goes away underneath the running app (external fusermount3 -u).
	runtimeDir := filepath.Join(tmp, "runtime")
	prep, err := adp.Prepare(ctx, adapter.PrepareRequest{
		ViewID:     "view-unmounted-underneath",
		BackingDir: filepath.Join(tmp, "backing-1"),
		RuntimeDir: runtimeDir,
		Grants:     []adapter.RootGrant{{RootID: "primary", Label: "primary", SourcePath: trunk, IsPrimary: true}},
	})
	testutil.FailErr(t, "prepare view 1", err)
	t.Cleanup(func() { _, _ = adp.Release(t.Context(), "view-unmounted-underneath") })

	recorded1, err := adapter.LoadRecordedConnections(filepath.Join(runtimeDir, "view-unmounted-underneath"))
	testutil.FailErr(t, "load recorded connections 1", err)
	if len(recorded1) != 1 || recorded1[0].Server.PID != os.Getpid() {
		t.Fatalf("expected one connection owned by current PID %d, got %+v", os.Getpid(), recorded1)
	}
	// While mounted and served by this adapter, settlement must report server_alive.
	whileLive, err := adp.SettleRecordedConnection(ctx, recorded1[0])
	testutil.FailErr(t, "settle while live", err)
	if whileLive.Disposition != adapter.ConnectionServerAlive {
		t.Fatalf("while live: disposition = %q, want %q", whileLive.Disposition, adapter.ConnectionServerAlive)
	}

	// Unmount underneath the running app.
	if out, uErr := exec.Command(DefaultFusermountBin, "-u", prep.PrimaryWorkPath).CombinedOutput(); uErr != nil {
		t.Fatalf("external fusermount3 -u failed: %v: %s", uErr, out)
	}
	afterGone, err := adp.SettleRecordedConnection(ctx, recorded1[0])
	testutil.FailErr(t, "settle after mount went away underneath app", err)
	if afterGone.Disposition != adapter.ConnectionAbsent || !afterGone.Settled() {
		t.Fatalf("after mount went away underneath running app: disposition = %q (settled=%t), want %q",
			afterGone.Disposition, afterGone.Settled(), adapter.ConnectionAbsent)
	}

	// Case 2: Release completed, but its connection record was left behind.
	prep2, err := adp.Prepare(ctx, adapter.PrepareRequest{
		ViewID:     "view-released-leftover",
		BackingDir: filepath.Join(tmp, "backing-2"),
		RuntimeDir: runtimeDir,
		Grants:     []adapter.RootGrant{{RootID: "primary", Label: "primary", SourcePath: trunk, IsPrimary: true}},
	})
	testutil.FailErr(t, "prepare view 2", err)
	_ = prep2
	recorded2, err := adapter.LoadRecordedConnections(filepath.Join(runtimeDir, "view-released-leftover"))
	testutil.FailErr(t, "load recorded connections 2", err)
	if len(recorded2) != 1 {
		t.Fatalf("expected one connection for view 2, got %+v", recorded2)
	}
	rcpt, err := adp.Release(ctx, "view-released-leftover")
	testutil.FailErr(t, "release view 2", err)
	if !rcpt.Settled {
		t.Fatalf("expected release to settle view 2: %+v", rcpt)
	}

	afterRelease, err := adp.SettleRecordedConnection(ctx, recorded2[0])
	testutil.FailErr(t, "settle leftover record after release", err)
	if afterRelease.Disposition != adapter.ConnectionAbsent || !afterRelease.Settled() {
		t.Fatalf("after release with record left behind: disposition = %q (settled=%t), want %q",
			afterRelease.Disposition, afterRelease.Settled(), adapter.ConnectionAbsent)
	}
}
