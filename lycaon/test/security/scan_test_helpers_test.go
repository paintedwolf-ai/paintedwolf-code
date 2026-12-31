package security

import (
	"testing"

	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestCheckScanFindingsRequiresMatchingRow(t *testing.T) {
	// A non-zero findings count without any returned finding rows must fail
	// when a specific file is required.
	emptyRows := wire.CodeScan{
		Status:            wire.CodeScanStatusComplete,
		ScanFindingCounts: wire.ScanFindingCounts{FindingsCount: 2},
	}
	if err := checkScanFindings(emptyRows, "vuln.go", 1); err == nil {
		t.Fatal("checkScanFindings accepted empty Findings when wantFile was required")
	}

	// Returned rows that do not mention the required file must also fail.
	otherFile := wire.CodeScan{
		Status:            wire.CodeScanStatusComplete,
		ScanFindingCounts: wire.ScanFindingCounts{FindingsCount: 1},
		ScanDetails: wire.ScanDetails{Findings: []wire.SecurityFinding{{
			Locations: []wire.SecurityFindingLocation{{URI: "other.go"}},
		}}},
	}
	if err := checkScanFindings(otherFile, "vuln.go", 1); err == nil {
		t.Fatal("checkScanFindings accepted Findings without matching file")
	}

	// A matching finding row passes.
	matching := wire.CodeScan{
		Status:            wire.CodeScanStatusComplete,
		ScanFindingCounts: wire.ScanFindingCounts{FindingsCount: 1},
		ScanDetails: wire.ScanDetails{Findings: []wire.SecurityFinding{{
			Locations: []wire.SecurityFindingLocation{{URI: "pkg/vuln.go"}},
		}}},
	}
	if err := checkScanFindings(matching, "vuln.go", 1); err != nil {
		t.Fatalf("checkScanFindings rejected matching finding row: %v", err)
	}
}
