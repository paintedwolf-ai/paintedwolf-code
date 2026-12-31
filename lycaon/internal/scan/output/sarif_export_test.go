package output

import (
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	"reflect"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/advisory"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/owenrumney/go-sarif/v2/sarif"
)

func TestExportSARIFBuildsRuns(t *testing.T) {
	data, err := ExportSARIF([]api.SecurityFinding{
		findingstest.Finding("opengrep:test-rule", api.FindingLevelHigh, "example finding", "src/a.go", 10),
	}, false)
	if err != nil {
		t.Fatalf("ExportSARIF: %v", err)
	}
	if !strings.Contains(string(data), `"version"`) {
		t.Fatalf("missing version: %s", data)
	}
	if !strings.Contains(string(data), "opengrep:test-rule") {
		t.Fatalf("missing rule id: %s", data)
	}
}

func TestExportSARIFPreservesCriticalExtension(t *testing.T) {
	finding := findingstest.Finding("critical", api.FindingLevelCritical, "critical", "a.go", 1)
	data, err := ExportSARIF([]api.SecurityFinding{finding}, false)
	if err != nil {
		t.Fatalf("ExportSARIF: %v", err)
	}
	parsed, err := ParseOutput(OutputParserSARIF, data)
	if err != nil {
		t.Fatalf("ParseOutput: %v", err)
	}
	if parsed.Findings[0].Level != api.FindingLevelCritical {
		t.Fatalf("level = %q want critical", parsed.Findings[0].Level)
	}
}

func TestExportSARIFPreservesNormalizedFindingShape(t *testing.T) {
	adv := advisory.BuildAdvisoryRef("GO-2026-0001", "CVE-2026-1234", "GHSA-6vm3-jj99-7229")
	adv.Kind = api.AdvisoryKindVulnerability
	adv.Package = &api.AdvisoryPackageRef{Name: "example/module", Version: "1.2.3", Ecosystem: "gomod"}
	finding := scanfindings.BuildSecurityFinding(scanfindings.FindingBuildOpts{
		DriverID: "custom-scanner", ToolName: "Custom Scanner", ToolVersion: "2.0.0",
		RuleID: "rule-without-namespace", Level: api.FindingLevelInfo, Message: "message",
		Kind: api.FindingKindSCA, Advisory: adv,
		Categories: []api.ScanCategory{api.ScanCategorySCA, api.ScanCategorySecurity},
		Locations: []api.SecurityFindingLocation{
			{URI: "go.mod", StartLine: 2, StartColumn: 3, EndLine: 4, EndColumn: 5},
			{URI: "go.sum", StartLine: 8},
		},
	})
	finding.Properties.Lycaon.HintCode = "SCAN_FIX"
	finding.Properties.Lycaon.Sources = []string{"first", "second"}

	data, err := ExportSARIF([]api.SecurityFinding{finding}, false)
	if err != nil {
		t.Fatalf("ExportSARIF: %v", err)
	}
	report, err := sarif.FromBytes(data)
	if err != nil {
		t.Fatalf("sarif.FromBytes: %v", err)
	}
	driver := report.Runs[0].Tool.Driver
	if driver.GUID != nil {
		t.Fatalf("non-UUID driver id was emitted as SARIF guid: %q", *driver.GUID)
	}
	result := report.Runs[0].Results[0]
	if result.Level == nil || *result.Level != "none" {
		t.Fatalf("level = %v want none", result.Level)
	}
	if got := result.Fingerprints["primary"]; got != finding.Fingerprints.Primary {
		t.Fatalf("fingerprint = %v", got)
	}
	if len(result.Locations) != 2 || result.Locations[0].PhysicalLocation.Region.EndColumn == nil ||
		*result.Locations[0].PhysicalLocation.Region.EndColumn != 5 {
		t.Fatalf("locations = %#v", result.Locations)
	}

	parsed, err := ParseOutput(OutputParserSARIF, data)
	if err != nil {
		t.Fatalf("ParseOutput: %v", err)
	}
	got := parsed.Findings[0]
	if got.RuleID != finding.RuleID || got.Tool.DriverID != finding.Tool.DriverID || got.Tool.Version != finding.Tool.Version || got.Level != finding.Level ||
		len(got.Locations) != 2 || got.Fingerprints.Primary != finding.Fingerprints.Primary {
		t.Fatalf("round trip finding = %#v", got)
	}
	if got.Properties == nil || got.Properties.Lycaon == nil || got.Properties.Lycaon.Advisory == nil ||
		got.Properties.Lycaon.Advisory.Package == nil || got.Properties.Lycaon.Advisory.Package.Ecosystem != "go" ||
		got.Properties.Lycaon.HintCode != "SCAN_FIX" || len(got.Properties.Lycaon.Sources) != 2 {
		t.Fatalf("round trip properties = %#v", got.Properties)
	}
	gotAdv := got.Properties.Lycaon.Advisory
	if gotAdv.OSVID != "CVE-2026-1234" || gotAdv.Kind != api.AdvisoryKindVulnerability ||
		!reflect.DeepEqual(gotAdv.GHSAIDs, []string{"GHSA-6vm3-jj99-7229"}) || !reflect.DeepEqual(gotAdv.Aliases, []string{"GO-2026-0001"}) {
		t.Fatalf("round trip advisory identity = %#v", gotAdv)
	}
}

