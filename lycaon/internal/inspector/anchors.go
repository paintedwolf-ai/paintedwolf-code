package inspector

import (
	"strings"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/pkg/api"
)

// EvidenceAnchored reports whether record verdict and artifacts satisfy gate policy.
func EvidenceAnchored(rec evidence.Record) (bool, string) {
	anchor, known := rec.TypedGateType().Anchor()
	if !known {
		return false, "unknown gate type"
	}
	if anchor == evidence.GateAnchorAdvisory {
		return false, "advisory evidence type"
	}
	if !rec.TypedGateVerdict().Passes() {
		return false, "verdict not passing"
	}
	switch anchor {
	case evidence.GateAnchorCommandRun:
		if rec.Artifacts == nil {
			return false, "missing artifacts"
		}
		if _, ok := rec.Artifacts["exit_code"]; !ok {
			return false, "missing exit_code anchor"
		}
		if cmd, _ := rec.Artifacts["command"].(string); strings.TrimSpace(cmd) == "" {
			return false, "missing command anchor"
		}
	case evidence.GateAnchorSecurityScan:
		return securityScanAnchored(rec.Artifacts)
	case evidence.GateAnchorCitedEvidence:
		if !hasNonEmptyCitedEvidence(rec.Artifacts) {
			return false, "missing cited_evidence anchor"
		}
	case evidence.GateAnchorVerdict, evidence.GateAnchorAdvisory:
	}
	return true, ""
}

func securityScanAnchored(artifacts map[string]any) (bool, string) {
	if artifacts == nil {
		return false, "missing artifacts"
	}
	if snapshotID, _ := artifacts["source_snapshot_id"].(string); strings.TrimSpace(snapshotID) == "" {
		return false, "missing source_snapshot_id anchor"
	}
	if _, ok := artifacts["sarif_statistics"]; !ok {
		return false, "missing sarif_statistics anchor"
	}
	coverage, _ := artifacts["coverage_status"].(string)
	if strings.TrimSpace(coverage) == "" {
		return false, "missing coverage_status anchor"
	}
	if api.ScanCoverageStatus(coverage) != api.ScanCoverageComplete {
		return false, "security scan coverage is " + coverage
	}
	if fingerprint, _ := artifacts["execution_fingerprint"].(string); strings.TrimSpace(fingerprint) == "" {
		return false, "missing execution_fingerprint anchor"
	}
	if scheme, _ := artifacts["fingerprint_scheme"].(string); strings.TrimSpace(scheme) == "" {
		return false, "missing fingerprint_scheme anchor"
	}
	return true, ""
}

func hasNonEmptyCitedEvidence(artifacts map[string]any) bool {
	if artifacts == nil {
		return false
	}
	raw, ok := artifacts[evidence.CitedEvidenceArtifactKey]
	if !ok || raw == nil {
		return false
	}
	switch v := raw.(type) {
	case []any:
		return len(v) > 0
	case []map[string]any:
		return len(v) > 0
	default:
		return false
	}
}

// SecurityEvidenceMatchesSnapshot validates the evidence source identity.
func SecurityEvidenceMatchesSnapshot(rec evidence.Record, sourceSnapshotID string) (bool, string) {
	ok, reason := EvidenceAnchored(rec)
	if !ok {
		return false, reason
	}
	if rec.TypedGateType() != evidence.GateTypeSecurity {
		return false, "not security evidence"
	}
	got, _ := rec.Artifacts["source_snapshot_id"].(string)
	if strings.TrimSpace(sourceSnapshotID) != "" && strings.TrimSpace(got) != strings.TrimSpace(sourceSnapshotID) {
		return false, "source snapshot stale"
	}
	return true, ""
}
