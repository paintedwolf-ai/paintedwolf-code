package records

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/db"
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
	severity *api.FindingLevel
	count    int64
}

// severityCounts splits a reader's visible scan counts by severity, or gives
// one total without a severity when there is no split or counts are unknown.
func severityCounts(counts scanfindings.ScanCounts) []severityCount {
	if !counts.Known {
		return []severityCount{{count: 0}}
	}
	if len(counts.ByLevel) == 0 {
		var total int64
		if counts.Stored != nil {
			total = *counts.Stored
		}
		return []severityCount{{count: total}}
	}
	bySeverity := map[api.FindingLevel]int64{}
	for lvl, n := range counts.ByLevel {
		bySeverity[normalizeSeverity(api.FindingLevel(lvl))] += int64(n)
	}
	var out []severityCount
	for _, sev := range closedSeverities {
		if n, ok := bySeverity[sev]; ok {
			out = append(out, severityCount{severity: stringPtr(sev), count: n})
		}
	}
	return out
}

// visibleScan reads one scan as the reader sees it. Counts that cannot be
// checked leave its coverage unknown, so no answer about it claims to be whole.
func (p *Provider) visibleScan(ctx context.Context, view PassReadSession, visible scanfindings.InventoryScope, scanID string) (*api.CodeScan, scanfindings.ScanCounts, error) {
	rec, err := p.loadScanByID(ctx, view, scanID)
	if err != nil || rec == nil {
		return nil, scanfindings.ScanCounts{}, err
	}
	scoped, counts := visible.ViewScan(*rec)
	if counts.Unchecked || !counts.Known {
		scoped.CoverageStatus = ""
	}
	return &scoped, counts, nil
}