func TestExportSARIFGroupsRunsByDriver(t *testing.T) {
	data, err := ExportSARIF([]api.SecurityFinding{
		findingstest.Finding("r1", api.FindingLevelHigh, "a", "a.go", 1),
		scanfindings.BuildSecurityFinding(scanfindings.FindingBuildOpts{
			DriverID: "gitleaks", ToolName: "Gitleaks", RuleID: "gitleaks:pat",
			Level: api.FindingLevelHigh, Message: "secret", Kind: api.FindingKindSecret,
			Locations: []api.SecurityFindingLocation{{URI: "secrets.env", StartLine: 2}},
		}),
	}, false)
	if err != nil {
		t.Fatalf("ExportSARIF: %v", err)
	}
	report, err := sarif.FromBytes(data)
	if err != nil {
		t.Fatalf("sarif.FromBytes: %v", err)
	}
	if len(report.Runs) != 2 {
		t.Fatalf("runs = %d want 2", len(report.Runs))
	}
	for _, run := range report.Runs {
		if len(run.Tool.Driver.Rules) != 1 || run.Tool.Driver.Rules[0].DefaultConfiguration == nil {
			t.Fatalf("driver rules = %#v", run.Tool.Driver.Rules)
		}
	}
}

func TestExportSARIFMarksEveryTruncatedRun(t *testing.T) {
	secret := findingstest.Finding("r2", api.FindingLevelHigh, "b", "b.go", 2)
	secret.Tool.DriverID, secret.Tool.Name = "gitleaks", "Gitleaks"
	for name, tc := range map[string]struct {
		findings []api.SecurityFinding
		results  []int
	}{
		"empty":       {nil, []int{0}},
		"two drivers": {[]api.SecurityFinding{findingstest.Finding("r1", api.FindingLevelHigh, "a", "a.go", 1), secret}, []int{1, 1}},
	} {
		for _, truncated := range []bool{true, false} {
			data, err := ExportSARIF(tc.findings, truncated)
			testutil.FailErr(t, "export "+name, err)
			report, err := sarif.FromBytes(data)
			testutil.FailErr(t, "parse "+name, err)
			if len(report.Runs) != len(tc.results) {
				t.Fatalf("%s: runs = %d, want %d", name, len(report.Runs), len(tc.results))
			}
			for i, run := range report.Runs {
				if marked := run.Properties["truncated"] == true; marked != truncated {
					t.Errorf("%s run %d properties = %#v, want truncated=%v", name, i, run.Properties, truncated)
				}
				if len(run.Results) != tc.results[i] {
					t.Errorf("%s run %d results = %d, want %d", name, i, len(run.Results), tc.results[i])
				}
			}
		}
	}
}

func TestFindingSeveritySurvivesGuidanceAndSARIFReporting(t *testing.T) {
	levels := api.AllFindingLevelValues()
	if len(levels) == 0 {
		t.Fatal("no finding levels to report")
	}
	for _, level := range append(levels, "", "unrated_vendor_extension") {
		t.Run(string(level), func(t *testing.T) {
			finding := findingstest.Finding("rule", level, "finding", "a.go", 1)
			// Exercise the export boundary even for unnormalized producer data.
			finding.Level = level
			data, err := ExportSARIF([]api.SecurityFinding{finding}, false)
			if err != nil {
				t.Fatalf("export finding: %v", err)
			}
			report, err := sarif.FromBytes(data)
			if err != nil {
				t.Fatalf("read exported SARIF: %v", err)
			}
			if len(report.Runs) != 1 || len(report.Runs[0].Results) != 1 || len(report.Runs[0].Tool.Driver.Rules) != 1 {
				t.Fatalf("expected a single reported finding and rule for level %q", level)
			}
			result := report.Runs[0].Results[0]
			config := report.Runs[0].Tool.Driver.Rules[0].DefaultConfiguration
			if result.Level == nil || config == nil || config.Level != *result.Level {
				t.Fatal("result and rule default must carry the same severity")
			}
			guidance := scanfindings.LevelToGuidanceSeverity(level)
			switch level {
			case api.FindingLevelLow, api.FindingLevelInfo:
				if guidance != api.ScanGuidanceSeverityInfo {
					t.Fatalf("informational finding produced guidance %q", guidance)
				}
				if (*result.Level == "note" && level == api.FindingLevelLow) || (*result.Level == "none" && level == api.FindingLevelInfo) {
					return
				}
			case api.FindingLevelMedium:
				if guidance == api.ScanGuidanceSeverityWarning && *result.Level == "warning" {
					return
				}
			default:
				if guidance == api.ScanGuidanceSeverityError && *result.Level == "error" {
					return
				}
			}
			t.Errorf("finding %q produced guidance %q and SARIF %q", level, guidance, *result.Level)
		})
	}
}
