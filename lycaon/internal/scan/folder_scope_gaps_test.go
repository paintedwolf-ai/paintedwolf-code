package scan

import (
	"testing"
	"time"

	"github.com/lycaon/lycaon/pkg/api"
)

func TestUnrecoveredScansAndMovedFilesStayScopedToFolder(t *testing.T) {
	t0 := time.Date(2026, 12, 26, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)
	t2 := t1.Add(time.Minute)

	for _, order := range []struct {
		name      string
		failedDir string
		otherDir  string
	}{
		{name: "folder_a_then_b", failedDir: "/repo/a", otherDir: "/repo/b"},
		{name: "folder_b_then_a", failedDir: "/repo/b", otherDir: "/repo/a"},
	} {
		t.Run(order.name, func(t *testing.T) {
			failedA := api.CodeScan{
				ID: "fail-a", CanonicalPath: order.failedDir, ScannerID: "lycaon-sast",
				Status: api.CodeScanStatusFailed, CreatedAt: t0,
			}
			completeB := api.CodeScan{
				ID: "ok-b", CanonicalPath: order.otherDir, ScannerID: "lycaon-sast",
				Status: api.CodeScanStatusComplete, CoverageStatus: api.ScanCoverageComplete, CreatedAt: t1,
			}
			completeA := api.CodeScan{
				ID: "ok-a", CanonicalPath: order.failedDir, ScannerID: "lycaon-sast",
				Status: api.CodeScanStatusComplete, CoverageStatus: api.ScanCoverageComplete, CreatedAt: t2,
			}

			// A later complete scan of folder B must not clear folder A's failure.
			if got := UnrecoveredScans([]api.CodeScan{failedA, completeB}); len(got) != 1 || got[0].ID != failedA.ID {
				t.Fatalf("UnrecoveredScans([failedA, completeB]) = %+v, want [fail-a]", got)
			}
			if got := UnrecoveredScans([]api.CodeScan{completeB, failedA}); len(got) != 1 || got[0].ID != failedA.ID {
				t.Fatalf("UnrecoveredScans([completeB, failedA]) = %+v, want [fail-a]", got)
			}
			// A later complete scan of folder A itself clears folder A's failure.
			if got := UnrecoveredScans([]api.CodeScan{failedA, completeB, completeA}); len(got) != 0 {
				t.Fatalf("UnrecoveredScans([failedA, completeB, completeA]) = %+v, want empty", got)
			}

			// Moved-file gap on folder A must stay open when folder B completes afterward.
			movedA := api.CodeScan{
				ID: "moved-a", CanonicalPath: order.failedDir, ScannerID: "lycaon-sast",
				Status: api.CodeScanStatusComplete, CoverageStatus: api.ScanCoveragePartial, CreatedAt: t0,
				ScanDetails: api.ScanDetails{Warnings: []api.ScanWarning{{Kind: api.ScanWarningSourceMoved, File: "main.go"}}},
			}
			gaps := RunCoverageGaps([]api.CodeScan{movedA, completeB})
			if !gaps[0].Open() || len(gaps[0].Moved) != 1 || gaps[0].Moved[0] != "main.go" {
				t.Fatalf("RunCoverageGaps([movedA, completeB])[0] = %+v, want open gap on main.go", gaps[0])
			}
			if ClosesMovedFiles([]api.CodeScan{movedA}, completeB) {
				t.Fatal("ClosesMovedFiles accepted complete scan from a different folder")
			}
			if !ClosesMovedFiles([]api.CodeScan{movedA}, completeA) {
				t.Fatal("ClosesMovedFiles rejected complete scan from the same folder")
			}
		})
	}
}
