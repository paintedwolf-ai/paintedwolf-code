package records

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/pkg/api"
)

func (p *Provider) readScanTotals(ctx context.Context, scope RootScope, req recordrelations.Request) ([]recordrelations.ScanTotalsRow, error) {
	if p.Coordinator == nil {
		return nil, fmt.Errorf("scan coordinator not configured")
	}
	scanID := reqString(req, "scan_id")
	check, err := p.buildRootScanScope(ctx, scope)
	if err != nil {
		return nil, err
	}
	rec, err := p.Coordinator.Summary(ctx, scanID)
	if err != nil {
		return nil, err
	}
	passID, allowed := check.allows(scope, rec)
	if !allowed {
		return nil, &scanbase.DrilldownReject{Code: scanbase.DrilldownRejectNotFound, Data: map[string]any{"scan_id": scanID}}
	}
	rec.AssessmentID = passID
	scopeComplete := rec.Status == api.CodeScanStatusComplete && rec.CoverageStatus == api.ScanCoverageComplete && !scope.Partial && !scope.Withheld
	isSubtotal := scope.Withheld || scope.Partial || !scopeComplete
	scanner := stringPtr(rec.ScannerID)
	state := stringPtr(string(rec.Status))

	var rows []recordrelations.ScanTotalsRow
	var canonical []string
	if len(rec.FindingsByLevel) == 0 {
		canonical = append(canonical, fmt.Sprintf("%s|%s|%d", rec.ScannerID, rec.Status, rec.FindingsCount))
		rows = append(rows, recordrelations.ScanTotalsRow{
			RootId:        scope.RootID,
			State:         state,
			FindingCount:  int64(rec.FindingsCount),
			Scanner:       scanner,
			ScopeComplete: boolInt64(scopeComplete),
			Withheld:      boolInt64(scope.Withheld),
			IsSubtotal:    boolInt64(isSubtotal),
		})
	} else {
		counts := map[string]int64{}
		for lvl, n := range rec.FindingsByLevel {
			counts[normalizeSeverity(api.FindingLevel(lvl))] += int64(n)
		}
		for _, sev := range ClosedSeverities {
			n, ok := counts[sev]
			if !ok {
				continue
			}
			canonical = append(canonical, fmt.Sprintf("%s|%s|%s|%d", rec.ScannerID, rec.Status, sev, n))
			rows = append(rows, recordrelations.ScanTotalsRow{
				RootId:        scope.RootID,
				Severity:      stringPtr(sev),
				State:         state,
				FindingCount:  n,
				Scanner:       scanner,
				ScopeComplete: boolInt64(scopeComplete),
				Withheld:      boolInt64(scope.Withheld),
				IsSubtotal:    boolInt64(isSubtotal),
			})
		}
	}
	proof := Proof{
		Operation:       "scan_totals",
		ResultDigest:    ComputeResultDigest("scan_totals", canonical...),
		Audience:        scope.Audience,
		PassID:          rec.AssessmentID,
		RootID:          scope.RootID,
		RootIncarnation: scope.RootIncarnation,
		ScopeComplete:   scopeComplete,
		Withheld:        scope.Withheld,
		IsSubtotal:      isSubtotal,
	}
	digest := ComputeProofDigest(proof)
	for i := range rows {
		rows[i].ProofDigest = digest
	}
	return rows, nil
}

