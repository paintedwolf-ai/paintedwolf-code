package scan

import (
	"context"
	"fmt"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// WorkflowAdvisoryInventory supplies run-bound scanner data independently of
// coordinator-selected claims. The query cursor exposes the rest of a large set.
// passes names the folder of each group.
func WorkflowAdvisoryInventory(ctx context.Context, ledger WorkflowRunScanLister, passes *FullPassStore, runID string) (string, error) {
	if ledger == nil {
		return "", fmt.Errorf("scan inventory unavailable")
	}
	scans, err := ledger.ListByWorkflowRunID(ctx, runID)
	if err != nil {
		return "", err
	}
	var ids []string
	var complete []api.CodeScan
	var records []*api.CodeScan
	for i, s := range scans {
		if s.Status != api.CodeScanStatusComplete {
			continue
		}
		ids = append(ids, s.ID)
		complete = append(complete, s)
		records = append(records, &scans[i])
	}
	findings := scanfindings.InventoryFindings(complete)
	for i, folder := range findings {
		findings[i].Findings = FilterFindings(folder.Findings, QueryRequest{Kind: string(api.FindingKindSCA)})
	}
	rootIDs, err := ScanFolderRootIDs(ctx, passes, records)
	if err != nil {
		return "", err
	}
	groups := scanfindings.GroupFindings(findings, 3)
	total := len(groups)
	var next *int
	if total > 50 {
		offset := 50
		next = &offset
		groups = groups[:50]
	}
	for i := range groups {
		groups[i].RootID = rootIDs.For(groups[i].Folder)
	}
	data, err := literaljson.Marshal(struct {
		ScanIDs     []string                    `json:"scan_ids"`
		Kind        string                      `json:"kind"`
		View        string                      `json:"view"`
		Groups      []scanfindings.FindingGroup `json:"groups"`
		TotalGroups int                         `json:"total_groups"`
		NextOffset  *int                        `json:"next_offset,omitempty"`
	}{ids, "sca", "groups", groups, total, next})
	if err != nil {
		return "", err
	}
	return string(data), nil
}
