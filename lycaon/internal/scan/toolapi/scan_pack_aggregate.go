package toolapi

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// ScanPackGuidance is a guidance summary tagged with its project folder root_id.
type ScanPackGuidance struct {
	api.ScanGuidanceSummary
	RootID string `json:"root_id,omitempty"`
}

// ScanPackFinding is a security finding tagged with its project folder root_id.
type ScanPackFinding struct {
	api.SecurityFinding
	RootID string `json:"root_id,omitempty"`
}

func (f ScanPackFinding) MarshalJSON() ([]byte, error) {
	raw, err := f.SecurityFinding.MarshalJSON()
	if err != nil || f.RootID == "" {
		return raw, err
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}
	rootRaw, err := literaljson.Marshal(f.RootID)
	if err != nil {
		return nil, err
	}
	obj["root_id"] = rootRaw
	return literaljson.Marshal(obj)
}

func (f *ScanPackFinding) UnmarshalJSON(data []byte) error {
	if err := json.Unmarshal(data, &f.SecurityFinding); err != nil {
		return err
	}
	var extra struct {
		RootID string `json:"root_id"`
	}
	if err := json.Unmarshal(data, &extra); err != nil {
		return err
	}
	f.RootID = extra.RootID
	return nil
}

type folderMergedFindings struct {
	RootID   string
	Findings []api.SecurityFinding
	Guidance []api.ScanGuidanceSummary
}

// aggregateScanPackByRoot merges findings and guidance per folder. Within each
// folder every scan must share one source snapshot and path scope; findings and
// guidance from different folders are never merged together.
func aggregateScanPackByRoot(ctx context.Context, store *scanbase.ReadStore, records []*api.CodeScan, rootIDs scanbase.FolderRootIDs, preloadedPaths ...map[string][]string) ([]folderMergedFindings, error) {
	if (store == nil && len(preloadedPaths) == 0) || len(records) == 0 {
		return nil, nil
	}
	var pathsByScan map[string][]string
	if len(preloadedPaths) > 0 {
		pathsByScan = preloadedPaths[0]
	}
	loadPaths := func(scanID string) ([]string, error) {
		if pathsByScan != nil {
			return pathsByScan[scanID], nil
		}
		if store == nil {
			return nil, nil
		}
		return store.LoadPaths(ctx, scanID)
	}
	var order []string
	grouped := make(map[string][]*api.CodeScan)
	for _, record := range records {
		if record == nil || record.Status != api.CodeScanStatusComplete {
			return nil, fmt.Errorf("scan pack contains an incomplete scan")
		}
		path := strings.TrimSpace(record.CanonicalPath)
		if _, seen := grouped[path]; !seen {
			order = append(order, path)
		}
		grouped[path] = append(grouped[path], record)
	}
	out := make([]folderMergedFindings, 0, len(order))
	for _, path := range order {
		group := grouped[path]
		snapshotID := group[0].SourceSnapshotID
		basePaths, err := loadPaths(group[0].ID)
		if err != nil {
			return nil, err
		}
		baseScope := scanPathsIdentity(basePaths)
		var folderFindings []api.SecurityFinding
		var folderGuidance []api.ScanGuidanceSummary
		for _, record := range group {
			paths, err := loadPaths(record.ID)
			if err != nil {
				return nil, err
			}
			if record.SourceSnapshotID != snapshotID || scanPathsIdentity(paths) != baseScope {
				return nil, fmt.Errorf("scan pack members do not share one source snapshot and path scope")
			}
			folderFindings = append(folderFindings, record.Findings...)
			folderGuidance = append(folderGuidance, record.Guidance...)
		}
		out = append(out, folderMergedFindings{
			RootID:   rootIDs.For(path),
			Findings: scanfindings.MergeByAdvisory(folderFindings),
			Guidance: dedupePackGuidance(folderGuidance),
		})
	}
	return out, nil
}

// guidanceForTaggedFindings matches each finding strictly against its own
// folder's guidance, never across folders, tagging each row with its root_id.
func guidanceForTaggedFindings(folders []folderMergedFindings, page []ScanPackFinding) []ScanPackGuidance {
	byRoot := make(map[string][]api.SecurityFinding, len(folders))
	for _, item := range page {
		byRoot[item.RootID] = append(byRoot[item.RootID], item.SecurityFinding)
	}
	out := []ScanPackGuidance{}
	for _, folder := range folders {
		findings := byRoot[folder.RootID]
		if len(findings) == 0 {
			continue
		}
		for _, g := range scanbase.GuidanceForFindings(findings, folder.Guidance) {
			out = append(out, ScanPackGuidance{ScanGuidanceSummary: g, RootID: folder.RootID})
		}
	}
	return out
}

// previewGuidanceByRoot collects each folder's deduplicated guidance list tagged
// with its root_id, sorts across all folders by severity, and cuts to limit when
// limit > 0.
func previewGuidanceByRoot(folders []folderMergedFindings, limit int) []ScanPackGuidance {
	var out []ScanPackGuidance
	for _, folder := range folders {
		for _, g := range folder.Guidance {
			out = append(out, ScanPackGuidance{ScanGuidanceSummary: g, RootID: folder.RootID})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		return api.FindingLevelRank(scanfindings.NormalizeVendorSeverity(string(out[i].Severity))) <
			api.FindingLevelRank(scanfindings.NormalizeVendorSeverity(string(out[j].Severity)))
	})
	if limit > 0 && len(out) > limit {
		return out[:limit]
	}
	return out
}

func flattenFolderFindings(folders []folderMergedFindings) []ScanPackFinding {
	total := 0
	for _, folder := range folders {
		total += len(folder.Findings)
	}
	out := make([]ScanPackFinding, 0, total)
	for _, folder := range folders {
		for _, f := range folder.Findings {
			out = append(out, ScanPackFinding{SecurityFinding: f, RootID: folder.RootID})
		}
	}
	return out
}

func scanPathsIdentity(paths []string) string {
	normalized := scanbase.NormalizeScanPaths(paths)
	raw, _ := literaljson.Marshal(normalized)
	return string(raw)
}

func sortPackGuidance(rows []api.ScanGuidanceSummary) {
	sort.SliceStable(rows, func(i, j int) bool {
		return api.FindingLevelRank(scanfindings.NormalizeVendorSeverity(string(rows[i].Severity))) < api.FindingLevelRank(scanfindings.NormalizeVendorSeverity(string(rows[j].Severity)))
	})
}

func dedupePackGuidance(rows []api.ScanGuidanceSummary) []api.ScanGuidanceSummary {
	sortPackGuidance(rows)
	seen := make(map[string]struct{}, len(rows))
	out := make([]api.ScanGuidanceSummary, 0, len(rows))
	for _, row := range rows {
		key := strings.Join([]string{row.Code, row.RuleID, row.File, fmt.Sprint(row.Line)}, "\x00")
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, row)
	}
	return out
}