func (p *Provider) readScanTotalsForPass(ctx context.Context, scope RootScope, req recordrelations.Request) ([]recordrelations.ScanTotalsForPassRow, error) {
	passID := reqString(req, "pass_id")
	check, err := p.buildRootScanScope(ctx, scope)
	if err != nil {
		return nil, err
	}
	if check.hasPassStore && !check.allowedPasses[passID] {
		return nil, &scanbase.DrilldownReject{Code: scanbase.DrilldownRejectPassNotFound, Data: map[string]any{"pass_id": passID}}
	}
	var fullPass *scanbase.FullPass
	if p.Passes != nil {
		var err error
		fullPass, err = p.Passes.FullPass(ctx, passID)
		if err != nil {
			return nil, err
		}
	}
	var passScans []api.CodeScan
	if lister, ok := p.Passes.(interface {
		PassScans(ctx context.Context, passID string) ([]api.CodeScan, error)
	}); ok {
		allPassScans, err := lister.PassScans(ctx, passID)
		if err != nil {
			return nil, err
		}
		for _, s := range allPassScans {
			if scope.CanonicalPath == "" || s.CanonicalPath == scope.CanonicalPath {
				passScans = append(passScans, s)
			}
		}
	} else {
		scans, err := p.listRootScans(ctx, scope)
		if err != nil {
			return nil, err
		}
		for _, s := range scans {
			if s.AssessmentID != passID {
				continue
			}
			if p.Coordinator != nil {
				if full, gErr := p.Coordinator.Get(ctx, s.ID); gErr == nil && full != nil {
					passScans = append(passScans, *full)
					continue
				}
			}
			passScans = append(passScans, s)
		}
	}
	if fullPass == nil && len(passScans) == 0 {
		return nil, &scanbase.DrilldownReject{Code: scanbase.DrilldownRejectPassNotFound, Data: map[string]any{"pass_id": passID}}
	}
	allComplete := len(passScans) > 0
	for _, s := range passScans {
		if s.Status != api.CodeScanStatusComplete || s.CoverageStatus != api.ScanCoverageComplete {
			allComplete = false
			break
		}
	}
	if fullPass != nil {
		for _, m := range fullPass.Members {
			if m.Phase != api.FullPassMemberStarted {
				allComplete = false
				break
			}
		}
	}
	scopeComplete := allComplete && !scope.Partial && !scope.Withheld
	isSubtotal := scope.Withheld || scope.Partial || !scopeComplete

	var rows []recordrelations.ScanTotalsForPassRow
	var canonical []string
	for _, s := range passScans {
		scanner := stringPtr(s.ScannerID)
		state := stringPtr(string(s.Status))
		if len(s.FindingsByLevel) == 0 {
			canonical = append(canonical, fmt.Sprintf("%s|%s|%s|%d", s.ID, s.ScannerID, s.Status, s.FindingsCount))
			rows = append(rows, recordrelations.ScanTotalsForPassRow{
				RootId:        scope.RootID,
				ScanId:        s.ID,
				State:         state,
				FindingCount:  int64(s.FindingsCount),
				Scanner:       scanner,
				ScopeComplete: boolInt64(scopeComplete),
				Withheld:      boolInt64(scope.Withheld),
				IsSubtotal:    boolInt64(isSubtotal),
			})
			continue
		}
		counts := map[string]int64{}
		for lvl, n := range s.FindingsByLevel {
			counts[normalizeSeverity(api.FindingLevel(lvl))] += int64(n)
		}
		for _, sev := range ClosedSeverities {
			n, ok := counts[sev]
			if !ok {
				continue
			}
			canonical = append(canonical, fmt.Sprintf("%s|%s|%s|%s|%d", s.ID, s.ScannerID, s.Status, sev, n))
			rows = append(rows, recordrelations.ScanTotalsForPassRow{
				RootId:        scope.RootID,
				ScanId:        s.ID,
				Severity:      stringPtr(sev),
				State:         state,
				FindingCount:  n,
				Scanner:       scanner,
				ScopeComplete: boolInt64(scopeComplete),
				Withheld:      boolInt64(scope.Withheld),
				IsSubtotal:    boolInt64(isSubtotal),
			})
		}
	}
	hasUnstarted := false
	if fullPass != nil {
		for _, m := range fullPass.Members {
			if m.Phase == api.FullPassMemberStarted {
				continue
			}
			hasUnstarted = true
			state := string(api.CodeScanStatusPending)
			if m.Phase == api.FullPassMemberNotStarted {
				state = string(api.CodeScanStatusCanceled)
			}
			canonical = append(canonical, fmt.Sprintf("|%s|%s|%s|0", m.ScannerID, state, m.Phase))
			rows = append(rows, recordrelations.ScanTotalsForPassRow{
				RootId:        scope.RootID,
				ScanId:        "",
				State:         stringPtr(state),
				FindingCount:  0,
				Scanner:       stringPtr(m.ScannerID),
				PassPhase:     stringPtr(string(m.Phase)),
				ScopeComplete: boolInt64(scopeComplete),
				Withheld:      boolInt64(scope.Withheld),
				IsSubtotal:    boolInt64(isSubtotal),
			})
		}
	}
	invRev, err := scanfindings.InventoryRevision(passScans)
	if err != nil {
		return nil, err
	}
	resultDigest := scanbase.ComputePassRootResultDigest(passID, passScans)
	if hasUnstarted {
		resultDigest = ComputeResultDigest("scan_totals_for_pass", canonical...)
	}
	proof := Proof{
		Operation:         "scan_totals_for_pass",
		ResultDigest:      resultDigest,
		Audience:          scope.Audience,
		PassID:            passID,
		RootID:            scope.RootID,
		RootIncarnation:   scope.RootIncarnation,
		InventoryRevision: invRev,
		ScopeComplete:     scopeComplete,
		Withheld:          scope.Withheld,
		IsSubtotal:        isSubtotal,
	}
	digest := ComputeProofDigest(proof)
	for i := range rows {
		rows[i].ProofDigest = digest
	}
	return rows, nil
}

