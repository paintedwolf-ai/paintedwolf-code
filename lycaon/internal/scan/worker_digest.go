package scan

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

const (
	workerScanDigestMaxLines = 12
	workerScanDigestMaxPaths = 8
)

// ScanLister returns recent scans for canonical paths.
type ScanLister interface {
	List(ctx context.Context, canonicalPaths []string, limit int) ([]api.CodeScan, error)
}

// WorkerScanLister loads ambient and workflow-bound scan evidence.
type WorkerScanLister interface {
	ScanLister
	WorkflowRunScanLister
}

// WorkerScanDigest builds bounded ambient scan context.
func WorkerScanDigest(ctx context.Context, list ScanLister, projectDir string) ([]string, error) {
	if list == nil || strings.TrimSpace(projectDir) == "" {
		return nil, nil
	}
	scans, err := list.List(ctx, []string{projectDir}, 1)
	if err != nil || len(scans) == 0 {
		return nil, err
	}
	s := scans[0]
	summary := &api.BoardScanSummary{
		AssessmentID:     s.AssessmentID,
		SourceSnapshotID: s.SourceSnapshotID,
		ScannerCount:     1,
		Status:           s.Status,
		CoverageStatus:   s.CoverageStatus,
		WarningSummary:   s.WarningSummary,
		Categories:       s.Categories,
		FindingsCount:    s.FindingsCount,
		Error:            strings.TrimSpace(s.Error),
		Trigger:          s.Trigger,
		CreatedAt:        s.CreatedAt,
		CompletedAt:      s.CompletedAt,
		StartedAt:        s.StartedAt,
		LongRunning:      s.LongRunning,
	}
	ApplyBoardRollup(summary, &s)
	locations := summary.TopLocations
	summary.TopLocations = nil
	digest := struct {
		Summary *api.BoardScanSummary `json:"summary"`
		IDs     []string              `json:"scan_ids,omitempty"`
		Paths   []string              `json:"sample_paths,omitempty"`
	}{Summary: summary}
	if QueryableStatus(s.Status) {
		digest.IDs = []string{s.ID}
		digest.Paths = uniqueScanPaths(locations, workerScanDigestMaxPaths)
	}
	data, err := literaljson.Marshal(digest)
	if err != nil {
		return nil, fmt.Errorf("encode scan evidence: %w", err)
	}
	return []string{string(data)}, nil
}

// WorkflowWorkerScanDigest builds bounded run-bound scan context.
func WorkflowWorkerScanDigest(ctx context.Context, list WorkflowRunScanLister, workflowRunID string) ([]string, error) {
	workflowRunID = strings.TrimSpace(workflowRunID)
	if list == nil || workflowRunID == "" {
		return nil, fmt.Errorf("workflow scan ledger and run id required")
	}
	scans, err := list.ListByWorkflowRunID(ctx, workflowRunID)
	if err != nil {
		return nil, fmt.Errorf("list scans for workflow run %s: %w", workflowRunID, err)
	}
	type row struct {
		ID              string                 `json:"scan_id"`
		Status          api.CodeScanStatus     `json:"execution_status"`
		Coverage        api.ScanCoverageStatus `json:"coverage_status"`
		ResultAvailable bool                   `json:"result_available"`
		Findings        int                    `json:"findings_count"`
	}
	digest := struct {
		WorkflowRunID string   `json:"workflow_run_id"`
		Bound         []string `json:"bound_scan_ids"`
		Queryable     []string `json:"scan_ids,omitempty"`
		Scans         []row    `json:"scans,omitempty"`
		Omitted       int      `json:"omitted_scans,omitempty"`
	}{
		WorkflowRunID: workflowRunID,
		Bound:         make([]string, 0, len(scans)),
	}
	for _, scan := range scans {
		digest.Bound = append(digest.Bound, scan.ID)
		available := QueryableStatus(scan.Status)
		if available {
			digest.Queryable = append(digest.Queryable, scan.ID)
		}
		if len(digest.Scans) < workerScanDigestMaxLines {
			digest.Scans = append(digest.Scans, row{scan.ID, scan.Status, scan.CoverageStatus, available, scan.FindingsCount})
		} else {
			digest.Omitted++
		}
	}
	data, err := literaljson.Marshal(digest)
	if err != nil {
		return nil, fmt.Errorf("encode workflow scan evidence: %w", err)
	}
	return []string{string(data)}, nil
}

func uniqueScanPaths(locations []api.BoardScanTopLocation, max int) []string {
	if max <= 0 {
		return nil
	}
	seen := map[string]struct{}{}
	out := make([]string, 0, max)
	for _, location := range locations {
		p := location.URI
		if p == "" {
			continue
		}
		if _, ok := seen[p]; ok {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
		if len(out) >= max {
			break
		}
	}
	return out
}
