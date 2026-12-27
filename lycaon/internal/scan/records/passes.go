package records

import (
	"context"
	"slices"

	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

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

func passMatchesScope(pass scanbase.PassRecord, scope RootScope) bool {
	if !pass.HasFrozenRoots {
		return true
	}
	if pass.ProjectID != scope.ProjectID {
		return false
	}
	if scope.RootIncarnation == "" {
		return true
	}
	for _, rr := range pass.RequiredRoots {
		if rr.RootID == scope.RootID && rr.Incarnation == scope.RootIncarnation {
			return true
		}
	}
	return false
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
		if passMatchesScope(pass, scope) {
			out = append(out, pass)
		}
	}
	return out, nil
}

func (p *Provider) loadRootPassesWithScans(ctx context.Context, scope RootScope) ([]scanbase.PassWithScans, error) {
	if p.Passes == nil || scope.ProjectID == "" || scope.RootID == "" {
		return nil, nil
	}
	passes, err := p.Passes.ListPassesWithScansForScope(ctx, scope.ProjectID, scope.RootID, scope.RootIncarnation, scope.CanonicalPath)
	if err != nil {
		return nil, err
	}
	out := make([]scanbase.PassWithScans, 0, len(passes))
	for _, item := range passes {
		if passMatchesScope(item.Pass, scope) {
			out = append(out, item)
		}
	}
	return out, nil
}

func (p *Provider) readScanPasses(ctx context.Context, scope RootScope, _ recordrelations.Request) ([]recordrelations.ScanPassesRow, []recordrelations.Incomplete, error) {
	passes, err := p.loadRootPasses(ctx, scope)
	if err != nil {
		return nil, nil, err
	}
	rows := make([]recordrelations.ScanPassesRow, 0, len(passes))
	var unrooted int64
	var gaps []recordrelations.Incomplete
	for _, pass := range passes {
		if !pass.HasFrozenRoots {
			unrooted++
		}
		if pass.ProofsOwed > 0 {
			gaps = append(gaps, recordrelations.Incomplete{Reason: recordrelations.ReasonSettling, Subject: pass.PassID, Count: pass.ProofsOwed})
		}
		rows = append(rows, recordrelations.ScanPassesRow{
			PassId:        pass.PassID,
			StartedAt:     pass.StartedAt,
			RequiredRoots: encodeRequiredRoots(pass.RequiredRoots),
			State:         pass.State,
			Complete:      boolInt64(pass.Complete),
		})
	}
	return rows, append(unrecordedPassRoots(scope.RootID, unrooted), gaps...), nil
}

