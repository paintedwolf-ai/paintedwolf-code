//go:build linux

package fuselinux

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestSettleRecordedConnectionAbsentMountRefusesWhileServerAlive(t *testing.T) {
	server, err := adapter.CurrentProcessIdentity(os.Getpid())
	testutil.FailErr(t, "current process identity", err)

	adp := New(Config{HostOS: "linux"})
	rec := adapter.RecordedConnection{
		AdapterID: adapter.AdapterFUSELinux,
		ViewID:    "view-absent-alive",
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
		t.Fatal("absent mount with live server must not count as settled")
	}
}
