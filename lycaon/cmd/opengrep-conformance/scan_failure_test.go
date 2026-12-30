//go:build darwin || linux

package main

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/scan/opengrep"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestFailedProjectRetainsMeasurements(t *testing.T) {
	for name, report := range map[string]string{
		"timeout":   `{"results":[],"errors":[{"type":"Timeout","level":"error","path":"source/app.js","message":"Timed out"}],"paths":{"scanned":["source/app.js"]}}`,
		"partial":   `{"results":[{"path":"source/app.js","check_id":"test.rule","start":{"line":1,"col":1}},{"path":"source/app.js","check_id":"extra.rule","start":{"line":1,"col":5}}],"errors":[{"type":"Timeout","level":"error","path":"source/app.js","message":"Timed out"}],"paths":{"scanned":["source/app.js"]}}`,
		"malformed": `{"results":[`,
		"missing":   "",
	} {
		t.Run(name, func(t *testing.T) {
			binary := filepath.Join(t.TempDir(), "scanner")
			script := "#!/bin/sh\nwhile [ $# -gt 0 ]; do\n  if [ \"$1\" = --output ]; then shift; destination=$1; fi\n  shift\ndone\n"
			if report != "" {
				script += "cat > \"$destination\" <<'REPORT'\n" + report + "\nREPORT\n"
			}
			script += "exit 2\n"
			testutil.FailErr(t, "write controlled scanner", os.WriteFile(binary, []byte(script), 0o700))
			project := projectCase{
				Name:     name,
				Language: "javascript",
				Files:    map[string]string{"app.js": "sink(source())\n"},
				Findings: []projectFinding{{File: "app.js", Rule: "test.rule", Line: 1}},
			}
			measurement := measureProject(binary, []byte("rules: []\n"), project, opengrep.Intraprocedural, 1, projectBudget(defaultProjectTimeout))
			if measurement.Failure == "" || (measurement.MemorySamples == 0 && measurement.MemoryFailure == "") {
				t.Fatalf("failed run lost its resource evidence: %+v", measurement)
			}
			if (measurement.MemorySamples > 0) != (measurement.PeakRSSBytes > 0) {
				t.Fatalf("inconsistent resource evidence: %+v", measurement)
			}
			if report != "" && measurement.OutputBytes != int64(len(report)+1) {
				t.Fatalf("failed report size = %d, want %d", measurement.OutputBytes, len(report)+1)
			}
			if name == "timeout" || name == "partial" {
				want := []expectedProjectDiagnostic{{File: "app.js", expectedDiagnostic: expectedDiagnostic{Kind: api.ScanWarningTargetUnscanned}}}
				if !slices.Equal(measurement.Diagnostics, want) {
					t.Fatalf("coverage diagnostics = %+v, want %+v", measurement.Diagnostics, want)
				}
			}
			if len(measurement.Findings) != 0 || measurement.TruePositive != 0 || measurement.FalsePositive != 0 || measurement.FalseNegative != 0 || measurement.Unresolved != 0 {
				t.Fatalf("failed report was adjudicated as a successful scan: %+v", measurement)
			}
		})
	}
}

func TestValidateHeldOutProjectDeduplicatesOriginHostCase(t *testing.T) {
	untuned := false
	src := "sink(source())\n"
	digest := fmt.Sprintf("%x", sha256.Sum256([]byte(src)))
	rev := strings.Repeat("a", 40)

	makeProject := func(name, unit, origin string) projectCase {
		return projectCase{
			Name:         name,
			Language:     "javascript",
			Framework:    "express",
			Families:     []string{"xss"},
			Adjudication: "reviewed",
			Files:        map[string]string{"app.js": src},
			Provenance: &projectProvenance{
				Origin:        origin,
				Revision:      rev,
				License:       "MIT",
				SamplingUnit:  unit,
				Adjudicator:   "reviewer",
				UsedForTuning: &untuned,
				SourceSHA256:  map[string]string{"app.js": digest},
			},
		}
	}

	units := map[string]bool{}
	sources := map[[2]string]bool{}
	testutil.FailErr(t, "first held-out project", validateHeldOutProject(
		makeProject("first", "unit-1", "https://example.com/org/repo"), units, sources,
	))
	if err := validateHeldOutProject(
		makeProject("second", "unit-2", "https://EXAMPLE.COM/org/repo/"), units, sources,
	); err == nil || !strings.Contains(err.Error(), "duplicate held-out project origin") {
		t.Fatalf("case-differing origin host err = %v, want duplicate origin error", err)
	}
}
