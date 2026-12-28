package findings_test

import (
	"testing"

	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPrimaryFingerprintStable(t *testing.T) {
	baseOpts := func() scanfindings.FindingBuildOpts {
		return scanfindings.FindingBuildOpts{
			DriverID: "opengrep",
			RuleID:   "opengrep:test",
			Level:    api.FindingLevelHigh,
			Message:  "msg",
			Kind:     api.FindingKindSAST,
			Locations: []api.SecurityFindingLocation{{
				URI:       "src/a.go",
				StartLine: 10,
				EndLine:   12,
			}},
		}
	}

	// Independent compatibility vector: sha256("opengrep|sast|opengrep:test|src/a.go|10|")[:16].
	const wantSAST = "e0d0afe51e3d4105"
	base := scanfindings.BuildSecurityFinding(baseOpts())
	if base.Fingerprints.Primary != wantSAST {
		t.Fatalf("primary = %q, want documented compatibility vector %q", base.Fingerprints.Primary, wantSAST)
	}

	// Independent advisory compatibility vector: sha256("osv|dependency|OSV-2026-0001|go.mod|12|GHSA-1234-5678-9012")[:16].
	const wantAdvisory = "5f7697b2b340815e"
	adv := scanfindings.BuildSecurityFinding(scanfindings.FindingBuildOpts{
		DriverID: "osv",
		RuleID:   "OSV-2026-0001",
		Level:    api.FindingLevelHigh,
		Message:  "advisory",
		Kind:     api.FindingKindDependency,
		Advisory: &api.AdvisoryEvidence{OSVID: "GHSA-1234-5678-9012"},
		Locations: []api.SecurityFindingLocation{{
			URI:       "go.mod",
			StartLine: 12,
		}},
	})
	if adv.Fingerprints.Primary != wantAdvisory {
		t.Fatalf("advisory primary = %q, want documented compatibility vector %q", adv.Fingerprints.Primary, wantAdvisory)
	}

	// Changing each contributing dimension must change the fingerprint.
	contributingMutations := map[string]func(*scanfindings.FindingBuildOpts){
		"driver_id":  func(o *scanfindings.FindingBuildOpts) { o.DriverID = "semgrep" },
		"kind":       func(o *scanfindings.FindingBuildOpts) { o.Kind = api.FindingKindSecret },
		"rule_id":    func(o *scanfindings.FindingBuildOpts) { o.RuleID = "opengrep:other" },
		"uri":        func(o *scanfindings.FindingBuildOpts) { o.Locations[0].URI = "src/b.go" },
		"start_line": func(o *scanfindings.FindingBuildOpts) { o.Locations[0].StartLine = 11 },
		"osv_id":     func(o *scanfindings.FindingBuildOpts) { o.Advisory = &api.AdvisoryEvidence{OSVID: "GHSA-9999-0000-1111"} },
	}
	for dim, mutate := range contributingMutations {
		opts := baseOpts()
		mutate(&opts)
		got := scanfindings.BuildSecurityFinding(opts).Fingerprints.Primary
		if got == wantSAST {
			t.Errorf("mutating contributing dimension %s did not change primary fingerprint %q", dim, got)
		}
	}

	// Changing non-contributing fields must preserve the exact fingerprint.
	nonContributing := baseOpts()
	nonContributing.Message = "different prose"
	nonContributing.Level = api.FindingLevelLow
	nonContributing.Locations[0].EndLine = 99
	if got := scanfindings.BuildSecurityFinding(nonContributing).Fingerprints.Primary; got != wantSAST {
		t.Fatalf("mutating non-contributing fields changed primary fingerprint: got %q, want %q", got, wantSAST)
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
