package records

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/pkg/api"
)

// answerScope is what every computed answer says about how much it covers.
type answerScope struct {
	complete, withheld bool
}

func (a answerScope) flags() (scopeComplete, withheld, isSubtotal int64) {
	return boolInt64(a.complete), boolInt64(a.withheld), boolInt64(!a.complete)
}

type severityCount struct {
	severity *string
	count    int64
}

// severityCounts splits a scan's findings by severity, or gives one total
// without a severity when the scan has no split.
func severityCounts(s api.CodeScan) []severityCount {
	if len(s.FindingsByLevel) == 0 {
		return []severityCount{{count: int64(s.FindingsCount)}}
	}
	counts := map[string]int64{}
	for lvl, n := range s.FindingsByLevel {
		counts[normalizeSeverity(api.FindingLevel(lvl))] += int64(n)
	}
	var out []severityCount
	for _, level := range closedSeverities {
		sev := string(level)
		if n, ok := counts[sev]; ok {
			out = append(out, severityCount{severity: stringPtr(sev), count: n})
		}
	}
	return out
}

// countsUnchecked reports that a scan's findings are no longer stored, so its
// counts cannot be narrowed to a reader or to open findings.
func countsUnchecked(s api.CodeScan) bool {
	return s.DetailPrunedAt != "" && s.FindingsCount > 0
}

// visibleScan reads one scan as the reader sees it. Counts that cannot be
// checked leave its coverage unknown, so no answer about it claims to be whole.
func (p *Provider) visibleScan(ctx context.Context, visible scanfindings.InventoryScope, scanID string) (*api.CodeScan, bool, error) {
	rec, err := p.Coordinator.Get(ctx, scanID)
	if err != nil || rec == nil {
		return nil, false, err
	}
	if rec.DetailPrunedAt != "" {
		if rec, err = p.Coordinator.Summary(ctx, scanID); err != nil || rec == nil {
			return nil, false, err
		}
		if countsUnchecked(*rec) {
			rec.CoverageStatus = ""
		}
		return rec, false, nil
	}
	scoped, withheld := visible.Scan(*rec)
	return &scoped, withheld, nil
}

func (p *Provider) readScanTotals(ctx context.Context, scope RootScope, cache *statementScopeCache, req recordrelations.Request) ([]recordrelations.ScanTotalsRow, []recordrelations.Incomplete, error) {
	if p.Coordinator == nil {
		return nil, nil, fmt.Errorf("scan coordinator not configured")
	}
	visible, err := scope.inventory(ctx)
	if err != nil {
		return nil, nil, err
	}
	scanID := reqString(req, "scan_id")
	passID, allowed, err := p.matchAuthorizedPassForScan(ctx, scope, cache, scanID)
	if err != nil {
		return nil, nil, err
	}
	if !allowed {
		return nil, nil, &scanbase.DrilldownReject{Code: policycode.ScanNotFound, Data: map[string]any{"scan_id": scanID}}
	}
	rec, withheld, err := p.visibleScan(ctx, visible, scanID)
	if err != nil {
		return nil, nil, err
	}
	if rec == nil || rec.CanonicalPath != scope.CanonicalPath {
		return nil, nil, &scanbase.DrilldownReject{Code: policycode.ScanNotFound, Data: map[string]any{"scan_id": scanID}}
	}
	unrecorded, err := p.unrecordedRoots(ctx, scope, passID)
	if err != nil {
		return nil, nil, err
	}
	answer := answerScope{withheld: withheld,
		complete: rec.Status == api.CodeScanStatusComplete && rec.CoverageStatus == api.ScanCoverageComplete && !withheld}
	scopeComplete, withheldFlag, isSubtotal := answer.flags()
	var rows []recordrelations.ScanTotalsRow
	var canonical []string
	for _, c := range severityCounts(*rec) {
		canonical = append(canonical, fmt.Sprintf("%s|%s|%s|%d", rec.ScannerID, rec.Status, textOrEmpty(c.severity), c.count))
		rows = append(rows, recordrelations.ScanTotalsRow{
			RootId:        scope.RootID,
			Severity:      c.severity,
			State:         stringPtr(string(rec.Status)),
			FindingCount:  c.count,
			Scanner:       stringPtr(rec.ScannerID),
			ScopeComplete: scopeComplete,
			Withheld:      withheldFlag,
			IsSubtotal:    isSubtotal,
		})
	}
	digest := scope.proofDigest(answer, scanbase.PassProof{
		Operation:    "scan_totals",
		ResultDigest: scanbase.ComputeResultDigest("scan_totals", canonical...),
		PassID:       passID,
	})
	for i := range rows {
		rows[i].ProofDigest = digest
	}
	return rows, slices.Concat(unrecorded, scanGaps(scope.RootID, withheld, []api.CodeScan{*rec}, nil)), nil
}

