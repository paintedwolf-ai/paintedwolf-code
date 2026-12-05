package docext

import (
	"math"
	"os"
	"os/exec"
	"testing"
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
