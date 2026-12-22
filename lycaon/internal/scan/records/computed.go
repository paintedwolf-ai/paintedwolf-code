package records

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/pkg/api"
)

func (p *Provider) readScanTotals(ctx context.Context, scope RootScope, req recordrelations.Request) ([]recordrelations.ScanTotalsRow, error) {
	if p.Coordinator == nil {
		return nil, fmt.Errorf("scan coordinator not configured")
	}
	scanID := reqString(req, "scan_id")
	rec, err := p.Coordinator.Summary(ctx, scanID)
	if err != nil {
		return nil, err
	}
	if rec == nil || (scope.CanonicalPath != "" && rec.CanonicalPath != scope.CanonicalPath) {
		return nil, &scanbase.DrilldownReject{Code: scanbase.DrilldownRejectNotFound, Data: map[string]any{"scan_id": scanID}}
	}
	scopeComplete := rec.Status == api.CodeScanStatusComplete && rec.CoverageStatus == api.ScanCoverageComplete && !scope.Partial && !scope.Withheld
	isSubtotal := scope.Withheld || scope.Partial || !scopeComplete
	proof := Proof{
		Audience:        scope.Audience,
		PassID:          rec.AssessmentID,
		RootID:          scope.RootID,
		RootIncarnation: scope.RootIncarnation,
		ScopeComplete:   scopeComplete,
		Withheld:        scope.Withheld,
		IsSubtotal:      isSubtotal,
	}
	digest := ComputeProofDigest(proof)
	scanner := stringPtr(rec.ScannerID)
	state := stringPtr(string(rec.Status))

	if len(rec.FindingsByLevel) == 0 {
		return []recordrelations.ScanTotalsRow{{
			RootId:        scope.RootID,
			State:         state,
			FindingCount:  int64(rec.FindingsCount),
			Scanner:       scanner,
			ScopeComplete: boolInt64(scopeComplete),
			Withheld:      boolInt64(scope.Withheld),
			IsSubtotal:    boolInt64(isSubtotal),
			ProofDigest:   digest,
		}}, nil
	}
	counts := map[string]int64{}
	for lvl, n := range rec.FindingsByLevel {
		counts[normalizeSeverity(api.FindingLevel(lvl))] += int64(n)
	}
	rows := make([]recordrelations.ScanTotalsRow, 0, len(ClosedSeverities))
	for _, sev := range ClosedSeverities {
		n, ok := counts[sev]
		if !ok {
			continue
		}
		rows = append(rows, recordrelations.ScanTotalsRow{
			RootId:        scope.RootID,
			Severity:      stringPtr(sev),
			State:         state,
			FindingCount:  n,
			Scanner:       scanner,
			ScopeComplete: boolInt64(scopeComplete),
			Withheld:      boolInt64(scope.Withheld),
			IsSubtotal:    boolInt64(isSubtotal),
			ProofDigest:   digest,
		})
	}
	return rows, nil
}