func (s RootScope) proofDigest(answer answerScope, proof scanbase.PassProof) string {
	proof.Audience = s.Audience
	proof.RootID = s.RootID
	proof.RootIncarnation = s.RootIncarnation
	proof.ScopeComplete = answer.complete
	proof.Withheld = answer.withheld
	proof.IsSubtotal = !answer.complete
	return scanbase.ComputeProofDigest(proof)
}

func (p *Provider) readScanTotalsForPass(ctx context.Context, scope RootScope, cache *statementScopeCache, req recordrelations.Request) ([]recordrelations.ScanTotalsForPassRow, []recordrelations.Incomplete, error) {
	visible, err := scope.inventory(ctx)
	if err != nil {
		return nil, nil, err
	}
	passID := reqString(req, "pass_id")
	passes, err := p.statementPasses(ctx, scope, cache)
	if err != nil {
		return nil, nil, err
	}
	i := slices.IndexFunc(passes, func(pass scanbase.PassRecord) bool { return pass.PassID == passID })
	if i < 0 {
		return nil, nil, &scanbase.DrilldownReject{Code: policycode.ScanPassNotFound, Data: map[string]any{"pass_id": passID}}
	}
	incomplete, err := p.unrecordedRoots(ctx, scope, passID)
	if err != nil {
		return nil, nil, err
	}
	allScans, err := p.Passes.PassScans(ctx, passID)
	if err != nil {
		return nil, nil, err
	}
	scans, withheld := visible.Scans(allScans)
	owed, err := passes[i].OwedScans(scope.RootID, scans)
	if err != nil {
		return nil, nil, err
	}
	incomplete = append(incomplete, scanGaps(scope.RootID, withheld, scans, owed)...)
	covered, err := scanbase.AnswerPassRoot(passID, passes[i].WantedScanners(scope.RootID), scans)
	if err != nil {
		return nil, nil, err
	}
	answer := answerScope{complete: covered.Complete && !withheld && !slices.ContainsFunc(scans, countsUnchecked), withheld: withheld}
	digest := scope.proofDigest(answer, scanbase.PassProof{
		Operation:         "scan_totals_for_pass",
		ResultDigest:      covered.ResultDigest,
		PassID:            passID,
		InventoryRevision: covered.InventoryRevision,
	})
	scopeComplete, withheldFlag, isSubtotal := answer.flags()
	row := func(scanID, scanner, state string, c severityCount) recordrelations.ScanTotalsForPassRow {
		return recordrelations.ScanTotalsForPassRow{
			RootId: scope.RootID, ScanId: scanID, Severity: c.severity, State: stringPtr(state),
			FindingCount: c.count, Scanner: stringPtr(scanner),
			ScopeComplete: scopeComplete, Withheld: withheldFlag, IsSubtotal: isSubtotal, ProofDigest: digest,
		}
	}
	var rows []recordrelations.ScanTotalsForPassRow
	for _, s := range scans {
		for _, c := range severityCounts(s) {
			rows = append(rows, row(s.ID, s.ScannerID, string(s.Status), c))
		}
	}
	if len(owed) == 0 {
		return rows, incomplete, nil
	}
	phases, err := p.unstartedPhases(ctx, scope, passes[i])
	if err != nil {
		return nil, nil, err
	}
	for _, s := range owed {
		phase := phases(s.ScannerID)
		state := api.CodeScanStatusPending
		if phase == api.FullPassMemberNotStarted {
			state = api.CodeScanStatusCanceled
		}
		r := row("", s.ScannerID, string(state), severityCount{})
		r.PassPhase = stringPtr(string(phase))
		rows = append(rows, r)
	}
	return rows, incomplete, nil
}

