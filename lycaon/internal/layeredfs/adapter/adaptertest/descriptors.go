//go:build unix

package adaptertest

import (
	"errors"
	"os"
	"os/exec"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

const descriptorSweep = "PW_ADAPTER_DESCRIPTOR_SWEEP"

// ProbeWithoutDescriptors runs probe once for every number of files the process may have open, so each
// step of it that opens one fails in turn, a step added later too. It runs in a process of its own: the
// limit holds for the whole process. probe must end in an error by itself and leave no mount.
func ProbeWithoutDescriptors(t *testing.T, probe func() error, check func(error)) {
	t.Helper()
	if os.Getenv(descriptorSweep) == "" {
		child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^"+t.Name()+"$", "-test.v")
		child.Env = append(os.Environ(), descriptorSweep+"=1")
		if out, err := child.CombinedOutput(); err != nil {
			t.Fatalf("probe without descriptors: %v\n%s", err, out)
		}
		return
	}
	// The first run opens what the process keeps, such as the poller.
	check(probe())
	var limit syscall.Rlimit
	testutil.FailErr(t, "read the descriptor limit", syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit))
	exhausted := 0
	for open := range uint64(64) {
		low := limit
		low.Cur = open
		testutil.FailErr(t, "lower the descriptor limit", syscall.Setrlimit(syscall.RLIMIT_NOFILE, &low))
		err := probe()
		testutil.FailErr(t, "restore the descriptor limit", syscall.Setrlimit(syscall.RLIMIT_NOFILE, &limit))
		if errors.Is(err, syscall.EMFILE) {
			exhausted++
		}
		check(err)
	}
	if exhausted == 0 {
		t.Fatal("no step ran out of descriptors")
	}
}
