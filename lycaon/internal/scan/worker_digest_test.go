package scan

import (
	"context"
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type stubScanLister struct {
	scans []api.CodeScan
	err   error
}

func (s stubScanLister) List(_ context.Context, _ []string, _ int) ([]api.CodeScan, error) {
	return s.scans, s.err
}

func TestWorkerScanDigestComplete(t *testing.T) {
	now := time.Date(2026, 6, 6, 12, 0, 0, 0, time.UTC)
	completed := now.Add(-4 * time.Minute)
	lines, err := WorkerScanDigest(context.Background(), stubScanLister{scans: []api.CodeScan{{
		ID:            "scan-1",
		Status:        api.CodeScanStatusComplete,
		Categories:    []api.ScanCategory{api.ScanCategorySecurity},
		FindingsCount: 3,
		CompletedAt:   &completed,
		TopLocations: []api.BoardScanTopLocation{
			{URI: "internal/auth/token.go", StartLine: 1},
			{URI: "internal/auth/token.go", StartLine: 2},
			{URI: "lycaon-den/src/api/client.ts", StartLine: 1},
		},
	}}}, "/proj")
	testutil.FailErr(t, "read ambient scan", err)
	var digest struct {
		Summary api.BoardScanSummary `json:"summary"`
		IDs     []string             `json:"scan_ids"`
		Paths   []string             `json:"sample_paths"`
	}
	testutil.FailErr(t, "read scan facts", json.Unmarshal([]byte(lines[0]), &digest))
	if digest.Summary.FindingsCount != 3 || !slices.Equal(digest.IDs, []string{"scan-1"}) ||
		!slices.Equal(digest.Paths, []string{"internal/auth/token.go", "lycaon-den/src/api/client.ts"}) {
		t.Fatalf("scan evidence = %+v", digest)
	}
}

func TestWorkerScanDigestNilWithoutScans(t *testing.T) {
	lines, err := WorkerScanDigest(context.Background(), stubScanLister{}, "/proj")
	testutil.FailErr(t, "read empty inventory", err)
	if lines != nil {
		t.Fatalf("expected nil digest without scan data, got %v", lines)
	}
}