// unstartedPhases reports where a scanner without a scan of this root stands.
func (p *Provider) unstartedPhases(ctx context.Context, scope RootScope, pass scanbase.PassRecord) (func(scanner string) api.FullPassMemberPhase, error) {
	fullPass, err := p.Passes.FullPass(ctx, pass.PassID)
	if err != nil {
		return nil, err
	}
	fallback := api.FullPassMemberWaitingForPass
	if pass.State != scanbase.PassStateRunning {
		fallback = api.FullPassMemberNotStarted
	}
	return func(scanner string) api.FullPassMemberPhase {
		if fullPass != nil {
			for _, m := range fullPass.Members {
				path := m.CanonicalPath
				if path == "" {
					path = fullPass.CanonicalPath
				}
				if path == scope.CanonicalPath && m.ScannerID == scanner && m.Phase != api.FullPassMemberStarted {
					return m.Phase
				}
			}
		}
		return fallback
	}, nil
}

func (p *Provider) readScanComparison(ctx context.Context, scope RootScope, cache *statementScopeCache, req recordrelations.Request) ([]recordrelations.ScanComparisonRow, []recordrelations.Incomplete, error) {
	if p.Coordinator == nil {
		return nil, nil, fmt.Errorf("scan coordinator not configured")
	}
	visible, err := scope.inventory(ctx)
	if err != nil {
		return nil, nil, err
	}
	newScanID := reqString(req, "new_scan_id")
	oldScanID := reqString(req, "old_scan_id")

	newPassID, newAllowed, err := p.matchAuthorizedPassForScan(ctx, scope, cache, newScanID)
	if err != nil {
		return nil, nil, err
	}
	newRec, err := p.Coordinator.Get(ctx, newScanID)
	if err != nil {
		return nil, nil, err
	}
	if newRec == nil {
		return nil, nil, &scanbase.CompareReject{Code: policycode.ScanCompareNewNotFound, Data: map[string]any{"new_scan_id": newScanID}}
	}
	if !newAllowed || newRec.CanonicalPath != scope.CanonicalPath {
		return nil, nil, &scanbase.CompareReject{Code: policycode.ScanCompareProjectMismatch, Data: map[string]any{"new_scan_id": newScanID}}
	}
	resolvedOld := oldScanID
	if resolvedOld == "" && p.Passes != nil && scope.ProjectID != "" && scope.RootID != "" {
		scopedScans, _, err := p.listRootScans(ctx, scope, false)
		if err != nil {
			return nil, nil, err
		}
		seenNew := false
		for _, candidate := range scopedScans {
			if !seenNew {
				if candidate.ID == newScanID {
					seenNew = true
					continue
				}
				if candidate.CreatedAt.After(newRec.CreatedAt) {
					continue
				}
			}
			if scanbase.CompatibleBaseline(candidate, *newRec) {
				resolvedOld = candidate.ID
				break
			}
		}
		if resolvedOld == "" {
			return nil, nil, &scanbase.CompareReject{
				Code: policycode.ScanCompareOldNotFound,
				Data: map[string]any{"reason": "no_previous_complete", "scan_baseline_missing": true},
			}
		}
	} else {
		resolvedOld, err = scanbase.ResolveCompareBaseline(ctx, p.Coordinator, oldScanID, newScanID)
		if err != nil {
			return nil, nil, err
		}
	}
	oldPassID, oldAllowed, err := p.matchAuthorizedPassForScan(ctx, scope, cache, resolvedOld)
	if err != nil {
		return nil, nil, err
	}
	oldRec, err := p.Coordinator.Get(ctx, resolvedOld)
	if err != nil {
		return nil, nil, err
	}
	if oldRec == nil {
		return nil, nil, &scanbase.CompareReject{Code: policycode.ScanCompareOldNotFound, Data: map[string]any{"old_scan_id": resolvedOld}}
	}
	if !oldAllowed || oldRec.CanonicalPath != scope.CanonicalPath {
		return nil, nil, &scanbase.CompareReject{Code: policycode.ScanCompareProjectMismatch, Data: map[string]any{"old_scan_id": resolvedOld}}
	}
	cmpResult, err := p.Coordinator.Compare(ctx, resolvedOld, newScanID)
	if err != nil {
		return nil, nil, err
	}
	unrecorded, err := p.unrecordedRoots(ctx, scope, newPassID, oldPassID)
	if err != nil {
		return nil, nil, err
	}
	_, newWithheld := visible.Scan(*newRec)
	_, oldWithheld := visible.Scan(*oldRec)
	answer := answerScope{withheld: newWithheld || oldWithheld}
	answer.complete = newRec.CoverageStatus == api.ScanCoverageComplete && oldRec.CoverageStatus == api.ScanCoverageComplete &&
		!answer.withheld && !cmpResult.Truncated
	scopeComplete, withheld, isSubtotal := answer.flags()

	var rows []recordrelations.ScanComparisonRow
	var canonical []string
	appendBucket := func(changeKind string, findings []api.SecurityFinding) {
		for _, f := range visible.Findings(findings) {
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
				ScopeComplete:  scopeComplete,
				Withheld:       withheld,
				IsSubtotal:     isSubtotal,
			})
		}
	}
	appendBucket("new", cmpResult.NewFindings)
	appendBucket("resolved", cmpResult.ResolvedFindings)
	appendBucket("persisted", cmpResult.PersistedFindings)

	incomplete := slices.Concat(unrecorded, scanGaps(scope.RootID, answer.withheld, []api.CodeScan{*newRec, *oldRec}, nil))
	if cmpResult.Truncated {
		incomplete = append(incomplete, recordrelations.Incomplete{Reason: recordrelations.ReasonBudget, Subject: scope.RootID, Count: 1})
	}
	digest := scope.proofDigest(answer, scanbase.PassProof{
		Operation:      "scan_comparison",
		ResultDigest:   scanbase.ComputeResultDigest("scan_comparison", canonical...),
		PassID:         newPassID,
		BaselineScanID: resolvedOld,
	})
	for i := range rows {
		rows[i].ProofDigest = digest
	}
	return rows, incomplete, nil
}

