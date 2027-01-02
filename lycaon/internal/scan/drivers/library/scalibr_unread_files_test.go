package library

import (
	"maps"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/scan"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/scantest"
	"github.com/lycaon/lycaon/pkg/api"
)

// Whatever plugin cannot read its file, or whatever dependency file the scan has
// no reader for, the other files are scanned, each unread file is named, and the
// scan counts as complete only for the files it read.
func TestScalibrScansBesideFilesItCannotRead(t *testing.T) {
	t.Parallel()
	healthy, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "test", "testdata", "scan", "package-lock.json"))
	testutil.FailErr(t, "read the healthy lockfile", err)
	unreadable := map[string]string{
		"service/go.mod":        "module example.com/a\nrequire (((\n",
		"java/pom.xml":          "<project><dependencies>",
		"python/poetry.lock":    "[[package]\nname = ",
		"web/package-lock.json": "{\"lockfileVersion\": 2, \"packages\": ",
		"monorepo/other/go.mod": "\x00\x01\x02",
		"crates/Cargo.lock":     "version = 3\n",
		"site/composer.lock":    "{}\n",
		"app/Gemfile.lock":      "GEM\n",
		"net/packages.config":   "<packages></packages>\n",
	}
	project := t.TempDir()
	files := maps.Clone(unreadable)
	files["package-lock.json"] = string(healthy)
	files["README.md"] = "No dependencies here.\n"
	var paths []string
	for name, body := range files {
		path := filepath.Join(project, filepath.FromSlash(name))
		testutil.FailErr(t, "create folder", os.MkdirAll(filepath.Dir(path), 0o750))
		testutil.FailErr(t, "write "+name, os.WriteFile(path, []byte(body), 0o600))
		paths = append(paths, path)
	}
	scanner := NewProvisionedScalibrScanner("test-sca", scantest.OSVExport(t))
	for name, targets := range map[string][]string{"whole folder": nil, "named files": paths} {
		t.Run(name, func(t *testing.T) {
			result, err := scanner.Run(t.Context(), scan.ScanRequest{ProjectDir: project, Paths: targets})
			testutil.FailErr(t, "scan", err)
			scanoutput.NormalizeResultPaths(result, project)
			if len(result.Findings) != 1 || result.Findings[0].RuleID != "osv:CVE-2019-10744" {
				t.Errorf("findings of the healthy file = %+v", result.Findings)
			}
			unread := map[string]bool{}
			for _, gap := range result.Warnings {
				unread[gap.File] = true
				if gap.Kind != api.ScanWarningTargetUnscanned || gap.Message == "" {
					t.Errorf("gap = %+v", gap)
				}
			}
			want := slices.Sorted(maps.Keys(unreadable))
			if got := slices.Sorted(maps.Keys(unread)); !slices.Equal(got, want) {
				t.Errorf("unread files = %v, want %v", got, want)
			}
			if read := slices.Sorted(maps.Keys(result.ReadFiles())); !slices.Equal(read, []string{"README.md", "package-lock.json"}) {
				t.Errorf("read files = %v", read)
			}
			coverage := scanoutput.CoverageForResult(result, string(sourcesnapshot.CaptureExact), string(sourcesnapshot.AdmissionScope))
			if coverage != api.ScanCoveragePartial {
				t.Errorf("coverage = %q", coverage)
			}
		})
	}
}
