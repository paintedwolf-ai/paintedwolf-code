//go:build linux

package fuselinux_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs/adapter/fuselinux"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workcount"
)

func TestMountedOwnProcessOpenAndCreateEmitNoFlushAcrossExec(t *testing.T) {
	v := prepareMountedView(t, fuselinux.Config{}, "close-on-exec", map[string]string{"existing": "hello"})
	requests := workcount.For("fuse")
	before := requests.Count("flush")
	existing, err := os.Open(filepath.Join(v.mnt, "existing"))
	testutil.FailErr(t, "open mounted file", err)
	created, err := os.Create(filepath.Join(v.mnt, "created"))
	if err != nil {
		_ = existing.Close()
		t.Fatalf("create mounted file: %v", err)
	}
	_, writeErr := created.WriteString("written")
	runErr := exec.CommandContext(t.Context(), "/bin/true").Run()
	readClose, writeClose := existing.Close(), created.Close()
	testutil.FailErr(t, "write mounted file", writeErr)
	testutil.FailErr(t, "exec while holding mounted files", runErr)
	testutil.FailErr(t, "close existing file", readClose)
	testutil.FailErr(t, "close created file", writeClose)
	if got := requests.Count("flush") - before; got != 0 {
		t.Fatalf("engine opens produced %d flushes", got)
	}

	// The same server must still receive other programs' closes.
	if got := v.shell(t, "cat created"); got != "written" {
		t.Fatalf("external reader saw %q, want written", got)
	}
	if requests.Count("flush") == before {
		t.Fatal("external close did not flush")
	}
}
