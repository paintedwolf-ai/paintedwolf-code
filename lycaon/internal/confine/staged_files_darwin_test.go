package confine_test

import (
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/fseffect"
)

// While a file is saved, its content is also under a staged name beside it.
func TestStagedNameIsAsClosedAsItsFile(t *testing.T) {
	helper := requireLiveBoundary(t)
	c, _ := verdictFixture(t, outsideTemporaryWriteRoots(t))
	folder := filepath.Join(c.Roots[0], "config")
	closed, open := filepath.Join(folder, "closed+1.txt"), filepath.Join(folder, "open.txt")
	c.ReadDenyPaths = append(c.ReadDenyPaths, closed)
	probes := []boundaryProbe{
		{"closed file", confine.AccessRead, closed, true, confine.FloorVerdict{Layer: confine.FloorReadConfigured}},
		{"staged closed file", confine.AccessRead, filepath.Join(folder, fseffect.StagedName("closed+1.txt")), true, confine.FloorVerdict{Layer: confine.FloorReadConfigured}},
		{"staged closed file, folded case", confine.AccessRead, filepath.Join(folder, fseffect.StagedName("CLOSED+1.txt")), true, confine.FloorVerdict{Layer: confine.FloorReadConfigured}},
		{"open file", confine.AccessRead, open, true, confine.FloorVerdict{Allowed: true}},
		{"staged open file", confine.AccessRead, filepath.Join(folder, fseffect.StagedName("open.txt")), true, confine.FloorVerdict{Allowed: true}},
	}
	for _, probe := range probes {
		writeFixtureFile(t, probe.path)
	}
	boundary := confine.BoundaryOf(&c)
	permitted := kernelPermits(t, helper, c, probes)
	for i, probe := range probes {
		if verdict := boundary.Filesystem.Verdict(probe.access, probe.path); verdict != probe.want || permitted[i] != verdict.Allowed {
			t.Errorf("%s: kernel allowed=%v, verdict=%+v, want %+v", probe.name, permitted[i], verdict, probe.want)
		}
	}
}
