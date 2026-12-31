package scan

import (
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/internal/scan/findings/findingstest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Each declared filter sets exactly one request field, trimmed, and no two
// filters share a field.
func TestQueryStringFiltersSetOneFieldEach(t *testing.T) {
	seen := map[int]string{}
	for _, name := range QueryFilterNames() {
		var req QueryRequest
		req.SetStringFilters(func(arg string) string {
			if arg == name {
				return "  value  "
			}
			return ""
		})
		v := reflect.ValueOf(req)
		set := -1
		for i := range v.NumField() {
			if !v.Field(i).IsZero() {
				if set >= 0 {
					t.Fatalf("filter %q set more than one field", name)
				}
				set = i
				if got := v.Field(i).String(); got != "value" {
					t.Errorf("filter %q set %q, want trimmed value", name, got)
				}
			}
		}
		if set < 0 {
			t.Fatalf("filter %q set no field", name)
		}
		if other, dup := seen[set]; dup {
			t.Errorf("filters %q and %q set the same field", other, name)
		}
		seen[set] = name
	}

	store := authorityTestStore(t)
	root := t.TempDir()
	rec := authorityScan("qfilter-1", "assess-1", root, "snap-1", "sast", api.ScanTargetFull, nil)
	testutil.FailErr(t, "insert scan", store.Runs.Insert(t.Context(), rec, nil, ""))
	f1 := findingstest.Finding("rule.alpha", api.FindingLevelHigh, "alpha msg", "pkg/alpha.go", 10)
	f2 := findingstest.Finding("rule.beta", api.FindingLevelLow, "beta msg", "cmd/beta.go", 20)
	f2.Properties.Lycaon.Kind = api.FindingKindSecret
	done := completeNextScan(t, store, f1, f2)
	testutil.FailErr(t, "SaveIngest", store.Findings.SaveIngest(t.Context(), done.ID, evidence.Record{
		Artifacts: map[string]any{
			"findings":        []api.SecurityFinding{f1, f2},
			"findings_count":  2,
			"findings_stored": 2,
		},
	}))

	coord := newTestCoordinator(t, store, nil)
	for _, tc := range []struct {
		filterKey string
		filterVal string
		wantRule  string
	}{
		{"rule_id", "rule.alpha", "rule.alpha"},
		{"path", "cmd/beta.go", "rule.beta"},
		{"level", "high", "rule.alpha"},
		{"kind", string(api.FindingKindSecret), "rule.beta"},
	} {
		req := QueryRequest{ScanID: done.ID}
		req.SetStringFilters(func(arg string) string {
			if arg == tc.filterKey {
				return " " + tc.filterVal + " "
			}
			return ""
		})
		out, err := coord.Query(t.Context(), req)
		testutil.FailErr(t, "Query "+tc.filterKey, err)
		if out.TotalMatch != 1 || len(out.Findings) != 1 || out.Findings[0].RuleID != tc.wantRule {
			t.Fatalf("filter %s=%q: got %+v, want single %s", tc.filterKey, tc.filterVal, out.Findings, tc.wantRule)
		}
	}
}

func TestQuerySecurityFindingsAppliesScopeAndIntroducedSince(t *testing.T) {
	t0 := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Hour)
	findings := []api.SecurityFinding{
		{
			RuleID:    "rule.old",
			Level:     api.FindingLevelHigh,
			Locations: []api.SecurityFindingLocation{{URI: "pkg/old.go", StartLine: 1}},
			History:   &api.SecurityFindingHistory{IntroducedAt: t0},
		},
		{
			RuleID:    "rule.new.vis",
			Level:     api.FindingLevelHigh,
			Locations: []api.SecurityFindingLocation{{URI: "pkg/new.go", StartLine: 2}},
			History:   &api.SecurityFindingHistory{IntroducedAt: t1},
		},
		{
			RuleID:    "rule.new.hid",
			Level:     api.FindingLevelCritical,
			Locations: []api.SecurityFindingLocation{{URI: "secret/new.go", StartLine: 3}},
			History:   &api.SecurityFindingHistory{IntroducedAt: t1},
		},
	}
	guidance := []api.ScanGuidanceSummary{
		{RuleID: "rule.new.vis", File: "pkg/new.go", Line: 2, Code: "HINT_VIS"},
		{RuleID: "rule.new.hid", File: "secret/new.go", Line: 3, Code: "HINT_HID"},
	}
	scope := &scanfindings.InventoryScope{
		Restricted: true,
		Readable:   func(rel string) bool { return strings.HasPrefix(rel, "pkg/") },
	}
	resp, err := QuerySecurityFindings("scan-1", findings, guidance, QueryRequest{
		ScanID:          "scan-1",
		IntroducedSince: &t1,
		Scope:           scope,
	})
	if err != nil {
		t.Fatalf("QuerySecurityFindings: %v", err)
	}
	if resp.TotalMatch != 1 || len(resp.Findings) != 1 || resp.Findings[0].RuleID != "rule.new.vis" {
		t.Fatalf("scoped query findings = total:%d %+v, want [rule.new.vis]", resp.TotalMatch, resp.Findings)
	}
	if len(resp.Guidance) != 1 || resp.Guidance[0].Code != "HINT_VIS" {
		t.Fatalf("scoped query guidance = %+v, want [HINT_VIS]", resp.Guidance)
	}
}
