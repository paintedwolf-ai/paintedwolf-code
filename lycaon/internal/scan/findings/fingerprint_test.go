package findings_test

import (
	"testing"

	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPrimaryFingerprintStable(t *testing.T) {
	// Independent compatibility vector for sha256("opengrep|sast|opengrep:test|src/a.go|10|")[:16].
	const wantVector = "e0d0afe51e3d4105"

	baseOpts := scanfindings.FindingBuildOpts{
		DriverID: "opengrep",
		RuleID:   "opengrep:test",
		Level:    api.FindingLevelHigh,
		Message:  "msg",
		Kind:     api.FindingKindSAST,
		Locations: []api.SecurityFindingLocation{{
			URI:       "src/a.go",
			StartLine: 10,
		}},
	}
	base := scanfindings.BuildSecurityFinding(baseOpts)
	if base.Fingerprints.Primary != wantVector {
		t.Fatalf("primary = %q want %q", base.Fingerprints.Primary, wantVector)
	}

	// Non-contributing fields must not alter the primary fingerprint.
	nonContrib := baseOpts
	nonContrib.Message = "different wording"
	nonContrib.Level = api.FindingLevelLow
	if got := scanfindings.BuildSecurityFinding(nonContrib).Fingerprints.Primary; got != wantVector {
		t.Fatalf("non-contributing change altered primary: got %q want %q", got, wantVector)
	}

	// Each contributing dimension must alter the primary fingerprint.
	mutations := []struct {
		name   string
		mutate func(*scanfindings.FindingBuildOpts)
	}{
		{"driver_id", func(o *scanfindings.FindingBuildOpts) { o.DriverID = "semgrep" }},
		{"kind", func(o *scanfindings.FindingBuildOpts) { o.Kind = api.FindingKindSecret }},
		{"rule_id", func(o *scanfindings.FindingBuildOpts) { o.RuleID = "opengrep:other" }},
		{"uri", func(o *scanfindings.FindingBuildOpts) {
			o.Locations = []api.SecurityFindingLocation{{URI: "src/b.go", StartLine: 10}}
		}},
		{"start_line", func(o *scanfindings.FindingBuildOpts) {
			o.Locations = []api.SecurityFindingLocation{{URI: "src/a.go", StartLine: 11}}
		}},
		{"osv_id", func(o *scanfindings.FindingBuildOpts) {
			o.Advisory = &api.AdvisoryRef{OSVID: "CVE-2026-0001"}
		}},
	}
	for _, tc := range mutations {
		opts := baseOpts
		tc.mutate(&opts)
		if got := scanfindings.BuildSecurityFinding(opts).Fingerprints.Primary; got == wantVector {
			t.Fatalf("changing %s did not change primary fingerprint (%q)", tc.name, got)
		}
	}
}

func TestSeverityEnrichmentNeverChangesPrimaryFingerprint(t *testing.T) {
	build := func(ruleID string, level api.FindingLevel) api.SecurityFinding {
		return scanfindings.BuildSecurityFinding(scanfindings.FindingBuildOpts{
			DriverID: "semgrep-custom", RuleID: ruleID, Level: level, Kind: api.FindingKindSAST,
			Locations: []api.SecurityFindingLocation{{URI: "pkg/auth.go", StartLine: 42}},
		})
	}
	// CVE-2026-33810 is in the bundled catalog; CVE-2099-12345 is not.
	for _, ruleID := range []string{"rules.security.CVE-2026-33810.exploit", "rules.security.CVE-2099-12345.exploit"} {
		unrated, rated := build(ruleID, api.FindingLevelUnknown), build(ruleID, api.FindingLevelMedium)
		if unrated.Fingerprints.Primary != rated.Fingerprints.Primary {
			t.Fatalf("%s: enrichment changed identity: %s vs %s", ruleID, unrated.Fingerprints.Primary, rated.Fingerprints.Primary)
		}
		refreshed := unrated
		scanfindings.RefreshFingerprint(&refreshed)
		if refreshed.Fingerprints.Primary != unrated.Fingerprints.Primary {
			t.Fatalf("%s: refreshed identity differs after enrichment", ruleID)
		}
	}
	if resolved := build("rules.security.CVE-2026-33810.exploit", api.FindingLevelUnknown); resolved.Level != api.FindingLevelCritical {
		t.Fatalf("catalog did not rate the finding: %s", resolved.Level)
	}
}
