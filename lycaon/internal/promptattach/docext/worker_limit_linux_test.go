package docext

import (
	"fmt"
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
		if err := applyWorkerMemoryLimit(64 << 20); err != nil {
			fmt.Fprintf(os.Stderr, "applyWorkerMemoryLimit: %v\n", err)
			os.Exit(2)
		}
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

// TestWorkerMemoryLimitInstallsEffectiveBoundAndAllowsBenignAllocation proves
// that applyWorkerMemoryLimit installs the expected RLIMIT_DATA ceiling on both
// ordinary and -race builds while allowing benign allocations within the bound.
func TestWorkerMemoryLimitInstallsEffectiveBoundAndAllowsBenignAllocation(t *testing.T) {
	if os.Getenv("DOCEXT_MEMORY_LIMIT_BENIGN_HELPER") == "1" {
		const requested = int64(64 << 20)
		var before unix.Rlimit
		if err := unix.Getrlimit(unix.RLIMIT_DATA, &before); err != nil {
			fmt.Fprintf(os.Stderr, "getrlimit before: %v\n", err)
			os.Exit(2)
		}
		baseline := workerDataBaselineBytes()
		if err := applyWorkerMemoryLimit(requested); err != nil {
			fmt.Fprintf(os.Stderr, "applyWorkerMemoryLimit: %v\n", err)
			os.Exit(3)
		}
		var after unix.Rlimit
		if err := unix.Getrlimit(unix.RLIMIT_DATA, &after); err != nil {
			fmt.Fprintf(os.Stderr, "getrlimit after: %v\n", err)
			os.Exit(4)
		}
		wantMin := effectiveWorkerDataLimit(baseline, uint64(requested), min(before.Cur, before.Max))
		if after.Cur != after.Max {
			fmt.Fprintf(os.Stderr, "cur=%d != max=%d\n", after.Cur, after.Max)
			os.Exit(5)
		}
		if baseline == 0 && after.Cur != wantMin {
			fmt.Fprintf(os.Stderr, "ordinary cur=%d, want exact %d\n", after.Cur, wantMin)
			os.Exit(6)
		}
		if baseline > 0 && after.Cur < wantMin {
			fmt.Fprintf(os.Stderr, "race cur=%d < wantMin=%d\n", after.Cur, wantMin)
			os.Exit(7)
		}
		// Benign allocation well within the installed 64 MiB parser budget.
		buf := make([]byte, 1<<20)
		for i := 0; i < len(buf); i += 4096 {
			buf[i] = 1
		}
		os.Exit(0)
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestWorkerMemoryLimitInstallsEffectiveBoundAndAllowsBenignAllocation$")
	cmd.Env = append(os.Environ(), "DOCEXT_MEMORY_LIMIT_BENIGN_HELPER=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("supervised benign worker failed: %v\n%s", err, string(out))
	}
}

// TestWorkerMemoryLimitClampsToInheritedHardLimit verifies that an inherited
// lower RLIMIT_DATA hard limit is preserved rather than failing with EPERM.
func TestWorkerMemoryLimitClampsToInheritedHardLimit(t *testing.T) {
	if os.Getenv("DOCEXT_MEMORY_LIMIT_CLAMP_HELPER") == "1" {
		inherited := effectiveWorkerDataLimit(currentProcessDataBytes(), 32<<20, unix.RLIM_INFINITY)
		if err := unix.Setrlimit(unix.RLIMIT_DATA, &unix.Rlimit{Cur: inherited, Max: inherited}); err != nil {
			fmt.Fprintf(os.Stderr, "seed inherited hard limit: %v\n", err)
			os.Exit(2)
		}
		if err := applyWorkerMemoryLimit(512 << 20); err != nil {
			fmt.Fprintf(os.Stderr, "applyWorkerMemoryLimit with inherited lower hard limit: %v\n", err)
			os.Exit(3)
		}
		var after unix.Rlimit
		if err := unix.Getrlimit(unix.RLIMIT_DATA, &after); err != nil {
			fmt.Fprintf(os.Stderr, "getrlimit after: %v\n", err)
			os.Exit(4)
		}
		if after.Cur != inherited || after.Max != inherited {
			fmt.Fprintf(os.Stderr, "clamped rlimit = (%d, %d), want (%d, %d)\n", after.Cur, after.Max, inherited, inherited)
			os.Exit(5)
		}
		buf := make([]byte, 1<<20)
		for i := 0; i < len(buf); i += 4096 {
			buf[i] = 1
		}
		os.Exit(0)
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestWorkerMemoryLimitClampsToInheritedHardLimit$")
	cmd.Env = append(os.Environ(), "DOCEXT_MEMORY_LIMIT_CLAMP_HELPER=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("supervised clamped worker failed: %v\n%s", err, string(out))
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
	if got, want := effectiveWorkerDataLimit(500<<20, 512<<20, unix.RLIM_INFINITY), uint64(1012<<20); got != want {
		t.Fatalf("effectiveWorkerDataLimit = %d, want %d", got, want)
	}
	if got, want := effectiveWorkerDataLimit(500<<20, 512<<20, 768<<20), uint64(768<<20); got != want {
		t.Fatalf("effectiveWorkerDataLimit clamped = %d, want %d", got, want)
	}
	if got := effectiveWorkerDataLimit(math.MaxUint64-10, 100, unix.RLIM_INFINITY); got != math.MaxUint64 {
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
	inherited.Cur = min(inherited.Cur, effectiveWorkerDataLimit(currentProcessDataBytes(), 32<<20, inherited.Max))
	testutil.FailErr(t, "set inherited worker limit", unix.Setrlimit(unix.RLIMIT_DATA, &inherited))
	testutil.FailErr(t, "apply worker limit with inherited ceiling", applyWorkerMemoryLimit(512<<20))
	var applied unix.Rlimit
	testutil.FailErr(t, "read applied worker limit", unix.Getrlimit(unix.RLIMIT_DATA, &applied))
	if applied.Cur != inherited.Cur || applied.Max != inherited.Cur {
		t.Fatalf("worker limit = %+v, want both limits at %d", applied, inherited.Cur)
	}
}
