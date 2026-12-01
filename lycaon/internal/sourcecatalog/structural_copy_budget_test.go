package sourcecatalog

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestStructuralCopyBudgetMeasuresReachabilityAtSixteenMiB(t *testing.T) {
	const child = "LYCAON_TEST_COPY_BUDGET_CHILD"
	if os.Getenv(child) == "" {
		exe, err := os.Executable()
		testutil.FailErr(t, "locate test binary", err)
		cmd := exec.CommandContext(t.Context(), exe, "-test.run=^TestStructuralCopyBudgetMeasuresReachabilityAtSixteenMiB$", "-test.v")
		cmd.Env = append(os.Environ(), child+"=1")
		out, err := cmd.CombinedOutput()
		t.Logf("child: %s", out)
		testutil.FailErr(t, "isolated 16 MiB test", err)
		return
	}
	_ = defaultTreeStorePolicy()
	treePolicy.maxBytes = 16 << 20
	structuralResidentBytes.Add(structuralResidentLimit)
	defer structuralResidentBytes.Add(-structuralResidentLimit)
	for _, tc := range []struct {
		name             string
		liveMiB, deadMiB int
		fits             bool
	}{{"mostly stale", 3, 6, true}, {"fully live", 9, 0, false}} {
		t.Run(tc.name, func(t *testing.T) {
			s := checkpointTestStore(t)
			g := syntheticCopyHead(t, s, tc.liveMiB, tc.deadMiB)
			defer g.close()
			var retained scratch.CatalogReservation
			testutil.FailErr(t, "hold unrelated temporary workspace", retained.Resize(2<<20, treePolicy.maxBytes))
			defer retained.Close()
			err := g.prepareCopyBudget(t.Context(), &s.copySpace)
			if !tc.fits {
				var p *structuralPressure
				if !errors.As(err, &p) || !p.intrinsic() {
					t.Fatalf("unfit disposition: %v", err)
				}
				return
			}
			testutil.FailErr(t, "admit reachable copy", err)
			if g.copyBudget >= g.encodedBytes || g.copyBudget < 3<<20 {
				t.Fatalf("reachability budget %d for encoded %d", g.copyBudget, g.encodedBytes)
			}
			testutil.FailErr(t, "reserve measured copy", s.copySpace.ReserveCopy(g.copyPlan, treePolicy.maxBytes))
			defer s.copySpace.Close()
			s.structure = g
			work, err := newStructuralCompaction(t.Context(), s, g)
			testutil.FailErr(t, "copy from escrow", err)
			defer work.close()
			compacted, err := work.seal(t.Context())
			testutil.FailErr(t, "seal copy", err)
			defer compacted.close()
			u := scratch.CatalogWorkingSet()
			if u.Allocated+u.Reserved > 16<<20 {
				t.Fatalf("over capacity: %+v", u)
			}
			d, found, err := compacted.directories.Get(t.Context(), ".")
			testutil.FailErr(t, "read compacted root", err)
			if !found || d.observation.Sequence != 1 {
				t.Fatal("lost original root")
			}
			page, err := compacted.Read(t.Context(), d.page)
			testutil.FailErr(t, "read compacted page", err)
			if n := len(page.Items[0].Value.Path); n != (tc.liveMiB<<20)-1024 {
				t.Fatalf("live length %d", n)
			}
			t.Logf("encoded %d, reachable reservation %d, peak working bytes %d", g.encodedBytes, g.copyBudget, u.Allocated+u.Reserved)
		})
	}
	if usage := scratch.CatalogWorkingSet(); usage.Allocated != 0 || usage.Reserved != 0 {
		t.Fatalf("leaked %+v", usage)
	}
}

func syntheticCopyHead(t *testing.T, s *indexStore, live, dead int) *structuralGeneration {
	t.Helper()
	b, err := newStructuralBuilder(s, nil)
	testutil.FailErr(t, "start source", err)
	defer b.close()
	if dead > 0 {
		_, err = b.writeRecord(t.Context(), make([]byte, dead<<20))
		testutil.FailErr(t, "append superseded bytes", err)
	}
	p := pagedview.RangePage[TreeItem]{Items: []pagedview.RangeItem[TreeItem]{{Key: "row", Weight: 1, Value: TreeItem{Path: strings.Repeat("x", (live<<20)-1024)}}}}
	id, err := b.Write(t.Context(), 0, p)
	testutil.FailErr(t, "append live page", err)
	index := &pagedview.RangeIndex[TreeItem]{Store: b, Root: id}
	testutil.FailErr(t, "save source", b.save(t.Context(), index, DirectoryObservation{Path: ".", Sequence: 1, FirstListed: 1}))
	g, err := b.seal(t.Context(), 1)
	testutil.FailErr(t, "seal source", err)
	return g
}
