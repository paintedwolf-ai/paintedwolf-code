package docext

import (
	"math"
	"os"
	"os/exec"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/lycaon/lycaon/internal/testutil"
)

// The limit binds memory the worker uses, so a runaway parse fails rather than
// growing past it.
func TestWorkerMemoryLimitStopsRunawayAllocation(t *testing.T) {
	if os.Getenv("DOCEXT_MEMORY_LIMIT_HELPER") == "1" {
		applyWorkerMemoryLimit(64 << 20)
		buf := make([]byte, 512<<20)
		for i := 0; i < len(buf); i += 4096 {
			buf[i] = 1
		}
		os.Exit(0)
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestWorkerMemoryLimitStopsRunawayAllocation$")
	cmd.Env = append(os.Environ(), "DOCEXT_MEMORY_LIMIT_HELPER=1")
	if err := cmd.Run(); err == nil {
		t.Fatal("a worker past its memory limit kept allocating")
	}
}

func TestParseProcStatusVmDataAndEffectiveLimit(t *testing.T) {
	sample := []byte("Name:\tpromptattach.test\nVmSize:\t 2559324 kB\nVmData:\t  517060 kB\nVmStk:\t     132 kB\n")
	if got, want := parseProcStatusVmData(sample), uint64(517060)*1024; got != want {
		t.Fatalf("parseProcStatusVmData = %d, want %d", got, want)
	}
	if got := parseProcStatusVmData([]byte("VmSize:\t100 kB\n")); got != 0 {
		t.Fatalf("missing VmData = %d, want 0", got)
	}
	if got := parseProcStatusVmData([]byte("VmData:\tnotanumber kB\n")); got != 0 {
		t.Fatalf("invalid VmData = %d, want 0", got)
	}
	if got := currentProcessDataBytes(); got == 0 {
		t.Fatal("currentProcessDataBytes = 0 on Linux, want > 0")
	}
	if got, want := effectiveWorkerDataLimit(500<<20, 512<<20), uint64(1012<<20); got != want {
		t.Fatalf("effectiveWorkerDataLimit = %d, want %d", got, want)
	}
	if got := effectiveWorkerDataLimit(math.MaxUint64-10, 100); got != math.MaxUint64 {
		t.Fatalf("effectiveWorkerDataLimit overflow = %d, want MaxUint64", got)
	}
}

func TestWorkerMemoryLimitPreservesInheritedSoftLimit(t *testing.T) {
	if os.Getenv("DOCEXT_INHERITED_LIMIT_HELPER") != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestWorkerMemoryLimitPreservesInheritedSoftLimit$")
		cmd.Env = append(os.Environ(), "DOCEXT_INHERITED_LIMIT_HELPER=1")
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("worker limit fixture failed: %v\n%s", err, output)
		}
		return
	}

	var inherited unix.Rlimit
	testutil.FailErr(t, "read inherited worker limit", unix.Getrlimit(unix.RLIMIT_DATA, &inherited))
	inherited.Cur = min(inherited.Cur, effectiveWorkerDataLimit(currentProcessDataBytes(), 32<<20))
	testutil.FailErr(t, "set inherited worker limit", unix.Setrlimit(unix.RLIMIT_DATA, &inherited))
	applyWorkerMemoryLimit(512 << 20)
	var applied unix.Rlimit
	testutil.FailErr(t, "read applied worker limit", unix.Getrlimit(unix.RLIMIT_DATA, &applied))
	if applied.Cur != inherited.Cur || applied.Max != inherited.Cur {
		t.Fatalf("worker limit = %+v, want both limits at %d", applied, inherited.Cur)
	}
}
