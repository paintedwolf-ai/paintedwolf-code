//go:build (darwin || linux) && stress

package sourcecatalog

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/resourceguard"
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
		return resourceguard.DescriptorCount(t)
	}
	start := descriptors()
	if start > 48 {
		t.Fatalf("starting descriptor count %d", start)
	}
	shared := t.TempDir()
	const roots = 4
	var stores [roots]*indexStore
	var pins [roots]*GenerationPin
	var partial [roots]*GenerationPin
	var views [roots]*Navigation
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
		observation.Complete = seq <= roots
		if seq <= roots {
			var rows []pagedview.RangeItem[TreeItem]
			for _, name := range []string{"a.txt", "z.txt"} {
				row, err := b.item(t.Context(), indexNode{path: name, name: name, regular: true})
				testutil.FailErr(t, "prepare fixture row", err)
				rows = append(rows, row)
			}
			testutil.FailErr(t, "seed ordered rows", idx.SetBatch(t.Context(), rows))
			observation.Entries = len(rows)
		}
		testutil.FailErr(t, "save coverage", b.save(t.Context(), idx, observation))
		next, err := s.compaction.prepareBounded(t.Context(), s, b, s.structure.id, true)
		testutil.FailErr(t, "seal bounded partial", err)
		testutil.FailErr(t, "size replacement", next.prepareCopyBudget(t.Context(), &s.copySpace))
		installed, err := s.installPreparedStructure(t.Context(), next, s.structure.id)
		testutil.FailErr(t, "install partial revision", err)
		if !installed || next.complete != observation.Complete {
			t.Fatal("partial not installed")
		}
		b.close()
		if pins[i] == nil {
			pins[i], err = s.retainGeneration(0, true)
			testutil.FailErr(t, "pin first revision", err)
			views[i], err = pins[i].OpenNavigation(t.Context())
			testutil.FailErr(t, "open stable view", err)
		} else if partial[i] == nil {
			partial[i], err = s.retainGeneration(0, true)
			testutil.FailErr(t, "pin first incomplete revision", err)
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
			checkCoverage(t, pins[i].value, int64(i+1), true)
			checkCoverage(t, partial[i].value, int64(i+1+roots), false)
			checkCoverage(t, s.structure, int64(seq), false)
			entry, err := views[i].Entry(t.Context(), "z.txt")
			testutil.FailErr(t, "read old full navigation", err)
			if entry.IsDir {
				t.Fatal("file row became directory")
			}
		}
	}
	for i, s := range stores {
		testutil.FailErr(t, "close view before joining root drain", views[i].Close())
		s.stores.trees = map[string]projectionStore{"test": s}
		testutil.FailErr(t, "drain retained root", s.stores.Drain(t.Context()))
		checkCoverage(t, pins[i].value, int64(i+1), true)
		checkCoverage(t, partial[i].value, int64(i+1+roots), false)
		pins[i].Release()
		partial[i].Release()
	}
	u := scratch.CatalogWorkingSet()
	end := descriptors()
	if u.Allocated != 0 || u.Reserved != 0 || u.BackingFiles != 0 || end != start || peakFD > 96 {
		t.Fatalf("after drain %+v, descriptors %d/%d/%d", u, start, peakFD, end)
	}
	t.Logf("%d revisions, peak %d segments, %d bytes, descriptors %d/%d/%d", visits, peakSegments, peakBytes, start, peakFD, end)
}

func checkCoverage(t *testing.T, g *structuralGeneration, sequence int64, complete bool) {
	t.Helper()
	d, ok, err := g.directories.Get(t.Context(), ".")
	testutil.FailErr(t, "read retained coverage", err)
	if !ok || d.observation.Complete != complete || d.observation.Sequence != sequence {
		t.Fatalf("coverage found=%v expected=%d got=%d complete=%v", ok, sequence, d.observation.Sequence, d.observation.Complete)
	}
	idx := pagedview.RangeIndex[TreeItem]{Store: g, Root: d.page}
	rows, err := idx.ReadAfter(t.Context(), "", 2)
	testutil.FailErr(t, "read ordered data from immutable graph", err)
	var paths []string
	for _, row := range rows {
		paths = append(paths, row.Value.Path)
		if row.BaselineFingerprint != TreeRowFingerprint(row.Value.Path, "file", false, false, "") {
			t.Fatal("baseline changed across compaction")
		}
	}
	if !slices.Equal(paths, []string{"a.txt", "z.txt"}) {
		t.Fatal("ordering changed")
	}
}