func (p *Provider) readScanComparison(ctx context.Context, scope RootScope, req recordrelations.Request) ([]recordrelations.ScanComparisonRow, error) {
	if p.Coordinator == nil {
		return nil, fmt.Errorf("scan coordinator not configured")
	}
	newScanID := reqString(req, "new_scan_id")
	oldScanID := reqString(req, "old_scan_id")

	check, err := p.buildRootScanScope(ctx, scope)
	if err != nil {
		return nil, err
	}
	newRec, err := p.Coordinator.Get(ctx, newScanID)
	if err != nil {
		return nil, err
	}
	if newRec == nil {
		return nil, &scanbase.CompareReject{Code: scanbase.CompareRejectNewNotFound, Data: map[string]any{"new_scan_id": newScanID}}
	}
	if newPassID, ok := check.allows(scope, newRec); !ok {
		return nil, &scanbase.CompareReject{Code: scanbase.CompareRejectProjectMismatch, Data: map[string]any{"new_scan_id": newScanID}}
	} else {
		newRec.AssessmentID = newPassID
	}
	resolvedOld, err := scanbase.ResolveCompareBaseline(ctx, p.Coordinator, oldScanID, newScanID)
	if err != nil {
		return nil, err
	}
	oldRec, err := p.Coordinator.Get(ctx, resolvedOld)
	if err != nil {
		return nil, err
	}
	if oldRec == nil {
		return nil, &scanbase.CompareReject{Code: scanbase.CompareRejectOldNotFound, Data: map[string]any{"old_scan_id": resolvedOld}}
	}
	if _, ok := check.allows(scope, oldRec); !ok {
		return nil, &scanbase.CompareReject{Code: scanbase.CompareRejectProjectMismatch, Data: map[string]any{"old_scan_id": resolvedOld}}
	}
	cmpResult, err := p.Coordinator.Compare(ctx, resolvedOld, newScanID)
	if err != nil {
		return nil, err
	}
	scopeComplete := newRec.CoverageStatus == api.ScanCoverageComplete && oldRec.CoverageStatus == api.ScanCoverageComplete && !scope.Partial && !scope.Withheld
	isSubtotal := scope.Withheld || scope.Partial || !scopeComplete

	var rows []recordrelations.ScanComparisonRow
	var canonical []string
	appendBucket := func(changeKind string, findings []api.SecurityFinding) {
		for _, f := range findings {
			var path string
			var line int
			if len(f.Locations) > 0 {
				path = f.Locations[0].URI
				line = f.Locations[0].StartLine
			}
			sev := normalizeSeverity(f.Level)
			canonical = append(canonical, fmt.Sprintf("%s|%s|%s|%s|%s|%d", changeKind, f.Fingerprints.Primary, sev, f.RuleID, path, line))
			rows = append(rows, recordrelations.ScanComparisonRow{
				RootId:         scope.RootID,
				ChangeKind:     changeKind,
				Fingerprint:    f.Fingerprints.Primary,
				Severity:       sev,
				RuleId:         f.RuleID,
				Path:           stringPtr(path),
				Line:           int64Ptr(line),
				BaselineScanId: resolvedOld,
				ScopeComplete:  boolInt64(scopeComplete),
				Withheld:       boolInt64(scope.Withheld),
				IsSubtotal:     boolInt64(isSubtotal),
			})
		}
	}
	appendBucket("new", cmpResult.NewFindings)
	appendBucket("resolved", cmpResult.ResolvedFindings)
	appendBucket("persisted", cmpResult.PersistedFindings)

	proof := Proof{
		Operation:       "scan_comparison",
		ResultDigest:    ComputeResultDigest("scan_comparison", canonical...),
		Audience:        scope.Audience,
		PassID:          newRec.AssessmentID,
		RootID:          scope.RootID,
		RootIncarnation: scope.RootIncarnation,
		BaselineScanID:  resolvedOld,
		ScopeComplete:   scopeComplete,
		Withheld:        scope.Withheld,
		IsSubtotal:      isSubtotal,
	}
	digest := ComputeProofDigest(proof)
	for i := range rows {
		rows[i].ProofDigest = digest
	}
	return rows, nil
}

