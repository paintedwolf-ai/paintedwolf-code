package main

import (
	"bytes"
	"encoding/json"
	"math"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/scan/opengrep"
	"gopkg.in/yaml.v3"
)

func TestAdmissionDoesNotTreatFindingsInOneProjectAsIndependentEvidence(t *testing.T) {
	summary := summarizeProjects(opengrep.Intrafile, []projectMeasurement{{Mode: opengrep.Intrafile, Run: 1, TruePositive: 500}})
	if summary.FindingProjects != 1 || summary.PrecisionLowerBound == nil || *summary.PrecisionLowerBound > 0.3 {
		t.Fatalf("one project's findings inflated uncertainty bound: %+v", summary)
	}
}

func TestAdmissionCannotHideSparseFamilyBehindLargeFamily(t *testing.T) {
	policy := &admissionPolicy{MinimumTruePositives: 2, MinimumProjectPrecisionLowerBound: 0.1, MaximumP95Milliseconds: 100, MaximumPeakRSSBytes: 1000, MaximumOutputBytes: 1000}
	measurement := projectMeasurement{Mode: opengrep.Intrafile, Run: 1, TruePositive: 41, MemorySamples: 1, PeakRSSBytes: 10, Families: map[string]familyCounts{"broad": {TruePositive: 40}, "sparse": {TruePositive: 1}}}
	var output bytes.Buffer
	if err := writeFamilySummaries(json.NewEncoder(&output), []projectMeasurement{measurement}, opengrep.Intrafile, policy, "held_out"); err == nil {
		t.Fatal("sparse family was admitted by aggregate evidence")
	}
}

func TestAdmissionDoesNotCountRepetitionsAsEvidence(t *testing.T) {
	var runs []projectMeasurement
	for run := 1; run <= 10; run++ {
		runs = append(runs, projectMeasurement{Mode: opengrep.Intrafile, Run: run, TruePositive: 4, Milliseconds: 100, MemorySamples: 1, PeakRSSBytes: 1000, OutputBytes: 100})
	}
	summary := summarizeProjects(opengrep.Intrafile, runs)
	if summary.TruePositive != 4 || summary.Projects != 1 {
		t.Fatalf("repetitions inflated evidence: %+v", summary)
	}
	policy := admissionPolicy{MinimumTruePositives: 35, MinimumProjectPrecisionLowerBound: 0.9, MaximumP95Milliseconds: 1000, MaximumPeakRSSBytes: 10000, MaximumOutputBytes: 1000}
	if len(policy.reject(summary)) == 0 {
		t.Fatal("four observations were sufficient for admission")
	}
	summary.TruePositive = 40
	precision, lower := 1.0, wilsonLower(40, 40)
	summary.Precision = &precision
	summary.PrecisionLowerBound = &lower
	if reasons := policy.reject(summary); len(reasons) != 0 {
		t.Fatalf("bounded perfect sample rejected: %v", reasons)
	}
	summary.FalsePositive = 1
	if len(policy.reject(summary)) == 0 {
		t.Fatal("known false positive was admitted")
	}
}

func TestAdmissionRejectsUnmeasuredOrFailedScans(t *testing.T) {
	policy := admissionPolicy{MinimumTruePositives: 1, MinimumProjectPrecisionLowerBound: 0.5, MaximumP95Milliseconds: 100, MaximumPeakRSSBytes: 1000, MaximumOutputBytes: 1000}
	summary := evaluationSummary{Failures: 1}
	if len(policy.reject(summary)) < 3 {
		t.Fatal("missing evidence or measurement passed")
	}
	if (admissionPolicy{}).validate() == nil {
		t.Fatal("zero-value policy accepted")
	}
}

func TestAdmissionRejectsAnyUnmeasuredRepetition(t *testing.T) {
	runs := []projectMeasurement{
		{Mode: opengrep.Intrafile, Run: 1, MemorySamples: 5, PeakRSSBytes: 100},
		{Mode: opengrep.Intrafile, Run: 2},
		{Mode: opengrep.Intrafile, Run: 3, MemorySamples: 5, PeakRSSBytes: 100, MemoryFailure: "worker observation failed"},
	}
	summary := summarizeProjects(opengrep.Intrafile, runs)
	if summary.UnmeasuredRuns != 2 {
		t.Fatalf("missing observations hidden: %+v", summary)
	}
	if !slices.Contains((admissionPolicy{}).reject(summary), "peak memory measurement unavailable") {
		t.Fatal("partial memory measurements admitted")
	}
}

func TestClassifyProjectFindingsMatchesExactColumnBeforeWildcard(t *testing.T) {
	project := projectCase{
		ReviewStatus: "reviewed",
		Findings: []projectFinding{
			{File: "app.go", Rule: "rule.a", Line: 10, Column: 0},
			{File: "app.go", Rule: "rule.a", Line: 10, Column: 5},
		},
	}
	report := &scanReport{}
	if err := json.Unmarshal([]byte(`{
		"results": [
			{"path": "source/app.go", "check_id": "rule.a", "start": {"line": 10, "col": 5}},
			{"path": "source/app.go", "check_id": "rule.a", "start": {"line": 10, "col": 9}}
		]
	}`), report); err != nil {
		t.Fatalf("unmarshal scanReport: %v", err)
	}
	m := projectMeasurement{Families: map[string]familyCounts{}}
	classifyProjectFindings(&m, project, report)
	if m.TruePositive != 2 || m.FalsePositive != 0 || m.FalseNegative != 0 {
		t.Fatalf("wildcard stole exact column match: TP=%d FP=%d FN=%d", m.TruePositive, m.FalsePositive, m.FalseNegative)
	}
}

func TestAdmissionPolicyRejectsNonFinitePrecisionLowerBound(t *testing.T) {
	base := admissionPolicy{
		MinimumTruePositives:              1,
		MinimumProjectPrecisionLowerBound: 0.5,
		MaximumFalsePositives:             0,
		MaximumFalseNegatives:             0,
		MaximumP95Milliseconds:            1000,
		MaximumPeakRSSBytes:               1024,
		MaximumOutputBytes:                1024,
	}
	for _, value := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		p := base
		p.MinimumProjectPrecisionLowerBound = value
		if err := p.validate(); err == nil {
			t.Fatalf("validate accepted non-finite precision lower bound %v", value)
		}
	}

	var fromYAML admissionPolicy
	raw := `
minimum_true_positives: 1
minimum_project_precision_lower_bound: .nan
maximum_false_positives: 0
maximum_false_negatives: 0
maximum_p95_milliseconds: 1000
maximum_peak_rss_bytes: 1024
maximum_output_bytes: 1024
`
	if err := yaml.Unmarshal([]byte(raw), &fromYAML); err != nil {
		t.Fatalf("unmarshal yaml policy: %v", err)
	}
	if err := fromYAML.validate(); err == nil {
		t.Fatal("validate accepted YAML .nan precision lower bound")
	}
}
