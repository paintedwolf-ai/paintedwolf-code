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
	for _, rr := range pass.RequiredRoots {
		if scanbase.RequiredRootMatchesScope(rr, scope.ProjectID, scope.RootID, scope.RootIncarnation) {
			return true
		}
	}
	return false
}

func (p *Provider) loadScopedPasses(ctx context.Context, view PassReadSession, scope RootScope) ([]scanbase.PassWithScans, error) {
	if view == nil || scope.ProjectID == "" || scope.RootID == "" {
		return nil, nil
	}
	passes, err := view.PassesForScope(ctx, scope.ProjectID, scope.RootID, scope.RootIncarnation, scope.CanonicalPath)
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

// unreadableGap names a pass of which some stored value could not be read.
func unreadableGap(item scanbase.PassWithScans) []recordrelations.Incomplete {
	if item.Damaged == nil {
		return nil
	}
	return []recordrelations.Incomplete{unreadablePass(item.Pass.PassID)}
}

func unreadablePass(passID string) recordrelations.Incomplete {
	return recordrelations.Incomplete{Reason: recordrelations.ReasonUnreadable, Subject: passID, Count: 1}
}

func (p *Provider) readScanPasses(ctx context.Context, scope RootScope, _ recordrelations.Request) ([]recordrelations.ScanPassesRow, []recordrelations.Incomplete, error) {
	var rows []recordrelations.ScanPassesRow
	var gaps []recordrelations.Incomplete
	err := p.inView(ctx, func(view PassReadSession) error {
		passes, err := p.loadScopedPasses(ctx, view, scope)
		if err != nil {
			return err
		}
		rows = make([]recordrelations.ScanPassesRow, 0, len(passes))
		var unrooted int64
		for _, item := range passes {
			pass := item.Pass
			gaps = append(gaps, unreadableGap(item)...)
			if item.Unread() {
				continue
			}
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
		gaps = append(unrecordedPassRoots(scope.RootID, unrooted), gaps...)
		return nil
	})
	return rows, gaps, err
}

// readScanCurrentAssessment returns the latest pass with complete = 1,
// ordered started_at DESC, start_order DESC, pass_id DESC. It never assembles
// an assessment from the newest scan_runs row of each root. Any newer pass
// whose proofs are still owed is named as a settling gap, and one that could
// not be read as unreadable, since it may be the complete one.
func (p *Provider) readScanCurrentAssessment(ctx context.Context, scope RootScope, _ recordrelations.Request) ([]recordrelations.ScanCurrentAssessmentRow, []recordrelations.Incomplete, error) {
	var rows []recordrelations.ScanCurrentAssessmentRow
	var gaps []recordrelations.Incomplete
	err := p.inView(ctx, func(view PassReadSession) error {
		passes, err := p.loadScopedPasses(ctx, view, scope)
		if err != nil {
			return err
		}
		for _, item := range passes {
			pass := item.Pass
			if item.Unread() || pass.Complete {
				gaps = append(gaps, unreadableGap(item)...)
			}
			if !pass.Complete {
				if pass.ProofsOwed > 0 {
					gaps = append(gaps, recordrelations.Incomplete{Reason: recordrelations.ReasonSettling, Subject: pass.PassID, Count: pass.ProofsOwed})
				}
				continue
			}
			rows = []recordrelations.ScanCurrentAssessmentRow{{
				PassId:        pass.PassID,
				StartedAt:     pass.StartedAt,
				RequiredRoots: encodeRequiredRoots(pass.RequiredRoots),
				State:         pass.State,
				Complete:      1,
			}}
			return nil
		}
		return nil
	})
	return rows, gaps, err
}

// readScanLatestAttempt returns the newest pass in any state, ordered
// started_at DESC, start_order DESC, pass_id DESC.
func (p *Provider) readScanLatestAttempt(ctx context.Context, scope RootScope, _ recordrelations.Request) ([]recordrelations.ScanLatestAttemptRow, []recordrelations.Incomplete, error) {
	var rows []recordrelations.ScanLatestAttemptRow
	var gaps []recordrelations.Incomplete
	err := p.inView(ctx, func(view PassReadSession) error {
		passes, err := p.loadScopedPasses(ctx, view, scope)
		if err != nil || len(passes) == 0 {
			return err
		}
		pass := passes[0].Pass
		gaps = unreadableGap(passes[0])
		if passes[0].Unread() {
			return nil
		}
		if !pass.HasFrozenRoots {
			gaps = append(gaps, unrecordedPassRoots(scope.RootID, 1)...)
		}
		if pass.ProofsOwed > 0 {
			gaps = append(gaps, recordrelations.Incomplete{Reason: recordrelations.ReasonSettling, Subject: pass.PassID, Count: pass.ProofsOwed})
		}
		rows = []recordrelations.ScanLatestAttemptRow{{
			PassId:        pass.PassID,
			StartedAt:     pass.StartedAt,
			RequiredRoots: encodeRequiredRoots(pass.RequiredRoots),
			State:         pass.State,
			Complete:      boolInt64(pass.Complete),
		}}
		return nil
	})
	return rows, gaps, err
}

// readScanStatus returns session-level pass status and the open findings of
// each severity that the reader may see, authorized by session and project
// authority independently of root mounting. A pass that lacks a scanner's
// result, or whose stored values are damaged, has no counts, only NULL, and a
// gap that says why.
func (p *Provider) readScanStatus(ctx context.Context, scope SessionSummaryScope, req recordrelations.Request) ([]recordrelations.ScanStatusRow, []recordrelations.Incomplete, error) {
	if p.Passes == nil {
		return nil, nil, nil
	}
	statusOpts := scanbase.PassStatusOptions{
		PassID:          reqString(req, "pass_id"),
		HydrateFindings: req.Reads("open_count"),
	}
	for _, folder := range scope.Folders {
		statusOpts.Folders = append(statusOpts.Folders, folder.RootPath)
	}
	if v, ok := req.Equal["current_assessment"].(int64); ok {
		statusOpts.HasCurrent, statusOpts.WantCurrent = true, v != 0
	}
	if v, ok := req.Equal["latest_attempt"].(int64); ok {
		statusOpts.HasLatest, statusOpts.WantLatest = true, v != 0
	}
	var rows []recordrelations.ScanStatusRow
	var gaps []recordrelations.Incomplete
	err := p.inView(ctx, func(view PassReadSession) error {
		if view == nil {
			return nil
		}
		allPasses, err := view.PassesForProject(ctx, scope.ProjectID, statusOpts)
		if err != nil {
			return err
		}
		passes := slices.DeleteFunc(allPasses, func(item scanbase.PassWithScans) bool {
			return !item.Unread() && (item.Pass.ProjectID != scope.ProjectID || len(item.Pass.RequiredRoots) == 0)
		})
		current := slices.IndexFunc(passes, func(item scanbase.PassWithScans) bool { return item.Pass.Complete })
		// An unread pass may have scanned any folder.
		anyUnread := slices.ContainsFunc(passes, scanbase.PassWithScans.Unread)
		var unrooted, unscanned int64
		for _, folder := range scope.Folders {
			unplaced, err := view.PassGaps(ctx, "", "", "", folder.RootPath)
			if err != nil {
				return err
			}
			unrooted += unrecordedPasses(unplaced)
			// A pass that names no project may have scanned the folder.
			if len(unplaced) == 0 && !anyUnread && !inSomePass(folder, passes) {
				unscanned++
			}
		}
		gaps = unrecordedPassRoots(scope.ProjectID, unrooted)
		if reqString(req, "pass_id") == "" && req.Reads("open_count") {
			gaps = append(gaps, notStartedGap(scope.ProjectID, unscanned)...)
		}
		for i, item := range passes {
			pass, scans := item.Pass, item.Scans
			isCurrent, isLatest := boolInt64(i == current), boolInt64(i == 0)
			if !wants(req, "pass_id", pass.PassID) || !wants(req, "current_assessment", isCurrent) || !wants(req, "latest_attempt", isLatest) {
				if item.Unread() && wants(req, "pass_id", pass.PassID) && (current < 0 || i < current) {
					gaps = append(gaps, unreadableGap(item)...)
				}
				if pass.ProofsOwed > 0 && (current < 0 || i < current) {
					gaps = append(gaps, recordrelations.Incomplete{Reason: recordrelations.ReasonSettling, Subject: pass.PassID, Count: pass.ProofsOwed})
				}
				continue
			}
			gaps = append(gaps, unreadableGap(item)...)
			if item.Unread() {
				continue
			}
			var awaited, ended int64
			// A scanner whose result could not be read is not a missing one.
			if item.Damaged == nil {
				if awaited, ended, err = missingResults(pass, scans); err != nil {
					return err
				}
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
				var uncheckedCount int64
				for _, item := range visible {
					if item.counts.Unchecked {
						uncheckedCount++
					}
				}
				if uncheckedCount > 0 {
					gaps = append(gaps, recordrelations.Incomplete{Reason: recordrelations.ReasonNotRetained, Subject: pass.PassID, Count: uncheckedCount})
				}
				gaps = append(gaps, withheldGap(pass.PassID, withheld)...)
			}
			for _, sev := range closedSeverities {
				row := recordrelations.ScanStatusRow{
					PassId:            pass.PassID,
					StartedAt:         pass.StartedAt,
					State:             pass.State,
					Complete:          boolInt64(pass.Complete),
					CurrentAssessment: isCurrent,
					LatestAttempt:     isLatest,
					Severity:          sev,
				}
				if item.Damaged == nil && awaited == 0 && ended == 0 && known {
					n := counts[sev]
					row.OpenCount = &n
				}
				rows = append(rows, row)
			}
		}
		return nil
	})
	return rows, gaps, err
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

// openCounts counts open findings by severity from already-scoped scans.
// It reports false whenever a scan's visible findings are unknown or no longer
// retained — never falling back to raw FindingsByLevel.
func openCounts(scans []scopedScan) (map[api.FindingLevel]int64, bool) {
	counts := map[api.FindingLevel]int64{}
	for _, item := range scans {
		s := item.scan
		if s.Status != api.CodeScanStatusComplete {
			continue
		}
		if !item.counts.Known || item.counts.Unchecked {
			return nil, false
		}
		if len(s.Findings) == 0 {
			if item.counts.Stored != nil && *item.counts.Stored == 0 {
				continue
			}
			return nil, false
		}
		for _, f := range s.Findings {
			if scanfindings.Open(f) {
				counts[normalizeSeverity(f.Level)]++
			}
		}
	}
	return counts, true
}
