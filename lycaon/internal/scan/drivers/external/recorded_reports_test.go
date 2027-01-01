package external

import (
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"

	"github.com/lycaon/lycaon/internal/scan"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// The reports were written by the named releases for a small project with a
// finding and, in another folder, a file that cannot be parsed.
func TestRecordedReportsSayWhatWasNotRead(t *testing.T) {
	const unreadLockfile = "Error running javascript/packagelockjson extractor: project/sub/broken/package-lock.json: could not extract: invalid character 'n' looking for beginning of object key string\n"
	runs := []struct {
		scanner, report string
		exit            int
		stderr          string
		findings        int
		// unread names the files of the gaps; "" is a gap without a file.
		unread []string
	}{
		{scanner: "gosec", report: "gosec-2.31.0-module.json", findings: 2, unread: []string{"", "/project/sub/broken/broken.go"}},
		{scanner: "gosec", report: "gosec-2.31.0-package.json", findings: 2},
		{scanner: "gosec", report: "gosec-2.31.0-file.json", unread: []string{"/project/sub/app/app.go"}},
		{scanner: "opengrep_sast", report: "opengrep-2.2.0-project.json", findings: 1, unread: []string{""}},
		{scanner: "opengrep_sast", report: "opengrep-2.2.0-file.json", findings: 1},
		{scanner: "semgrep_sast", report: "semgrep-1.190.0-project.json", findings: 1, unread: []string{""}},
		{scanner: "semgrep_sast", report: "semgrep-1.190.0-file.json", findings: 1},
		{scanner: "osv_scanner", report: "osv-scanner-2.8.1-findings.json", exit: 1, stderr: unreadLockfile, findings: 2, unread: []string{""}},
		{scanner: "osv_scanner", report: "osv-scanner-2.8.1-findings.json", exit: 1, findings: 2},
		{scanner: "osv_scanner", report: "osv-scanner-2.8.1-empty.json"},
	}
	catalog, err := scancatalog.LoadScannerCatalog()
	testutil.FailErr(t, "load scanner catalog", err)
	for _, run := range runs {
		entry, ok := catalog.ScannerEntryFor(run.scanner)
		if !ok {
			t.Fatalf("catalog lost %q", run.scanner)
		}
		report, err := os.ReadFile(filepath.Join("testdata", "recorded", run.report))
		testutil.FailErr(t, "read recorded report", err)
		bin, projectDir := t.TempDir(), t.TempDir()
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		command := filepath.Join(bin, entry.Command[0])
		testutil.FailErr(t, "write report", os.WriteFile(command+".report", report, 0o600))
		testutil.FailErr(t, "write error output", os.WriteFile(command+".errors", []byte(run.stderr), 0o600))
		script := "#!/bin/sh\ncat \"$0.report\"\ncat \"$0.errors\" >&2\nexit " + strconv.Itoa(run.exit) + "\n"
		testutil.FailErr(t, "write scanner", os.WriteFile(command, []byte(script), 0o700)) // #nosec G306 -- the fixture is executed
		scanner, err := NewScanner(entry, projectDir, t.TempDir(), "")
		testutil.FailErr(t, "build scanner", err)
		result, err := scanner.Run(t.Context(), scan.ScanRequest{ProjectDir: projectDir})
		if err != nil {
			t.Errorf("%s, exit %d: %v", run.report, run.exit, err)
			continue
		}
		var unread []string
		for _, gap := range result.Warnings {
			if !slices.Contains(unread, gap.File) {
				unread = append(unread, gap.File)
			}
		}
		if len(result.Findings) != run.findings || !slices.Equal(unread, run.unread) {
			t.Errorf("%s, exit %d: %d findings and gaps in %q, want %d and %q", run.report, run.exit, len(result.Findings), unread, run.findings, run.unread)
		}
		want := api.ScanCoverageComplete
		if len(run.unread) > 0 {
			want = api.ScanCoveragePartial
		}
		if got := scanoutput.CoverageForResult(result, string(sourcesnapshot.CaptureExact), string(sourcesnapshot.AdmissionScope)); got != want {
			t.Errorf("%s, exit %d: coverage %s, want %s", run.report, run.exit, got, want)
		}
	}
}
