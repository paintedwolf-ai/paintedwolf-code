package inspector

import (
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/enumvalues"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestEvidenceAnchoredMatrix(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		rec    evidence.Record
		wantOK bool
	}{
		{
			name: "verify passed without artifacts",
			rec: evidence.Record{
				GateType:    string(evidence.GateTypeVerify),
				GateVerdict: string(evidence.GateVerdictPassed),
			},
			wantOK: false,
		},
		{
			name: "verify passed missing command",
			rec: evidence.Record{
				GateType:    string(evidence.GateTypeVerify),
				GateVerdict: string(evidence.GateVerdictPassed),
				Artifacts: map[string]any{
					"exit_code": 0,
				},
			},
			wantOK: false,
		},
		{
			name: "verify passed anchored",
			rec: evidence.Record{
				GateType:    string(evidence.GateTypeVerify),
				GateVerdict: string(evidence.GateVerdictPassed),
				Artifacts: map[string]any{
					"exit_code": 0,
					"command":   "go test ./...",
				},
			},
			wantOK: true,
		},
		{
			name: "test passed anchored",
			rec: evidence.Record{
				GateType:    string(evidence.GateTypeTest),
				GateVerdict: string(evidence.GateVerdictPassed),
				Artifacts: map[string]any{
					"exit_code": 0,
					"command":   "npm test",
				},
			},
			wantOK: true,
		},
		{
			name: "security passed without source_snapshot_id",
			rec: evidence.Record{
				GateType:    string(evidence.GateTypeSecurity),
				GateVerdict: string(evidence.GateVerdictPassed),
				Artifacts: map[string]any{
					"sarif_statistics":      map[string]any{"critical": 0},
					"coverage_status":       "complete",
					"execution_fingerprint": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
					"fingerprint_scheme":    api.ScanFingerprintScheme,
				},
			},
			wantOK: false,
		},
		{
			name: "security passed without sarif_statistics",
			rec: evidence.Record{
				GateType:    string(evidence.GateTypeSecurity),
				GateVerdict: string(evidence.GateVerdictPassed),
				Artifacts: map[string]any{
					"source_snapshot_id":    "snapshot-1",
					"coverage_status":       "complete",
					"execution_fingerprint": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
					"fingerprint_scheme":    api.ScanFingerprintScheme,
				},
			},
			wantOK: false,
		},
		{
			name: "security passed without coverage_status",
			rec: evidence.Record{
				GateType:    string(evidence.GateTypeSecurity),
				GateVerdict: string(evidence.GateVerdictPassed),
				Artifacts: map[string]any{
					"source_snapshot_id":    "snapshot-1",
					"sarif_statistics":      map[string]any{"critical": 0},
					"execution_fingerprint": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
					"fingerprint_scheme":    api.ScanFingerprintScheme,
				},
			},
			wantOK: false,
		},
		{
			name: "security passed without execution_fingerprint",
			rec: evidence.Record{
				GateType:    string(evidence.GateTypeSecurity),
				GateVerdict: string(evidence.GateVerdictPassed),
				Artifacts: map[string]any{
					"source_snapshot_id": "snapshot-1",
					"sarif_statistics":   map[string]any{"critical": 0},
					"coverage_status":    "complete",
					"fingerprint_scheme": api.ScanFingerprintScheme,
				},
			},
			wantOK: false,
		},
		{
			name: "security passed without fingerprint_scheme",
			rec: evidence.Record{
				GateType:    string(evidence.GateTypeSecurity),
				GateVerdict: string(evidence.GateVerdictPassed),
				Artifacts: map[string]any{
					"source_snapshot_id":    "snapshot-1",
					"sarif_statistics":      map[string]any{"critical": 0},
					"coverage_status":       "complete",
					"execution_fingerprint": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				},
			},
			wantOK: false,
		},
		{
			name: "security passed anchored",
			rec: evidence.Record{
				GateType:    string(evidence.GateTypeSecurity),
				GateVerdict: string(evidence.GateVerdictPassed),
				Artifacts: map[string]any{
					"source_snapshot_id":    "snapshot-1",
					"sarif_statistics":      map[string]any{"critical": 0},
					"coverage_status":       "complete",
					"execution_fingerprint": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
					"fingerprint_scheme":    api.ScanFingerprintScheme,
				},
			},
			wantOK: true,
		},
		{
			name: "security partial coverage cannot anchor",
			rec: evidence.Record{
				GateType:    string(evidence.GateTypeSecurity),
				GateVerdict: string(evidence.GateVerdictPassed),
				Artifacts: map[string]any{
					"source_snapshot_id":    "snapshot-1",
					"sarif_statistics":      map[string]any{"critical": 0},
					"coverage_status":       "partial",
					"execution_fingerprint": "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
					"fingerprint_scheme":    api.ScanFingerprintScheme,
				},
			},
			wantOK: false,
		},
		{
			name: "plan_review advisory",
			rec: evidence.Record{
				GateType:    string(evidence.GateTypePlanReview),
				GateVerdict: string(evidence.GateVerdictApproved),
			},
			wantOK: false,
		},
		{
			name: "plan_review_alt advisory",
			rec: evidence.Record{
				GateType:    string(evidence.GateTypePlanReviewAlt),
				GateVerdict: string(evidence.GateVerdictApproved),
			},
			wantOK: false,
		},
		{
			name: "failed verdict",
			rec: evidence.Record{
				GateType:    string(evidence.GateTypeVerify),
				GateVerdict: string(evidence.GateVerdictFailed),
				Artifacts: map[string]any{
					"exit_code": 1,
					"command":   "go test ./...",
				},
			},
			wantOK: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ok, reason := EvidenceAnchored(tc.rec)
			if ok != tc.wantOK {
				t.Fatalf("EvidenceAnchored() = %v reason=%q want %v", ok, reason, tc.wantOK)
			}
		})
	}
}