func (p *Provider) readScanTotals(ctx context.Context, scope RootScope, req recordrelations.Request) ([]recordrelations.ScanTotalsRow, []recordrelations.Incomplete, error) {
	if p.Coordinator == nil {
		return nil, nil, fmt.Errorf("scan coordinator not configured")
	}
	visible, err := scope.inventory(ctx)
	if err != nil {
		return nil, nil, err
	}
	scanID := reqString(req, "scan_id")
	var rows []recordrelations.ScanTotalsRow
	var gaps []recordrelations.Incomplete
	err = p.inView(ctx, func(view PassReadSession) error {
		passID, allowed, err := p.matchAuthorizedPassForScan(ctx, view, scope, scanID)
		if err != nil {
			return err
		}
		if !allowed {
			return &scanbase.DrilldownReject{Code: policycode.ScanNotFound, Data: map[string]any{"scan_id": scanID}}
		}
		rec, counts, err := p.visibleScan(ctx, view, visible, scanID)
		if err != nil {
			return err
		}
		if rec == nil || rec.CanonicalPath != scope.CanonicalPath {
			return &scanbase.DrilldownReject{Code: policycode.ScanNotFound, Data: map[string]any{"scan_id": scanID}}
		}
		unplaced, err := p.passGaps(ctx, view, scope, passID)
		if err != nil {
			return err
		}
		answer := answerScope{withheld: counts.Withheld,
			complete: rec.Status == api.CodeScanStatusComplete && rec.CoverageStatus == api.ScanCoverageComplete && !counts.Withheld}
		scopeComplete, withheldFlag, isSubtotal := answer.flags()
		var canonical []string
		for _, c := range severityCounts(counts) {
			canonical = append(canonical, fmt.Sprintf("%s|%s|%s|%d", rec.ScannerID, rec.Status, textOrEmpty(c.severity), c.count))
			rows = append(rows, recordrelations.ScanTotalsRow{
				RootId:        scope.RootID,
				Severity:      c.severity,
				State:         stringPtr(rec.Status),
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
		gaps = slices.Concat(unplaced, scanGaps(scope.RootID, counts.Withheld, []api.CodeScan{*rec}, nil))
		return nil
	})
	return rows, gaps, err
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

func (p *Provider) readScanTotalsForPass(ctx context.Context, scope RootScope, req recordrelations.Request) ([]recordrelations.ScanTotalsForPassRow, []recordrelations.Incomplete, error) {
	visible, err := scope.inventory(ctx)
	if err != nil {
		return nil, nil, err
	}
	passID := reqString(req, "pass_id")
	var rows []recordrelations.ScanTotalsForPassRow
	var incomplete []recordrelations.Incomplete
	err = p.inView(ctx, func(view PassReadSession) error {
		passes, err := p.loadScopedPasses(ctx, view, scope)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(passes, func(item scanbase.PassWithScans) bool { return item.Pass.PassID == passID })
		if i < 0 {
			return &scanbase.DrilldownReject{Code: policycode.ScanPassNotFound, Data: map[string]any{"pass_id": passID}}
		}
		item := passes[i]
		incomplete = unreadableGap(item)
		if item.Unread() {
			return nil
		}
		if view != nil {
			detail, err := view.PassDetail(ctx, passID, scope.CanonicalPath, true)
			if db.IsDamaged(err) {
				item.Damaged = err
				incomplete = unreadableGap(item)
				return nil
			}
			if err != nil {
				return err
			}
			if detail == nil {
				return &scanbase.DrilldownReject{Code: policycode.ScanPassNotFound, Data: map[string]any{"pass_id": passID}}
			}
			item = *detail
		}
		unplaced, err := p.passGaps(ctx, view, scope, passID)
		if err != nil {
			return err
		}
		incomplete = append(incomplete, unplaced...)
		pass := item.Pass
		var scans []api.CodeScan
		var scanCounts []scanfindings.ScanCounts
		withheld := false
		anyUnchecked := false
		for _, sc := range item.Scans {
			if visible.RootPath != "" && sc.CanonicalPath != visible.RootPath {
				continue
			}
			scoped, counts := visible.ViewScan(sc)
			scans = append(scans, scoped)
			scanCounts = append(scanCounts, counts)
			withheld = withheld || counts.Withheld
			anyUnchecked = anyUnchecked || counts.Unchecked
		}
		owed, err := pass.OwedScans(scope.RootID, scans)
		if err != nil {
			return err
		}
		incomplete = append(incomplete, scanGaps(scope.RootID, withheld, scans, owed)...)
		root, _ := pass.RequiredRoot(scope.RootID)
		covered, err := scanbase.AnswerRequiredRoot(passID, root, scans)
		if err != nil {
			return err
		}
		incomplete = append(incomplete, notCompletedGap(scope.RootID, covered.MissingCategoryCount)...)
		answer := answerScope{
			complete: covered.Complete && !withheld && !anyUnchecked,
			withheld: withheld,
		}
		digest := scope.proofDigest(answer, scanbase.PassProof{
			Operation:         "scan_totals_for_pass",
			ResultDigest:      covered.ResultDigest,
			PassID:            passID,
			InventoryRevision: covered.InventoryRevision,
		})
		scopeComplete, withheldFlag, isSubtotal := answer.flags()
		row := func(scanID, scanner string, state api.CodeScanStatus, c severityCount) recordrelations.ScanTotalsForPassRow {
			return recordrelations.ScanTotalsForPassRow{
				RootId: scope.RootID, ScanId: scanID, Severity: c.severity, State: stringPtr(state),
				FindingCount: c.count, Scanner: stringPtr(scanner),
				ScopeComplete: scopeComplete, Withheld: withheldFlag, IsSubtotal: isSubtotal, ProofDigest: digest,
			}
		}
		for idx, s := range scans {
			for _, c := range severityCounts(scanCounts[idx]) {
				rows = append(rows, row(s.ID, s.ScannerID, s.Status, c))
			}
		}
		if len(owed) == 0 {
			return nil
		}
		fallback := api.FullPassMemberWaitingForPass
		if pass.State != scanbase.PassStateRunning {
			fallback = api.FullPassMemberNotStarted
		}
		for _, s := range owed {
			phase := fallback
			if mPhase, ok := item.MemberPhase(scope.CanonicalPath, s.ScannerID); ok && mPhase != api.FullPassMemberStarted {
				phase = mPhase
			}
			state := api.CodeScanStatusPending
			if phase == api.FullPassMemberNotStarted {
				state = api.CodeScanStatusCanceled
			}
			r := row("", s.ScannerID, api.CodeScanStatus(state), severityCount{})
			r.PassPhase = stringPtr(string(phase))
			rows = append(rows, r)
		}
		return nil
	})
	return rows, incomplete, err
}

func (p *Provider) readScanComparison(ctx context.Context, scope RootScope, req recordrelations.Request) ([]recordrelations.ScanComparisonRow, []recordrelations.Incomplete, error) {
	if p.Coordinator == nil {
		return nil, nil, fmt.Errorf("scan coordinator not configured")
	}
	visible, err := scope.inventory(ctx)
	if err != nil {
		return nil, nil, err
	}
	newScanID := reqString(req, "new_scan_id")
	oldScanID := reqString(req, "old_scan_id")

	var newPassID, oldPassID, resolvedOld string
	var newRec, oldRec *api.CodeScan
	var unplaced []recordrelations.Incomplete
	err = p.inView(ctx, func(view PassReadSession) error {
		var newAllowed bool
		var err error
		newPassID, newAllowed, err = p.matchAuthorizedPassForScan(ctx, view, scope, newScanID)
		if err != nil {
			return err
		}
		newRec, err = p.loadScanByID(ctx, view, newScanID)
		if err != nil {
			return err
		}
		if newRec == nil {
			return &scanbase.CompareReject{Code: policycode.ScanCompareNewNotFound, Data: map[string]any{"new_scan_id": newScanID}}
		}
		if !newAllowed || newRec.CanonicalPath != scope.CanonicalPath {
			return &scanbase.CompareReject{Code: policycode.ScanCompareProjectMismatch, Data: map[string]any{"new_scan_id": newScanID}}
		}
		resolvedOld, err = scanbase.ResolveCompareBaseline(ctx, p.Coordinator, oldScanID, newScanID, func(ctx context.Context, candidate api.CodeScan) (bool, error) {
			_, allowed, err := p.matchAuthorizedPassForScan(ctx, view, scope, candidate.ID)
			return allowed, err
		})
		if err != nil {
			return err
		}
		var oldAllowed bool
		oldPassID, oldAllowed, err = p.matchAuthorizedPassForScan(ctx, view, scope, resolvedOld)
		if err != nil {
			return err
		}
		oldRec, err = p.loadScanByID(ctx, view, resolvedOld)
		if err != nil {
			return err
		}
		if oldRec == nil {
			return &scanbase.CompareReject{Code: policycode.ScanCompareOldNotFound, Data: map[string]any{"old_scan_id": resolvedOld}}
		}
		if !oldAllowed || oldRec.CanonicalPath != scope.CanonicalPath {
			return &scanbase.CompareReject{Code: policycode.ScanCompareProjectMismatch, Data: map[string]any{"old_scan_id": resolvedOld}}
		}
		unplaced, err = p.passGaps(ctx, view, scope, newPassID, oldPassID)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	cmpResult, cmpWithheld, err := scanbase.CompareScoped(ctx, p.Coordinator, *oldRec, *newRec, &visible)
	if err != nil {
		return nil, nil, err
	}
	answer := answerScope{withheld: cmpWithheld}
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
	appendBucket(ComparisonChangeNew, cmpResult.NewFindings)
	appendBucket(ComparisonChangeResolved, cmpResult.ResolvedFindings)
	appendBucket(ComparisonChangePersisted, cmpResult.PersistedFindings)

	incomplete := slices.Concat(unplaced, scanGaps(scope.RootID, answer.withheld, []api.CodeScan{*newRec, *oldRec}, nil))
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
// scoped to this root before computing rows. Rows describe the inventory as it
// is now; asking about an earlier revision marks them incomplete and names the
// current one. It records nothing; only the workflow gate's host action does.
func (p *Provider) readScanAccounting(ctx context.Context, scope RootScope, sessionID string, req recordrelations.Request) ([]recordrelations.ScanAccountingRow, []recordrelations.Incomplete, error) {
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
	canonical := make([]string, 0, len(preview.Rows)+1)
	canonical = append(canonical, "candidate|"+preview.CandidateState)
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
			CandidateState:   preview.CandidateState,
		})
	}
	var gaps []recordrelations.Incomplete
	err = p.inView(ctx, func(view PassReadSession) error {
		run, err := p.runPasses(ctx, view, scope, preview.Scans)
		if err != nil {
			return err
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
		gaps, err = p.runGaps(ctx, view, scope, run)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	gaps = append(gaps, detailGaps(scope.RootID, preview.Withheld, preview.Scans)...)
	if preview.RevisionMoved {
		gaps = append(gaps, recordrelations.Incomplete{Reason: recordrelations.ReasonInventoryRevisionMoved, Subject: preview.InventoryRevision, Count: 1})
	}
	return rows, gaps, nil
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
