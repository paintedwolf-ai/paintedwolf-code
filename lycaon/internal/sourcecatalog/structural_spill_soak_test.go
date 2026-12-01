//go:build (darwin || linux) && stress

package sourcecatalog

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/testutil"
	"golang.org/x/sys/unix"
)

// The child alone owns the synthetic limit, spill pressure and OS census.
func TestStressStructuralSpillConvergence(t *testing.T) {
	const child = "LYCAON_TEST_SPILL_SOAK_CHILD"
	if os.Getenv(child) == "" {
		executable, err := os.Executable()
		testutil.FailErr(t, "find stress test binary", err)
		cmd := exec.CommandContext(t.Context(), executable, "-test.run=^TestStressStructuralSpillConvergence$", "-test.v")
		cmd.Env = append(os.Environ(), child+"=1")
		output, err := cmd.CombinedOutput()
		t.Logf("child: %s", output)
		testutil.FailErr(t, "bounded child", err)
		return
	}
	var limit unix.Rlimit
	testutil.FailErr(t, "read process limit", unix.Getrlimit(unix.RLIMIT_NOFILE, &limit))
	limit.Cur = min(limit.Cur, 128)
	testutil.FailErr(t, "lower child limit", unix.Setrlimit(unix.RLIMIT_NOFILE, &limit))
	descriptors := func() int {
		entries, err := os.ReadDir("/dev/fd")
		testutil.FailErr(t, "sample descriptor table", err)
		return len(entries)
	}
	start := descriptors()
	if start > 48 {
		t.Fatalf("starting descriptor count %d", start)
	}
	shared := t.TempDir()
	const roots = 4
	var stores [roots]*indexStore
	var pins [roots]*GenerationPin
	structuralResidentBytes.Add(structuralResidentLimit)
	defer structuralResidentBytes.Add(-structuralResidentLimit)
	for i := range stores {
		s := checkpointTestStore(t)
		s.structureFile = filepath.Join(shared, fmt.Sprintf("%d.tree", i))
		s.initializeStructureLocked()
		stores[i] = s
	}
	peakFD, peakSegments := start, 0
	var peakBytes int64
	visits := 150000
	if os.Getenv("LYCAON_TEST_SPILL_SHORT") != "" {
		visits = 2048
	}
	for seq := 1; seq <= visits; seq++ {
		i := (seq - 1) % roots
		s := stores[i]
		b, err := newStructuralBuilder(s, s.structure)
		testutil.FailErr(t, "open delta", err)
		idx, observation, err := b.children(t.Context(), ".")
		testutil.FailErr(t, "read delta base", err)
		observation.Path, observation.Sequence, observation.FirstListed = ".", int64(seq), 1
		testutil.FailErr(t, "save coverage", b.save(t.Context(), idx, observation))
		next, err := s.prepareBoundedPublication(t.Context(), b, s.structure.id)
		testutil.FailErr(t, "seal bounded partial", err)
		testutil.FailErr(t, "size replacement", s.prepareCopyBudget(t.Context(), next))
		installed, err := s.installPreparedStructure(t.Context(), next, s.structure.id)
		testutil.FailErr(t, "install partial revision", err)
		if !installed || next.complete {
			t.Fatal("partial not installed")
		}
		b.close()
		if pins[i] == nil {
			pins[i], err = s.retainGeneration(0, true)
			testutil.FailErr(t, "pin first revision", err)
		}
		peakSegments = max(peakSegments, len(next.segments))
		if len(next.segments) >= structuralCompactionSegments {
			written, err := s.checkpointStructure(t.Context())
			testutil.FailErr(t, "compact partial head", err)
			if written || len(s.structure.segments) > 1 {
				t.Fatal("maintenance lost partial semantics")
			}
		}
		u := scratch.CatalogWorkingSet()
		peakBytes = max(peakBytes, u.Allocated+u.Reserved)
		if u.BackingFiles != 1 || peakSegments > maxPublishedSegments || peakBytes > 64<<20 {
			t.Fatalf("unbounded convergence: files=%d segments=%d bytes=%d", u.BackingFiles, peakSegments, peakBytes)
		}
		if seq%1000 == 0 || seq == visits {
			peakFD = max(peakFD, descriptors())
			checkCoverage(t, pins[i].value, int64(i+1))
			checkCoverage(t, s.structure, int64(seq))
		}
	}
	for i, s := range stores {
		s.stores.trees = map[string]projectionStore{"test": s}
		testutil.FailErr(t, "drain retained root", s.stores.Drain(t.Context()))
		checkCoverage(t, pins[i].value, int64(i+1))
		pins[i].Release()
	}
	u := scratch.CatalogWorkingSet()
	end := descriptors()
	if u.Allocated != 0 || u.Reserved != 0 || u.BackingFiles != 0 || end != start || peakFD > 96 {
		t.Fatalf("after drain %+v, descriptors %d/%d/%d", u, start, peakFD, end)
	}
	t.Logf("%d revisions, peak %d segments, %d bytes, descriptors %d/%d/%d", visits, peakSegments, peakBytes, start, peakFD, end)
}

func checkCoverage(t *testing.T, g *structuralGeneration, sequence int64) {
	t.Helper()
	d, ok, err := g.directories.Get(t.Context(), ".")
	testutil.FailErr(t, "read retained coverage", err)
	if !ok || d.observation.Complete || d.observation.Sequence != sequence {
		t.Fatalf("coverage found=%v expected=%d got=%d complete=%v", ok, sequence, d.observation.Sequence, d.observation.Complete)
	}
}
