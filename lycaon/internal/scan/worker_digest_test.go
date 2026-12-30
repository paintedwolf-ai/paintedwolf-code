package scan

import (
	"context"
	"strings"
	"testing"
	"time"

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
	lines := WorkerScanDigest(context.Background(), stubScanLister{scans: []api.CodeScan{{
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
	}}}, "/proj", now)
	if len(lines) == 0 {
		t.Fatal("expected scan digest lines")
	}
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "scan_id: scan-1") {
		t.Fatalf("digest = %q", joined)
	}
	if !strings.Contains(joined, "internal/auth/token.go") {
		t.Fatalf("digest missing sample path: %q", joined)
	}
}

func TestWorkerScanDigestNilWithoutScans(t *testing.T) {
	lines := WorkerScanDigest(context.Background(), stubScanLister{}, "/proj", time.Now())
	if lines != nil {
		t.Fatalf("expected nil digest without scan data, got %v", lines)
	}
}

type stubWorkflowScanLister struct {
	scans []api.CodeScan
	err   error
}

func (s stubWorkflowScanLister) ListByWorkflowRunID(_ context.Context, _ string) ([]api.CodeScan, error) {
	return s.scans, s.err
}

func TestWorkflowWorkerScanDigestFailedWithFindingsIsNotUsable(t *testing.T) {
	lines, err := WorkflowWorkerScanDigest(context.Background(), stubWorkflowScanLister{scans: []api.CodeScan{{
		ID:             "scan-failed",
		ScannerID:      "opengrep",
		Status:         api.CodeScanStatusFailed,
		FindingsCount:  5,
		FindingsStored: new(5),
		Error:          "scanner exited 2",
	}}}, "wf-1")
	if err != nil {
		t.Fatalf("WorkflowWorkerScanDigest unexpected err: %v", err)
	}
	joined := strings.Join(lines, "\n")
	if strings.Contains(joined, "scan_query(scan_id: scan-failed)") {
		t.Fatalf("failed scan must not be offered as usable for scan_query: %q", joined)
	}
	if !strings.Contains(joined, "do not call scan_query on failed or canceled scans") {
		t.Fatalf("expected explicit guidance not to query failed scans: %q", joined)
	}
}