// readScanAccounting is a pure read-only preview of workflow scan accounting
// scoped to this root before computing rows. It records nothing; accounting is
// recorded only by the workflow gate's host action.
func (p *Provider) readScanAccounting(ctx context.Context, scope RootScope, sessionID string, req recordrelations.Request) ([]recordrelations.ScanAccountingRow, error) {
	if p.Accounting == nil || strings.TrimSpace(sessionID) == "" {
		return nil, ErrScanAccountingNotInWorkflow
	}
	selector, err := parseSelectorArg(reqString(req, "selector"))
	if err != nil {
		return nil, err
	}
	expectedRevision := reqString(req, "inventory_revision")
	preview, err := p.Accounting.PreviewAccounting(ctx, sessionID, scope.CanonicalPath, selector, expectedRevision)
	if err != nil {
		return nil, err
	}
	scopeComplete := preview.ScopeComplete && !scope.Partial && !scope.Withheld
	isSubtotal := preview.IsSubtotal || scope.Withheld || scope.Partial || !scopeComplete
	canonical := make([]string, 0, len(preview.Rows))
	rows := make([]recordrelations.ScanAccountingRow, 0, len(preview.Rows))
	for _, r := range preview.Rows {
		canonical = append(canonical, fmt.Sprintf("%s|%s|%t|%t|%t|%t", r.GroupID, r.Status, r.Selected, r.Candidate, r.Locationless, r.MixedLocations))
		rows = append(rows, recordrelations.ScanAccountingRow{
			RootId:           scope.RootID,
			GroupId:          r.GroupID,
			Status:           r.Status,
			Selected:         boolInt64(r.Selected),
			Candidate:        boolInt64(r.Candidate),
			Locationless:     boolInt64(r.Locationless),
			MixedLocations:   boolInt64(r.MixedLocations),
			WorkflowRevision: stringPtr(preview.WorkflowRevision),
			ScopeComplete:    boolInt64(scopeComplete),
			Withheld:         boolInt64(scope.Withheld),
			IsSubtotal:       boolInt64(isSubtotal),
		})
	}
	proof := Proof{
		Operation:         "scan_accounting",
		ResultDigest:      ComputeResultDigest("scan_accounting", canonical...),
		Audience:          scope.Audience,
		PassID:            preview.PassID,
		RootID:            scope.RootID,
		RootIncarnation:   scope.RootIncarnation,
		InventoryRevision: preview.InventoryRevision,
		ScopeComplete:     scopeComplete,
		Withheld:          scope.Withheld,
		IsSubtotal:        isSubtotal,
	}
	digest := ComputeProofDigest(proof)
	for i := range rows {
		rows[i].ProofDigest = digest
	}
	return rows, nil
}
