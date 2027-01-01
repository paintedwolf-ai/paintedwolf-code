package output_test

import (
	"testing"

	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
	"github.com/lycaon/lycaon/pkg/api"
)

// An unfinished run stands only for what it found. It never covers the scan,
// and it proves nothing about the files it may have missed.
func TestAnUnfinishedRunIsPartialEvidenceOrAFailure(t *testing.T) {
	for _, target := range []string{"", "a.go"} {
		for found := range 3 {
			result := &scanoutput.Result{ScannedPaths: []string{"a.go", "b.go"}, Findings: make([]api.SecurityFinding, found)}
			err := result.RetainUnfinished(target, "stopped")
			if (err != nil) != (found == 0) {
				t.Errorf("target %q with %d findings: error = %v", target, found, err)
			}
			if err != nil {
				continue
			}
			if got := scanoutput.CoverageForResult(result, string(sourcesnapshot.CaptureExact), string(sourcesnapshot.AdmissionScope)); got != api.ScanCoveragePartial {
				t.Errorf("target %q: coverage = %s", target, got)
			}
			read := result.ReadFiles()
			if len(result.Findings) != found || read["a.go"] || read["b.go"] != (target != "") {
				t.Errorf("target %q: %d findings, read %v", target, len(result.Findings), read)
			}
		}
	}
}
