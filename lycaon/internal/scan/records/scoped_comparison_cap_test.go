package records_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	scanrecords "github.com/lycaon/lycaon/internal/scan/records"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestScanComparisonScopedCapExcludesHiddenFindings(t *testing.T) {
	capLimit := scancfg.DefaultAgentBudget().MaxGuidanceFindings
	if capLimit <= 0 {
		t.Fatalf("unexpected MaxGuidanceFindings = %d", capLimit)
	}

	hiddenCount := capLimit + 5
	newFindings := make([]api.SecurityFinding, 0, hiddenCount+1)
	for i := range hiddenCount {
		newFindings = append(newFindings, api.SecurityFinding{
			RuleID:       "rule.hidden.high",
			Level:        api.FindingLevelHigh,
			Message:      fmt.Sprintf("hidden high %d", i),
			Locations:    []api.SecurityFindingLocation{{URI: fmt.Sprintf("secret/h%d.go", i), StartLine: i + 1}},
			Fingerprints: api.SecurityFindingFingerprints{Primary: fmt.Sprintf("fp-hidden-%d", i)},
		})
	}
	visibleFinding := api.SecurityFinding{
		RuleID:       "rule.visible.low",
		Level:        api.FindingLevelLow,
		Message:      "visible low finding",
		Locations:    []api.SecurityFindingLocation{{URI: "public/app.go", StartLine: 42}},
		Fingerprints: api.SecurityFindingFingerprints{Primary: "fp-visible-low"},
	}
	newFindings = append(newFindings, visibleFinding)

	oldScan := answerScan("scan-old", "pass-old", "opengrep")
	oldScan.Findings = nil
	oldScan.FindingsCount = 0
	oldScan.FindingsStored = new(0)
	oldScan.FindingsByLevel = nil

	newScan := answerScan("scan-new", "pass-new", "opengrep", newFindings...)

	provider := answerProvider(
		[]api.CodeScan{oldScan, newScan},
		answerPass{id: "pass-old", state: "settled", wanted: []string{"opengrep"}, scans: []api.CodeScan{oldScan}},
		answerPass{id: "pass-new", state: "settled", wanted: []string{"opengrep"}, scans: []api.CodeScan{newScan}},
	)
	provider.Coordinator.(*stubCoordinator).compareResp["scan-old->scan-new"] = scanbase.BuildComparison(
		"scan-old", "scan-new", oldScan.Findings, newScan.Findings,
	)
	for i := range provider.Passes.(*stubPassStore).passes {
		provider.Passes.(*stubPassStore).passes[i].Complete = true
	}

	runQuery := func(t *testing.T, scopeFn scanrecords.Readable) ([]recordrelations.ScanComparisonRow, []recordrelations.Incomplete) {
		t.Helper()
		readers := answerReaders(provider, scopeFn)
		rows, incomplete, err := readers.ScanComparison(t.Context(), recordrelations.Request{
			Columns: map[string]bool{
				"change_kind": true,
				"fingerprint": true,
				"severity":    true,
				"path":        true,
				"withheld":    true,
			},
			Equal: map[string]any{
				"new_scan_id": "scan-new",
				"old_scan_id": "scan-old",
			},
		})
		testutil.FailErr(t, "ScanComparison", err)
		return rows, incomplete
	}

	t.Run("limited_scope_keeps_visible_low_finding_without_budget_gap", func(t *testing.T) {
		rows, incomplete := runQuery(t, func(context.Context) (scanfindings.PathScope, error) {
			return scanfindings.PathScope{
				Readable:   func(rel string) bool { return strings.HasPrefix(rel, "public/") },
				Restricted: true,
			}, nil
		})
		if len(rows) != 1 || rows[0].Fingerprint != "fp-visible-low" || rows[0].ChangeKind != "new" {
			t.Fatalf("scoped comparison rows = %+v, want only fp-visible-low", rows)
		}
		if rows[0].Withheld != 1 {
			t.Fatalf("scoped comparison row withheld = %d, want 1", rows[0].Withheld)
		}
		for _, gap := range incomplete {
			if gap.Reason == recordrelations.ReasonBudget {
				t.Fatalf("scoped comparison unexpectedly reported budget gap when visible rows fit: %+v", incomplete)
			}
		}
	})

	t.Run("unlimited_scope_keeps_whole_scan_cap_and_budget_gap", func(t *testing.T) {
		rows, incomplete := runQuery(t, func(context.Context) (scanfindings.PathScope, error) {
			return scanfindings.PathScope{Readable: nil, Restricted: false}, nil
		})
		if len(rows) != capLimit {
			t.Fatalf("unlimited comparison rows = %d, want cap %d", len(rows), capLimit)
		}
		hasBudget := false
		for _, gap := range incomplete {
			if gap.Reason == recordrelations.ReasonBudget {
				hasBudget = true
			}
		}
		if !hasBudget {
			t.Fatalf("unlimited comparison missing budget gap for %d findings (cap %d): %+v", len(newFindings), capLimit, incomplete)
		}
	})
}