// readScanCurrentAssessment returns the latest pass with complete = 1,
// ordered started_at DESC, start_order DESC, pass_id DESC. It never assembles
// an assessment from the newest scan_runs row of each root. Any newer pass
// whose proofs are still owed is named as a settling gap.
func (p *Provider) readScanCurrentAssessment(ctx context.Context, scope RootScope, _ recordrelations.Request) ([]recordrelations.ScanCurrentAssessmentRow, []recordrelations.Incomplete, error) {
	passes, err := p.loadRootPasses(ctx, scope)
	if err != nil {
		return nil, nil, err
	}
	var gaps []recordrelations.Incomplete
	for _, pass := range passes {
		if !pass.Complete {
			if pass.ProofsOwed > 0 {
				gaps = append(gaps, recordrelations.Incomplete{Reason: recordrelations.ReasonSettling, Subject: pass.PassID, Count: pass.ProofsOwed})
			}
			continue
		}
		return []recordrelations.ScanCurrentAssessmentRow{{
			PassId:        pass.PassID,
			StartedAt:     pass.StartedAt,
			RequiredRoots: encodeRequiredRoots(pass.RequiredRoots),
			State:         pass.State,
			Complete:      1,
		}}, gaps, nil
	}
	return nil, gaps, nil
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
	if pass.ProofsOwed > 0 {
		gaps = append(gaps, recordrelations.Incomplete{Reason: recordrelations.ReasonSettling, Subject: pass.PassID, Count: pass.ProofsOwed})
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
	allPasses, err := p.Passes.ListPassesWithScansForProject(ctx, scope.ProjectID)
	if err != nil {
		return nil, nil, err
	}
	passes := slices.DeleteFunc(allPasses, func(item scanbase.PassWithScans) bool {
		return item.Pass.ProjectID != scope.ProjectID || len(item.Pass.RequiredRoots) == 0
	})
	current := slices.IndexFunc(passes, func(item scanbase.PassWithScans) bool { return item.Pass.Complete })
	var rows []recordrelations.ScanStatusRow
	var unrooted, unscanned int64
	for _, folder := range scope.Folders {
		ids, err := p.Passes.PassIDsWithoutRoots(ctx, folder.RootPath)
		if err != nil {
			return nil, nil, err
		}
		unrooted += int64(len(ids))
		// A pass recorded without its roots may have scanned the folder.
		if len(ids) == 0 && !inSomePass(folder, passes) {
			unscanned++
		}
	}
	gaps := unrecordedPassRoots(scope.ProjectID, unrooted)
	if reqString(req, "pass_id") == "" && req.Reads("open_count") {
		gaps = append(gaps, notStartedGap(scope.ProjectID, unscanned)...)
	}
	for i, item := range passes {
		pass, scans := item.Pass, item.Scans
		isCurrent, isLatest := boolInt64(i == current), boolInt64(i == 0)
		if !wants(req, "pass_id", pass.PassID) || !wants(req, "current_assessment", isCurrent) || !wants(req, "latest_attempt", isLatest) {
			if pass.ProofsOwed > 0 && (current < 0 || i < current) {
				gaps = append(gaps, recordrelations.Incomplete{Reason: recordrelations.ReasonSettling, Subject: pass.PassID, Count: pass.ProofsOwed})
			}
			continue
		}
		awaited, ended, err := missingResults(pass, scans)
		if err != nil {
			return nil, nil, err
		}
		awaited += pass.ProofsOwed
		if awaited > 0 {
			gaps = append(gaps, recordrelations.Incomplete{Reason: recordrelations.ReasonSettling, Subject: pass.PassID, Count: awaited})
		}
		if req.Reads("open_count") {
			gaps = append(gaps, notCompletedGap(pass.PassID, ended)...)
		}
		visible, withheld := scope.narrow(scans)
		counts, known := openCounts(visible)
		if req.Reads("open_count") {
			unchecked := func(s api.CodeScan) bool { return scanfindings.InventoryScope{}.Counts(s).Unchecked }
			gaps = append(gaps, scanGap(recordrelations.ReasonNotRetained, pass.PassID, visible, unchecked)...)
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
			if awaited == 0 && ended == 0 && known {
				n := counts[sev]
				row.OpenCount = &n
			}
			rows = append(rows, row)
		}
	}
	return rows, gaps, nil
}

// inSomePass reports whether a pass was ever to scan the folder.
func inSomePass(folder scanfindings.InventoryScope, passes []scanbase.PassWithScans) bool {
	return slices.ContainsFunc(passes, func(item scanbase.PassWithScans) bool {
		return slices.ContainsFunc(item.Pass.RequiredRoots, func(root scanbase.RequiredRoot) bool { return root.CanonicalPath == folder.RootPath })
	})
}

// wants reports whether a read's pushed equality still admits value.
func wants(req recordrelations.Request, column string, value any) bool {
	pushed, ok := req.Equal[column]
	return !ok || pushed == value
}

// missingResults counts the scanners that owe the pass a root's result: those
// it still awaits, and those whose newest work ended without one.
func missingResults(pass scanbase.PassRecord, scans []api.CodeScan) (awaited, ended int64, err error) {
	for _, root := range pass.RequiredRoots {
		rootScans, _ := scanfindings.InventoryScope{RootPath: root.CanonicalPath}.Scans(scans)
		covered, err := scanbase.AnswerRequiredRoot(pass.PassID, root, rootScans)
		if err != nil {
			return 0, 0, err
		}
		ended += covered.MissingCategoryCount
		wanted := pass.WantedScanners(root.RootID)
		missing := scanbase.MissingPassResults(wanted, rootScans)
		for _, scannerID := range wanted {
			own := slices.DeleteFunc(slices.Clone(rootScans), func(s api.CodeScan) bool { return s.ScannerID != scannerID })
			unbegun := len(own) == 0 && pass.State == scanbase.PassStateRunning
			if unbegun || slices.ContainsFunc(own, running) {
				awaited++
			}
			if !unbegun && slices.Contains(missing, scannerID) && (len(own) == 0 || !running(own[0])) {
				ended++
			}
		}
	}
	return awaited, ended, nil
}

// openCounts counts open findings by severity. It reports false when a scan's
// findings are no longer stored, so which of them are open is unknown.
func openCounts(scans []api.CodeScan) (map[string]int64, bool) {
	counts := map[string]int64{}
	for _, s := range scans {
		if s.Status != api.CodeScanStatusComplete {
			continue
		}
		if (scanfindings.InventoryScope{}).Counts(s).Unchecked {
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
