package access

import (
	"encoding/json"
	"strings"
	"testing"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestCallerScopeNarrowsAScan(t *testing.T) {
	folder := AuthorizedFolder{
		RootID:        "root-a",
		Incarnation:   "inc-1",
		CanonicalPath: "/repo/a",
		Inventory: scanfindings.InventoryScope{
			RootPath:   "/repo/a",
			Restricted: true,
			Readable:   func(p string) bool { return strings.HasPrefix(p, "pkg/") },
		},
	}
	scope := CallerScope{Enforced: true, ProjectID: "proj-a", Folders: []AuthorizedFolder{folder}}

	rec := api.CodeScan{
		ID:             "scan-1",
		CanonicalPath:  "/repo/a",
		Status:         api.CodeScanStatusComplete,
		CoverageStatus: api.ScanCoverageComplete,
		TargetPaths:    []string{"pkg/a.go", "secret/b.go"},
		DeletedPaths:   []string{"pkg/old.go", "secret/old.go"},
		FindingsCount:  2,
		FindingsStored: new(2),
		Findings: []api.SecurityFinding{
			{RuleID: "r.vis", Level: api.FindingLevelHigh, Locations: []api.SecurityFindingLocation{{URI: "pkg/a.go", StartLine: 1}}},
			{RuleID: "r.hid", Level: api.FindingLevelHigh, Locations: []api.SecurityFindingLocation{{URI: "secret/b.go", StartLine: 2}}},
		},
		Warnings: []api.ScanWarning{
			{File: "pkg/a.go", Kind: api.ScanWarningFilePartialParse, Message: "ok warn"},
			{File: "secret/b.go", Kind: api.ScanWarningFilePartialParse, Message: "hidden warn"},
		},
		Ignored: []api.ScanIgnoredFinding{
			{File: "pkg/a.go", RuleID: "r.ig1", Reason: "ok"},
			{File: "secret/b.go", RuleID: "r.ig2", Reason: "hidden"},
		},
		TopLocations: []api.BoardScanTopLocation{
			{URI: "pkg/a.go", StartLine: 1},
			{URI: "secret/b.go", StartLine: 2},
		},
		Guidance: []api.ScanGuidanceSummary{
			{Code: "G1", RuleID: "r.vis", File: "pkg/a.go", Message: "vis"},
			{Code: "G2", RuleID: "r.hid", File: "secret/b.go", Message: "hid"},
		},
		Result: json.RawMessage(`{"raw":true}`),
	}

	narrowed, counts, withheld := scope.NarrowScan(rec, folder)
	if !withheld || !counts.Known || narrowed.FindingsCount != 1 {
		t.Fatalf("NarrowScan unexpected: withheld=%v known=%v count=%d", withheld, counts.Known, narrowed.FindingsCount)
	}
	if len(narrowed.TargetPaths) != 1 || len(narrowed.DeletedPaths) != 1 || len(narrowed.Warnings) != 1 ||
		len(narrowed.Ignored) != 1 || len(narrowed.TopLocations) != 1 || len(narrowed.Guidance) != 1 || narrowed.Result != nil {
		t.Fatalf("NarrowScan failed to filter fields: %+v", narrowed)
	}

	// Restricted pruned scan leaves counts unknown and clears summary counts,
	// without claiming work is outside scope when no paths are outside scope.
	pruned := api.CodeScan{
		ID:             "scan-pruned",
		CanonicalPath:  "/repo/a",
		Status:         api.CodeScanStatusComplete,
		CoverageStatus: api.ScanCoverageComplete,
		DetailPrunedAt: "2026-04-02T00:00:00Z",
		FindingsCount:  2,
		FindingsStored: new(2),
		Result:         json.RawMessage(`{"raw":true}`),
	}
	narrowedPruned, pCounts, pWithheld := scope.NarrowScan(pruned, folder)
	if pWithheld || pCounts.Known || !pCounts.Unchecked || narrowedPruned.FindingsCount != 0 || narrowedPruned.CoverageStatus != "" || narrowedPruned.Result != nil {
		t.Fatalf("restricted pruned scan mismatch: withheld=%v known=%v unchecked=%v rec=%+v", pWithheld, pCounts.Known, pCounts.Unchecked, narrowedPruned)
	}

	// A pass without frozen roots matches by folder path.
	scoped, omitted, _ := scope.ScopeFullPass(scanbase.FullPass{
		ID: "pass", CanonicalPath: "/repo/a",
		Members: []scanbase.FullPassMember{{CanonicalPath: "/repo/a", ScannerID: "first"}, {CanonicalPath: "/repo/other", ScannerID: "second"}},
	})
	if !omitted || len(scoped.Members) != 1 || scoped.Members[0].ScannerID != "first" {
		t.Fatalf("a pass keeps %+v, omitted %v", scoped.Members, omitted)
	}
}