// readScanAccounting is a pure read-only preview of workflow scan accounting
// scoped to this root before computing rows. It records nothing; accounting is
// recorded only by the workflow gate's host action.
func (p *Provider) readScanAccounting(ctx context.Context, scope RootScope, cache *statementScopeCache, sessionID string, req recordrelations.Request) ([]recordrelations.ScanAccountingRow, []recordrelations.Incomplete, error) {
	if p.Accounting == nil || strings.TrimSpace(sessionID) == "" {
		return nil, nil, ErrScanAccountingNotInWorkflow
	}
	selector, err := parseSelectorArg(reqString(req, "selector"))
	if err != nil {
		return nil, nil, err
	}
	visible, err := scope.inventory(ctx)
	if err != nil {
		return nil, nil, err
	}
	preview, err := p.Accounting.PreviewAccounting(ctx, sessionID, visible, selector, reqString(req, "inventory_revision"))
	if err != nil {
		return nil, nil, err
	}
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
			ScopeComplete:    boolInt64(preview.ScopeComplete),
			Withheld:         boolInt64(preview.Withheld),
			IsSubtotal:       boolInt64(preview.IsSubtotal),
		})
	}
	run, err := p.runPasses(ctx, scope, cache, preview.Scans)
	if err != nil {
		return nil, nil, err
	}
	proof := scanbase.PassProof{
		Operation:         "scan_accounting",
		ResultDigest:      scanbase.ComputeResultDigest("scan_accounting", canonical...),
		Audience:          scope.Audience,
		PassID:            run.newestPassID(),
		RootID:            scope.RootID,
		RootIncarnation:   scope.RootIncarnation,
		InventoryRevision: preview.InventoryRevision,
		ScopeComplete:     preview.ScopeComplete,
		Withheld:          preview.Withheld,
		IsSubtotal:        preview.IsSubtotal,
	}
	digest := scanbase.ComputeProofDigest(proof)
	for i := range rows {
		rows[i].ProofDigest = digest
	}
	gaps, err := p.runGaps(ctx, scope, run)
	if err != nil {
		return nil, nil, err
	}
	return rows, append(gaps, detailGaps(scope.RootID, preview.Withheld, preview.Scans)...), nil
}

// AccountingNotInWorkflowError is a typed coded error for scan_accounting()
// outside an active workflow run.
type AccountingNotInWorkflowError struct{}

func (e *AccountingNotInWorkflowError) Error() string {
	return policycode.ScanAccountingNotInWorkflow.String()
}
func (e *AccountingNotInWorkflowError) RejectCode() policycode.Code {
	return policycode.ScanAccountingNotInWorkflow
}
func (e *AccountingNotInWorkflowError) RejectData() map[string]any {
	return map[string]any{"reason": "no_active_workflow_run"}
}

// ErrScanAccountingNotInWorkflow is returned when scan_accounting() is
// queried outside an active workflow run.
var ErrScanAccountingNotInWorkflow error = &AccountingNotInWorkflowError{}