func (p *Provider) readScanTotalsForPass(ctx context.Context, scope RootScope, req recordrelations.Request) ([]recordrelations.ScanTotalsForPassRow, error) {
	passID := reqString(req, "pass_id")
	var fullPass *scanbase.FullPass
	if p.Passes != nil {
		var err error
		fullPass, err = p.Passes.GetFullPass(ctx, passID)
		if err != nil {
			return nil, err
		}
	}
	scans, err := p.listRootScans(ctx, scope)
	if err != nil {
		return nil, err
	}
	var passScans []api.CodeScan
	for _, s := range scans {
		if s.AssessmentID == passID {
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
	proof := Proof{
		Audience:        scope.Audience,
		PassID:          passID,
		RootID:          scope.RootID,
		RootIncarnation: scope.RootIncarnation,
		ScopeComplete:   scopeComplete,
		Withheld:        scope.Withheld,
		IsSubtotal:      isSubtotal,
	}
	digest := ComputeProofDigest(proof)

	var rows []recordrelations.ScanTotalsForPassRow
	for _, s := range passScans {
		scanner := stringPtr(s.ScannerID)
		state := stringPtr(string(s.Status))
		if len(s.FindingsByLevel) == 0 {
			rows = append(rows, recordrelations.ScanTotalsForPassRow{
				RootId:        scope.RootID,
				ScanId:        s.ID,
				State:         state,
				FindingCount:  int64(s.FindingsCount),
				Scanner:       scanner,
				ScopeComplete: boolInt64(scopeComplete),
				Withheld:      boolInt64(scope.Withheld),
				IsSubtotal:    boolInt64(isSubtotal),
				ProofDigest:   digest,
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
				ProofDigest:   digest,
			})
		}
	}
	if fullPass != nil {
		for _, m := range fullPass.Members {
			if m.Phase == api.FullPassMemberStarted {
				continue
			}
			state := string(api.CodeScanStatusPending)
			if m.Phase == api.FullPassMemberNotStarted {
				state = string(api.CodeScanStatusCanceled)
			}
			rows = append(rows, recordrelations.ScanTotalsForPassRow{
				RootId:        scope.RootID,
				ScanId:        m.ScanID,
				State:         stringPtr(state),
				FindingCount:  0,
				Scanner:       stringPtr(m.ScannerID),
				PassPhase:     stringPtr(string(m.Phase)),
				ScopeComplete: boolInt64(scopeComplete),
				Withheld:      boolInt64(scope.Withheld),
				IsSubtotal:    boolInt64(isSubtotal),
				ProofDigest:   digest,
			})
		}
	}
	return rows, nil
}

func (p *Provider) readScanComparison(ctx context.Context, scope RootScope, req recordrelations.Request) ([]recordrelations.ScanComparisonRow, error) {
	if p.Coordinator == nil {
		return nil, fmt.Errorf("scan coordinator not configured")
	}
	newScanID := reqString(req, "new_scan_id")
	oldScanID := reqString(req, "old_scan_id")

	newRec, err := p.Coordinator.Get(ctx, newScanID)
	if err != nil {
		return nil, err
	}
	if newRec == nil {
		return nil, &scanbase.CompareReject{Code: scanbase.CompareRejectNewNotFound, Data: map[string]any{"new_scan_id": newScanID}}
	}
	if scope.CanonicalPath != "" && newRec.CanonicalPath != scope.CanonicalPath {
		return nil, &scanbase.CompareReject{Code: scanbase.CompareRejectProjectMismatch, Data: map[string]any{"new_scan_id": newScanID}}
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
	if scope.CanonicalPath != "" && oldRec.CanonicalPath != scope.CanonicalPath {
		return nil, &scanbase.CompareReject{Code: scanbase.CompareRejectProjectMismatch, Data: map[string]any{"old_scan_id": resolvedOld}}
	}
	cmpResult, err := p.Coordinator.Compare(ctx, resolvedOld, newScanID)
	if err != nil {
		return nil, err
	}
	scopeComplete := newRec.CoverageStatus == api.ScanCoverageComplete && oldRec.CoverageStatus == api.ScanCoverageComplete && !scope.Partial && !scope.Withheld
	isSubtotal := scope.Withheld || scope.Partial || !scopeComplete
	proof := Proof{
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

	appendBucket := func(rows []recordrelations.ScanComparisonRow, changeKind string, findings []api.SecurityFinding) []recordrelations.ScanComparisonRow {
		for _, f := range findings {
			var path string
			var line int
			if len(f.Locations) > 0 {
				path = f.Locations[0].URI
				line = f.Locations[0].StartLine
			}
			rows = append(rows, recordrelations.ScanComparisonRow{
				RootId:         scope.RootID,
				ChangeKind:     changeKind,
				Fingerprint:    f.Fingerprints.Primary,
				Severity:       normalizeSeverity(f.Level),
				RuleId:         f.RuleID,
				Path:           stringPtr(path),
				Line:           int64Ptr(line),
				BaselineScanId: resolvedOld,
				ScopeComplete:  boolInt64(scopeComplete),
				Withheld:       boolInt64(scope.Withheld),
				IsSubtotal:     boolInt64(isSubtotal),
				ProofDigest:    digest,
			})
		}
		return rows
	}
	rows := make([]recordrelations.ScanComparisonRow, 0, len(cmpResult.NewFindings)+len(cmpResult.ResolvedFindings)+len(cmpResult.PersistedFindings))
	rows = appendBucket(rows, "new", cmpResult.NewFindings)
	rows = appendBucket(rows, "resolved", cmpResult.ResolvedFindings)
	rows = appendBucket(rows, "persisted", cmpResult.PersistedFindings)
	return rows, nil
}

// readScanAccounting is a pure read-only preview of workflow scan accounting.
// It records nothing; accounting is recorded only by the workflow gate's host action.
func (p *Provider) readScanAccounting(ctx context.Context, scope RootScope, sessionID string, req recordrelations.Request) ([]recordrelations.ScanAccountingRow, error) {
	if p.Accounting == nil || strings.TrimSpace(sessionID) == "" {
		return nil, ErrScanAccountingNotInWorkflow
	}
	selector, err := parseSelectorArg(reqString(req, "selector"))
	if err != nil {
		return nil, err
	}
	expectedRevision := reqString(req, "inventory_revision")
	preview, err := p.Accounting.PreviewAccounting(ctx, sessionID, selector, expectedRevision)
	if err != nil {
		return nil, err
	}
	scopeComplete := !scope.Partial && !scope.Withheld
	isSubtotal := scope.Withheld || scope.Partial
	proof := Proof{
		Audience:          scope.Audience,
		RootID:            scope.RootID,
		RootIncarnation:   scope.RootIncarnation,
		InventoryRevision: preview.InventoryRevision,
		ScopeComplete:     scopeComplete,
		Withheld:          scope.Withheld,
		IsSubtotal:        isSubtotal,
	}
	digest := ComputeProofDigest(proof)
	rows := make([]recordrelations.ScanAccountingRow, 0, len(preview.Rows))
	for _, r := range preview.Rows {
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
			ProofDigest:      digest,
		})
	}
	return rows, nil
}
