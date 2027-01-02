package output_test

import (
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	"path/filepath"
	"testing"

	scanoutput "github.com/lycaon/lycaon/internal/scan/output"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestNormalizeResultPathsMakesSnapshotFindingsStable(t *testing.T) {
	rootA := filepath.Join(t.TempDir(), "snapshot-a")
	rootB := filepath.Join(t.TempDir(), "snapshot-b")
	resultA := &scanoutput.Result{Findings: []api.SecurityFinding{
		findingstest.Finding("rule-1", api.FindingLevelHigh, "finding", filepath.Join(rootA, "src", "main.go"), 7),
	}}
	resultB := &scanoutput.Result{Findings: []api.SecurityFinding{
		findingstest.Finding("rule-1", api.FindingLevelHigh, "finding", filepath.Join(rootB, "src", "main.go"), 7),
	}}

	scanoutput.NormalizeResultPaths(resultA, rootA)
	scanoutput.NormalizeResultPaths(resultB, rootB)
	gotA := resultA.Findings[0]
	gotB := resultB.Findings[0]
	if gotA.Locations[0].URI != "src/main.go" || gotB.Locations[0].URI != "src/main.go" {
		t.Fatalf("normalized locations = %q, %q", gotA.Locations[0].URI, gotB.Locations[0].URI)
	}
	if gotA.Fingerprints.Primary != gotB.Fingerprints.Primary {
		t.Fatalf("snapshot identity leaked into fingerprint: %q != %q", gotA.Fingerprints.Primary, gotB.Fingerprints.Primary)
	}
}

func TestNormalizeResultPathsNormalizesWarningsButPreservesExternalAbsolutePath(t *testing.T) {
	root := filepath.Join(t.TempDir(), "snapshot")
	external := filepath.Join(t.TempDir(), "external.go")
	result := &scanoutput.Result{
		Findings: []api.SecurityFinding{
			findingstest.Finding("rule-1", api.FindingLevelHigh, "finding", external, 1),
		},
		Warnings: []api.ScanWarning{{File: filepath.Join(root, "pkg", "warning.go")}},
	}

	scanoutput.NormalizeResultPaths(result, root)
	if result.Findings[0].Locations[0].URI != filepath.ToSlash(external) {
		t.Fatalf("external location = %q", result.Findings[0].Locations[0].URI)
	}
	if result.Warnings[0].File != "pkg/warning.go" {
		t.Fatalf("warning file = %q", result.Warnings[0].File)
	}
}

func TestNormalizeResultPathsHandlesFileURIAndPreservesNonFileURI(t *testing.T) {
	root := filepath.Join(t.TempDir(), "snapshot")
	result := &scanoutput.Result{Findings: []api.SecurityFinding{
		findingstest.Finding("file-rule", api.FindingLevelHigh, "file", "file://"+filepath.ToSlash(filepath.Join(root, "src", "main.go")), 1),
		findingstest.Finding("web-rule", api.FindingLevelLow, "web", "https://scanner.example/rules/1", 1),
	}}

	scanoutput.NormalizeResultPaths(result, root)
	if result.Findings[0].Locations[0].URI != "src/main.go" {
		t.Fatalf("file URI = %q", result.Findings[0].Locations[0].URI)
	}
	if result.Findings[1].Locations[0].URI != "https://scanner.example/rules/1" {
		t.Fatalf("non-file URI = %q", result.Findings[1].Locations[0].URI)
	}
}

func TestNormalizeResultPathsKeepsDistinctFileURIQueryAndFragmentSeparate(t *testing.T) {
	root := filepath.Join(t.TempDir(), "snapshot")
	base := "file://" + filepath.ToSlash(filepath.Join(root, "src", "main.go"))
	result := &scanoutput.Result{Findings: []api.SecurityFinding{
		findingstest.Finding("r", api.FindingLevelHigh, "q1", base+"?rev=1", 1),
		findingstest.Finding("r", api.FindingLevelHigh, "q2", base+"?rev=2", 1),
		findingstest.Finding("r", api.FindingLevelHigh, "f1", base+"#sec1", 1),
		findingstest.Finding("r", api.FindingLevelHigh, "f2", base+"#sec2", 1),
	}}
	scanoutput.NormalizeResultPaths(result, root)
	seen := map[string]bool{}
	for i, f := range result.Findings {
		uri := f.Locations[0].URI
		if seen[uri] {
			t.Fatalf("finding[%d] URI %q collided with another distinct path", i, uri)
		}
		seen[uri] = true
	}
}

func TestPathsThatDifferOnlyInOuterSpacesStaySeparateThroughIngestion(t *testing.T) {
	raw := []byte(`{"format":1,"findings":[
		{"rule_id":"r","level":"high","message":"m","locations":[{"uri":"a.go","start_line":1}]},
		{"rule_id":"r","level":"high","message":"m","locations":[{"uri":" a.go","start_line":1}]},
		{"rule_id":"r","level":"high","message":"m","locations":[{"uri":"a.go ","start_line":1}]}]}`)
	result, err := scanoutput.ParseOutput(scanoutput.OutputParserFindingsJSON, raw)
	testutil.FailErr(t, "parse findings", err)
	result.ScannedPaths = []string{"a.go", " a.go", "a.go "}
	scanoutput.NormalizeResultPaths(result, t.TempDir())
	if len(result.Findings) != 3 {
		t.Fatalf("findings = %d, want 3", len(result.Findings))
	}
	fingerprints := map[string]bool{}
	for i, want := range []string{"a.go", " a.go", "a.go "} {
		if got := result.Findings[i].Locations[0].URI; got != want || result.ScannedPaths[i] != want {
			t.Errorf("path %d = finding %q, scanned %q, want %q", i, got, result.ScannedPaths[i], want)
		}
		fingerprints[result.Findings[i].Fingerprints.Primary] = true
	}
	if len(fingerprints) != 3 {
		t.Errorf("fingerprints = %v, want one for each file", fingerprints)
	}
}
