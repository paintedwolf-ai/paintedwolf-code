package records

import (
	"cmp"
	"context"
	"slices"

	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

func sortPassesDesc(passes []scanbase.PassRecord) {
	slices.SortFunc(passes, func(a, b scanbase.PassRecord) int {
		if c := cmp.Compare(b.StartedAt, a.StartedAt); c != 0 {
			return c
		}
		if c := cmp.Compare(b.StartOrder, a.StartOrder); c != 0 {
			return c
		}
		return cmp.Compare(b.PassID, a.PassID)
	})
}

func encodeRequiredRoots(roots []scanbase.RequiredRoot) string {
	if len(roots) == 0 {
		return "[]"
	}
	type logicalRoot struct {
		RootID      string `json:"root_id"`
		Incarnation string `json:"incarnation"`
	}
	projected := make([]logicalRoot, 0, len(roots))
	for _, r := range roots {
		projected = append(projected, logicalRoot{RootID: r.RootID, Incarnation: r.Incarnation})
	}
	raw, err := literaljson.Marshal(projected)
	if err != nil {
		return "[]"
	}
	return string(raw)
}

func (p *Provider) loadRootPasses(ctx context.Context, scope RootScope) ([]scanbase.PassRecord, error) {
	if p.Passes == nil || scope.ProjectID == "" || scope.RootID == "" {
		return nil, nil
	}
	passes, err := p.Passes.ListPassesForScope(ctx, scope.ProjectID, scope.RootID, scope.RootIncarnation, scope.CanonicalPath)
	if err != nil {
		return nil, err
	}
	out := make([]scanbase.PassRecord, 0, len(passes))
	for _, pass := range passes {
		if !pass.HasFrozenRoots {
			out = append(out, pass)
			continue
		}
		if pass.ProjectID != scope.ProjectID {
			continue
		}
		if scope.RootIncarnation != "" {
			matchedInc := false
			for _, rr := range pass.RequiredRoots {
				if rr.RootID == scope.RootID && rr.Incarnation == scope.RootIncarnation {
					matchedInc = true
					break
				}
			}
			if !matchedInc {
				continue
			}
		}
		out = append(out, pass)
	}
	sortPassesDesc(out)
	return out, nil
}

func (p *Provider) readScanPasses(ctx context.Context, scope RootScope, _ recordrelations.Request) ([]recordrelations.ScanPassesRow, []recordrelations.Incomplete, error) {
	passes, err := p.loadRootPasses(ctx, scope)
	if err != nil {
		return nil, nil, err
	}
	rows := make([]recordrelations.ScanPassesRow, 0, len(passes))
	var unrooted int64
	for _, pass := range passes {
		if !pass.HasFrozenRoots {
			unrooted++
		}
		rows = append(rows, recordrelations.ScanPassesRow{
			PassId:        pass.PassID,
			StartedAt:     pass.StartedAt,
			RequiredRoots: encodeRequiredRoots(pass.RequiredRoots),
			State:         pass.State,
			Complete:      boolInt64(pass.Complete),
		})
	}
	return rows, unrecordedPassRoots(scope.RootID, unrooted), nil
}

// readScanCurrentAssessment returns the latest pass with complete = 1,
// ordered started_at DESC, start_order DESC, pass_id DESC. It never assembles
// an assessment from the newest scan_runs row of each root.
func (p *Provider) readScanCurrentAssessment(ctx context.Context, scope RootScope, _ recordrelations.Request) ([]recordrelations.ScanCurrentAssessmentRow, error) {
	passes, err := p.loadRootPasses(ctx, scope)
	if err != nil {
		return nil, err
	}
	for _, pass := range passes {
		if !pass.Complete {
			continue
		}
		return []recordrelations.ScanCurrentAssessmentRow{{
			PassId:        pass.PassID,
			StartedAt:     pass.StartedAt,
			RequiredRoots: encodeRequiredRoots(pass.RequiredRoots),
			State:         pass.State,
			Complete:      1,
		}}, nil
	}
	return nil, nil
}

// readScanLatestAttempt returns the newest pass in any state, ordered
// started_at DESC, start_order DESC, pass_id DESC.
func (p *Provider) readScanLatestAttempt(ctx context.Context, scope RootScope, _ recordrelations.Request) ([]recordrelations.ScanLatestAttemptRow, []recordrelations.Incomplete, error) {
	passes, err := p.loadRootPasses(ctx, scope)
	if err != nil {
		return nil, nil, err
	}
	if len(passes) == 0 {
		return nil, nil, nil
	}
	pass := passes[0]
	var gaps []recordrelations.Incomplete
	if !pass.HasFrozenRoots {
		gaps = unrecordedPassRoots(scope.RootID, 1)
	}
	return []recordrelations.ScanLatestAttemptRow{{
		PassId:        pass.PassID,
		StartedAt:     pass.StartedAt,
		RequiredRoots: encodeRequiredRoots(pass.RequiredRoots),
		State:         pass.State,
		Complete:      boolInt64(pass.Complete),
	}}, gaps, nil
}

// readScanStatus returns session-level pass status and the open findings of
// each severity that the reader may see, authorized by session and project
// authority independently of root mounting. A pass that lacks a scanner's
// result has no counts, only NULL, and a gap that says why.
func (p *Provider) readScanStatus(ctx context.Context, scope SessionSummaryScope, req recordrelations.Request) ([]recordrelations.ScanStatusRow, []recordrelations.Incomplete, error) {
	if p.Passes == nil || !scope.Authorized || scope.ProjectID == "" {
		return nil, nil, nil
	}
	allPasses, err := p.Passes.ListPassesForProject(ctx, scope.ProjectID)
	if err != nil {
		return nil, nil, err
	}
	passes := slices.DeleteFunc(allPasses, func(pass scanbase.PassRecord) bool {
		return pass.ProjectID != scope.ProjectID || len(pass.RequiredRoots) == 0
	})
	sortPassesDesc(passes)
	current := slices.IndexFunc(passes, func(pass scanbase.PassRecord) bool { return pass.Complete })
	var rows []recordrelations.ScanStatusRow
	var unrooted int64
	for _, folder := range scope.Folders {
		ids, err := p.Passes.PassIDsWithoutRoots(ctx, folder.RootPath)
		if err != nil {
			return nil, nil, err
		}
		unrooted += int64(len(ids))
	}
	gaps := unrecordedPassRoots(scope.ProjectID, unrooted)
	if reqString(req, "pass_id") == "" && req.Reads("open_count") {
		gaps = append(gaps, notStartedGap(scope.ProjectID, unscannedFolders(scope.Folders, passes))...)
	}
	for i, pass := range passes {
		isCurrent, isLatest := boolInt64(i == current), boolInt64(i == 0)
		if !wants(req, "pass_id", pass.PassID) || !wants(req, "current_assessment", isCurrent) || !wants(req, "latest_attempt", isLatest) {
			continue
		}
		scans, err := p.Passes.PassScans(ctx, pass.PassID)
		if err != nil {
			return nil, nil, err
		}
		missing := missingResults(pass, scans)
		if missing > 0 && (pass.State == scanbase.PassStateRunning || req.Reads("open_count")) {
			reason := recordrelations.ReasonSettling
			if pass.State != scanbase.PassStateRunning {
				reason = recordrelations.ReasonNotCompleted
			}
			gaps = append(gaps, recordrelations.Incomplete{Reason: reason, Subject: pass.PassID, Count: missing})
		}
		visible, withheld := scope.narrow(scans)
		counts, known := openCounts(visible)
		if req.Reads("open_count") {
			gaps = append(gaps, scanGap(recordrelations.ReasonNotRetained, pass.PassID, visible, countsUnchecked)...)
			gaps = append(gaps, withheldGap(pass.PassID, withheld)...)
		}
		for _, level := range closedSeverities {
			sev := string(level)
			row := recordrelations.ScanStatusRow{
				PassId:            pass.PassID,
				StartedAt:         pass.StartedAt,
				State:             pass.State,
				Complete:          boolInt64(pass.Complete),
				CurrentAssessment: isCurrent,
				LatestAttempt:     isLatest,
				Severity:          sev,
			}
			if missing == 0 && known {
				n := counts[sev]
				row.OpenCount = &n
			}
			rows = append(rows, row)
		}
	}
	return rows, gaps, nil
}

// unscannedFolders counts the folders that no pass was ever to scan.
func unscannedFolders(folders []scanfindings.InventoryScope, passes []scanbase.PassRecord) int64 {
	var count int64
	for _, folder := range folders {
		if !slices.ContainsFunc(passes, func(pass scanbase.PassRecord) bool {
			return slices.ContainsFunc(pass.RequiredRoots, func(root scanbase.RequiredRoot) bool { return root.CanonicalPath == folder.RootPath })
		}) {
			count++
		}
	}
	return count
}

// wants reports whether a read's pushed equality still admits value.
func wants(req recordrelations.Request, column string, value any) bool {
	pushed, ok := req.Equal[column]
	return !ok || pushed == value
}

// missingResults counts the scanners that owe the pass a root's result.
func missingResults(pass scanbase.PassRecord, scans []api.CodeScan) int64 {
	var missing int64
	for _, root := range pass.RequiredRoots {
		rootScans, _ := scanfindings.InventoryScope{RootPath: root.CanonicalPath}.Scans(scans)
		missing += int64(len(scanbase.MissingPassResults(pass.WantedScanners(root.RootID), rootScans)))
	}
	return missing
}

// openCounts counts open findings by severity. It reports false when a scan's
// findings are no longer stored, so which of them are open is unknown.
func openCounts(scans []api.CodeScan) (map[string]int64, bool) {
	counts := map[string]int64{}
	for _, s := range scans {
		if s.Status != api.CodeScanStatusComplete {
			continue
		}
		if countsUnchecked(s) {
			return nil, false
		}
		if len(s.Findings) == 0 {
			for lvl, n := range s.FindingsByLevel {
				counts[normalizeSeverity(api.FindingLevel(lvl))] += int64(n)
			}
			continue
		}
		for _, f := range s.Findings {
			if scanfindings.Open(f) {
				counts[normalizeSeverity(f.Level)]++
			}
		}
	}
	return counts, true
}