func TestEvidenceAnchoredReviewFamily(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		rec    evidence.Record
		wantOK bool
	}{
		{
			name: "survey_claims missing cited_evidence",
			rec: evidence.Record{
				GateType:    string(evidence.GateTypeSurveyClaims),
				GateVerdict: string(evidence.GateVerdictApproved),
				Artifacts: map[string]any{
					"claims": "1. SQLi",
				},
			},
			wantOK: false,
		},
		{
			name: "survey_claims anchored",
			rec: evidence.Record{
				GateType:    string(evidence.GateTypeSurveyClaims),
				GateVerdict: string(evidence.GateVerdictApproved),
				Artifacts: map[string]any{
					"claims": "1. SQLi",
					"cited_evidence": []any{
						map[string]any{"path": "auth.go", "line": 1, "excerpt": "query"},
					},
				},
			},
			wantOK: true,
		},
		{
			name: "survey_challenged anchored",
			rec: evidence.Record{
				GateType:    string(evidence.GateTypeSurveyChallenged),
				GateVerdict: string(evidence.GateVerdictApproved),
				Artifacts: map[string]any{
					"cited_evidence": []any{
						map[string]any{"path": "auth.go", "line": 1, "excerpt": "query"},
					},
				},
			},
			wantOK: true,
		},
		{
			name: "options_judge anchored",
			rec: evidence.Record{
				GateType:    string(evidence.GateTypeOptionsJudge),
				GateVerdict: string(evidence.GateVerdictApproved),
				Artifacts: map[string]any{
					"winner": "B",
					"cited_evidence": []any{
						map[string]any{"path": "plan.md", "line": 2, "excerpt": "option B"},
					},
				},
			},
			wantOK: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ok, reason := EvidenceAnchored(tc.rec)
			if ok != tc.wantOK {
				t.Fatalf("EvidenceAnchored() = %v reason=%q want %v", ok, reason, tc.wantOK)
			}
		})
	}
}

// Every declared gate type and verdict, plus unknown ones: a record is
// anchored only for a known non-advisory type with a passing verdict and the
// artifacts its anchor names.
func TestEvidenceAnchoredFollowsTheDeclaredGateFacts(t *testing.T) {
	t.Parallel()
	full := map[string]any{
		"exit_code": 0, "command": "go test ./...",
		"source_snapshot_id": "snap", "sarif_statistics": map[string]any{}, "coverage_status": "complete",
		"execution_fingerprint": "fp", "fingerprint_scheme": "scheme",
		evidence.CitedEvidenceArtifactKey: []any{map[string]any{"path": "a.go"}},
	}
	types := append(evidence.AllGateTypes(), "unknown_gate")
	verdicts, err := enumvalues.Of[evidence.GateVerdict]()
	testutil.FailErr(t, "enumerate gate verdicts", err)
	verdicts = append(verdicts, "unknown_verdict")
	for _, gate := range types {
		anchor, known := gate.Anchor()
		for _, verdict := range verdicts {
			for _, artifacts := range []map[string]any{nil, full} {
				rec := evidence.Record{GateType: string(gate), GateVerdict: string(verdict), Artifacts: artifacts}
				want := known && anchor != evidence.GateAnchorAdvisory && verdict.Passes() &&
					(anchor == evidence.GateAnchorVerdict || artifacts != nil)
				if got, reason := EvidenceAnchored(rec); got != want {
					t.Errorf("gate %q verdict %q artifacts %v: anchored %v (%s), want %v", gate, verdict, artifacts != nil, got, reason, want)
				}
			}
		}
		if _, hasAgent := evidence.GateRecommendedAgent(gate); hasAgent != known {
			t.Errorf("gate %q: recommended agent declared %v, anchor declared %v", gate, hasAgent, known)
		}
	}
}
