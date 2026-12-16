//go:build darwin || linux

package scratchexport

import (
	"errors"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestPreflightDestinationRefusesFIFO(t *testing.T) {
	scratchRoot := t.TempDir()
	fifoPath := filepath.Join(scratchRoot, "pipe.fifo")
	testutil.FailErr(t, "mkfifo", unix.Mkfifo(fifoPath, 0o600))

	if _, err := PreflightDestination(scratchRoot, "pipe.fifo"); !errors.Is(err, ErrNonRegularTarget) {
		t.Fatalf("FIFO target err = %v, want ErrNonRegularTarget", err)
	}
}
