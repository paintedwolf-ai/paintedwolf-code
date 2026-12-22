package records

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/pkg/api"
)

type rootScanScopeCheck struct {
	hasPassStore    bool
	requirePass     bool
	allowedPasses   map[string]bool
	allKnownPasses  map[string]bool
	allowedScanPass map[string]string
}

// buildRootScanScope constructs one positive project/root/incarnation scope
// check shared across list, direct ID, join, and computed scan readers so
// physical path equality alone never grants cross-project authority.
func (p *Provider) buildRootScanScope(ctx context.Context, scope RootScope) (rootScanScopeCheck, error) {
	check := rootScanScopeCheck{
		requirePass: scope.ProjectID != "",
	}
	if p.Passes == nil {
		return check, nil
	}
	check.hasPassStore = true
	passes, err := p.loadRootPasses(ctx, scope)
	if err != nil {
		return check, err
	}
	check.allowedPasses = make(map[string]bool, len(passes))
	for _, pass := range passes {
		check.allowedPasses[pass.PassID] = true
	}
	if lister, ok := p.Passes.(interface {
		PassScans(ctx context.Context, passID string) ([]api.CodeScan, error)
	}); ok {
		check.allowedScanPass = make(map[string]string)
		for _, pass := range passes {
			passScans, pErr := lister.PassScans(ctx, pass.PassID)
			if pErr != nil {
				return check, pErr
			}
			for _, sc := range passScans {
				if scope.CanonicalPath == "" || sc.CanonicalPath == scope.CanonicalPath {
					if _, exists := check.allowedScanPass[sc.ID]; !exists {
						check.allowedScanPass[sc.ID] = pass.PassID
					}
				}
			}
		}
	}
	allPasses, err := p.loadAllPasses(ctx)
	if err != nil {
		return check, err
	}
	check.allKnownPasses = make(map[string]bool, len(allPasses))
	for _, pass := range allPasses {
		check.allKnownPasses[pass.PassID] = true
	}
	return check, nil
}

func (c rootScanScopeCheck) allows(scope RootScope, s *api.CodeScan) (string, bool) {
	if s == nil || scope.CanonicalPath == "" || s.CanonicalPath != scope.CanonicalPath {
		return "", false
	}
	if !c.hasPassStore {
		return s.AssessmentID, !c.requirePass
	}
	if passID, ok := c.allowedScanPass[s.ID]; ok {
		return passID, true
	}
	if s.AssessmentID != "" && c.allowedPasses[s.AssessmentID] {
		return s.AssessmentID, true
	}
	if c.requirePass {
		return "", false
	}
	// Legacy single-project / unscoped unit-test fixtures without ProjectID:
	// still reject any scan belonging to a known foreign/stale pass.
	if s.AssessmentID != "" && c.allKnownPasses[s.AssessmentID] {
		return "", false
	}
	return s.AssessmentID, true
}

func (p *Provider) listRootScans(ctx context.Context, scope RootScope) ([]api.CodeScan, error) {
	if p.Coordinator == nil || scope.CanonicalPath == "" {
		return nil, nil
	}
	check, err := p.buildRootScanScope(ctx, scope)
	if err != nil {
		return nil, err
	}
	listed, err := p.Coordinator.List(ctx, []string{scope.CanonicalPath}, 500)
	if err != nil {
		return nil, err
	}
	out := make([]api.CodeScan, 0, len(listed))
	for _, s := range listed {
		if passID, ok := check.allows(scope, &s); ok {
			s.AssessmentID = passID
			out = append(out, s)
		}
	}
	return out, nil
}

func (p *Provider) loadScopedScanByID(ctx context.Context, scope RootScope, scanID string) (*api.CodeScan, error) {
	if p.Coordinator == nil || scope.CanonicalPath == "" || strings.TrimSpace(scanID) == "" {
		return nil, nil
	}
	check, err := p.buildRootScanScope(ctx, scope)
	if err != nil {
		return nil, err
	}
	rec, err := p.Coordinator.Get(ctx, scanID)
	if err != nil || rec == nil {
		return nil, err
	}
	passID, ok := check.allows(scope, rec)
	if !ok {
		return nil, nil
	}
	rec.AssessmentID = passID
	return rec, nil
}

func (p *Provider) readScanRuns(ctx context.Context, scope RootScope, req recordrelations.Request) ([]recordrelations.ScanRunsRow, error) {
	scans, err := p.listRootScans(ctx, scope)
	if err != nil {
		return nil, err
	}
	wantScanID := reqString(req, "scan_id")
	rows := make([]recordrelations.ScanRunsRow, 0, len(scans))
	for _, s := range scans {
		if wantScanID != "" && s.ID != wantScanID {
			continue
		}
		startedAt := s.CreatedAt.UTC().Format(time.RFC3339)
		if s.StartedAt != nil && !s.StartedAt.IsZero() {
			startedAt = s.StartedAt.UTC().Format(time.RFC3339)
		}
		var completedAt *string
		if s.CompletedAt != nil && !s.CompletedAt.IsZero() {
			v := s.CompletedAt.UTC().Format(time.RFC3339)
			completedAt = &v
		}
		var longRunningAt *string
		if s.LongRunningAt != nil && !s.LongRunningAt.IsZero() {
			v := s.LongRunningAt.UTC().Format(time.RFC3339)
			longRunningAt = &v
		}
		createdAt := s.CreatedAt.UTC().Format(time.RFC3339)
		rows = append(rows, recordrelations.ScanRunsRow{
			ScanId:               s.ID,
			PassId:               stringPtr(s.AssessmentID),
			Scanner:              s.ScannerID,
			RootId:               stringPtr(scope.RootID),
			CanonicalPath:        stringPtr(s.CanonicalPath),
			State:                string(s.Status),
			CoverageState:        string(s.CoverageStatus),
			FingerprintScheme:    s.FingerprintScheme,
			TargetKind:           stringPtr(string(s.TargetKind)),
			TargetPaths:          marshalJSONPtr(s.TargetPaths),
			DeletedPaths:         marshalJSONPtr(s.DeletedPaths),
			Categories:           marshalJSONPtr(s.Categories),
			ScanScope:            stringPtr(s.ScanScope),
			FindingSetId:         stringPtr(s.FindingSetID),
			ExecutionFingerprint: stringPtr(s.ExecutionFingerprint),
			SourceCaptureQuality: stringPtr(s.SourceCaptureQuality),
			SourceAdmissionMode:  stringPtr(s.SourceAdmissionMode),
			FindingsStored:       int64Ptr(s.FindingsStored),
			FindingsMerged:       int64Ptr(s.FindingsMerged),
			FailureCode:          stringPtr(s.FailureCode),
			Error:                stringPtr(s.Error),
			HeadSha:              stringPtr(s.HeadSHA),
			SourceSnapshotId:     stringPtr(s.SourceSnapshotID),
			ReplacementScanId:    stringPtr(s.ReplacementScanID),
			WorkflowRunId:        stringPtr(s.WorkflowRunID),
			DelegationId:         stringPtr(s.DelegationID),
			SessionId:            stringPtr(s.SessionID),
			Trigger:              stringPtr(string(s.Trigger)),
			DetailPrunedAt:       stringPtr(s.DetailPrunedAt),
			LongRunningAt:        longRunningAt,
			CreatedAt:            stringPtr(createdAt),
			StartedAt:            startedAt,
			CompletedAt:          completedAt,
			RowUntrusted:         s.Error != "",
		})
	}
	return rows, nil
}

func (p *Provider) readScanFindings(ctx context.Context, scope RootScope, req recordrelations.Request) ([]recordrelations.ScanFindingsRow, error) {
	if p.Coordinator == nil || scope.CanonicalPath == "" {
		return nil, nil
	}
	wantScanID := reqString(req, "scan_id")
	var targetScans []api.CodeScan
	if wantScanID != "" {
		rec, err := p.loadScopedScanByID(ctx, scope, wantScanID)
		if err != nil {
			return nil, err
		}
		if rec == nil || rec.Status != api.CodeScanStatusComplete {
			return nil, nil
		}
		targetScans = []api.CodeScan{*rec}
	} else {
		scans, err := p.listRootScans(ctx, scope)
		if err != nil {
			return nil, err
		}
		for _, s := range scans {
			if s.Status != api.CodeScanStatusComplete {
				continue
			}
			full, err := p.Coordinator.Get(ctx, s.ID)
			if err != nil {
				return nil, err
			}
			if full != nil {
				targetScans = append(targetScans, *full)
			}
		}
	}
	var rows []recordrelations.ScanFindingsRow
	for _, s := range targetScans {
		scanRev := s.SourceSnapshotID
		if scanRev == "" {
			scanRev = s.HeadSHA
		}
		for _, f := range s.Findings {
			sev := normalizeSeverity(f.Level)
			state := "open"
			kind := string(scanfindings.FindingKind(f))
			var code, advisoryID string
			if f.Properties != nil && f.Properties.Lycaon != nil {
				if f.Properties.Lycaon.HintCode != "" {
					code = f.Properties.Lycaon.HintCode
				}
				if f.Properties.Lycaon.Advisory != nil {
					advisoryID = f.Properties.Lycaon.Advisory.OSVID
				}
				if f.Properties.Lycaon.Disposition != "" {
					state = string(f.Properties.Lycaon.Disposition)
				}
			}
			var path string
			var line, startCol, endLine, endCol int
			if len(f.Locations) > 0 {
				loc := f.Locations[0]
				path = loc.URI
				line = loc.StartLine
				startCol = loc.StartColumn
				endLine = loc.EndLine
				endCol = loc.EndColumn
			}
			var artifactDigest string
			if p.ArtifactDigest != nil && path != "" {
				artifactDigest = p.ArtifactDigest(scope.RootID, path)
			}
			var introducedAt, introducedScanID string
			if f.History != nil {
				if !f.History.IntroducedAt.IsZero() {
					introducedAt = f.History.IntroducedAt.UTC().Format(time.RFC3339)
				}
				introducedScanID = f.History.IntroducedScanID
				if scanRev == "" && f.History.IntroducedSnapshotID != "" {
					scanRev = f.History.IntroducedSnapshotID
				}
			}
			scanner := s.ScannerID
			if scanner == "" {
				scanner = f.Tool.DriverID
			}
			rows = append(rows, recordrelations.ScanFindingsRow{
				Fingerprint:      f.Fingerprints.Primary,
				ScanId:           s.ID,
				Scanner:          scanner,
				Kind:             kind,
				RuleId:           f.RuleID,
				Code:             stringPtr(code),
				AdvisoryId:       stringPtr(advisoryID),
				Level:            string(f.Level),
				Severity:         sev,
				SeverityRank:     severityRank(sev),
				State:            state,
				RootId:           stringPtr(scope.RootID),
				Path:             stringPtr(path),
				Line:             int64Ptr(line),
				StartColumn:      int64Ptr(startCol),
				EndLine:          int64Ptr(endLine),
				EndColumn:        int64Ptr(endCol),
				ArtifactDigest:   stringPtr(artifactDigest),
				ScanRevision:     stringPtr(scanRev),
				Dataflow:         marshalJSONPtr(f.Dataflow),
				Summary:          f.Message,
				IntroducedAt:     stringPtr(introducedAt),
				IntroducedScanId: stringPtr(introducedScanID),
				RowUntrusted:     true,
			})
		}
	}
	return rows, nil
}

func (p *Provider) readScanGroups(ctx context.Context, scope RootScope, req recordrelations.Request) ([]recordrelations.ScanGroupsRow, error) {
	if p.Coordinator == nil || scope.CanonicalPath == "" {
		return nil, nil
	}
	wantScanID := reqString(req, "scan_id")
	var scans []api.CodeScan
	if wantScanID != "" {
		rec, err := p.loadScopedScanByID(ctx, scope, wantScanID)
		if err != nil {
			return nil, err
		}
		if rec == nil || rec.Status != api.CodeScanStatusComplete {
			return nil, nil
		}
		scans = []api.CodeScan{*rec}
	} else {
		listed, err := p.listRootScans(ctx, scope)
		if err != nil {
			return nil, err
		}
		for _, s := range listed {
			if s.Status != api.CodeScanStatusComplete {
				continue
			}
			full, err := p.Coordinator.Get(ctx, s.ID)
			if err != nil {
				return nil, err
			}
			if full != nil {
				scans = append(scans, *full)
			}
		}
	}
	if len(scans) == 0 {
		return nil, nil
	}
	revision, err := scanfindings.InventoryRevision(scans)
	if err != nil {
		return nil, err
	}
	var rows []recordrelations.ScanGroupsRow
	for _, s := range scans {
		findings := scanfindings.InventoryFindings([]api.CodeScan{s})
		groups := scanfindings.GroupFindings(findings, 10)
		for _, g := range groups {
			var advisoryID string
			if g.Advisory != nil {
				advisoryID = g.Advisory.OSVID
			}
			rows = append(rows, recordrelations.ScanGroupsRow{
				GroupId:           g.ID,
				ScanId:            s.ID,
				RuleId:            g.RuleID,
				Kind:              stringPtr(string(g.Kind)),
				Scanner:           stringPtr(g.Scanner),
				Level:             stringPtr(string(g.Level)),
				Message:           stringPtr(g.Message),
				State:             "open",
				FindingCount:      int64(g.Count),
				LocationCount:     int64(g.LocationCount),
				AdvisoryId:        stringPtr(advisoryID),
				InventoryRevision: stringPtr(revision),
				RowUntrusted:      g.Message != "",
			})
		}
	}
	return rows, nil
}

func (p *Provider) readScanCoverage(ctx context.Context, scope RootScope, req recordrelations.Request) ([]recordrelations.ScanCoverageRow, error) {
	if p.Coordinator == nil || scope.CanonicalPath == "" {
		return nil, nil
	}
	wantScanID := reqString(req, "scan_id")
	var scans []api.CodeScan
	if wantScanID != "" {
		rec, err := p.loadScopedScanByID(ctx, scope, wantScanID)
		if err != nil {
			return nil, err
		}
		if rec == nil || rec.Status != api.CodeScanStatusComplete {
			return nil, nil
		}
		scans = []api.CodeScan{*rec}
	} else {
		listed, err := p.listRootScans(ctx, scope)
		if err != nil {
			return nil, err
		}
		for _, s := range listed {
			if s.Status != api.CodeScanStatusComplete {
				continue
			}
			full, err := p.Coordinator.Get(ctx, s.ID)
			if err != nil {
				return nil, err
			}
			if full != nil {
				scans = append(scans, *full)
			}
		}
	}
	type warningRow struct {
		scanID  string
		scanner string
		warning api.ScanWarning
	}
	var all []warningRow
	for _, s := range scans {
		src := s.Warnings
		if src == nil {
			src = scanbase.WarningsFromResult(s.Result)
		}
		for _, w := range src {
			all = append(all, warningRow{scanID: s.ID, scanner: s.ScannerID, warning: w})
		}
	}
	slices.SortFunc(all, func(a, b warningRow) int {
		return cmp.Or(
			strings.Compare(a.warning.File, b.warning.File),
			cmp.Compare(a.warning.StartLine, b.warning.StartLine),
			cmp.Compare(a.warning.StartColumn, b.warning.StartColumn),
			strings.Compare(string(a.warning.Kind), string(b.warning.Kind)),
			strings.Compare(a.warning.Construct, b.warning.Construct),
			strings.Compare(a.warning.RuleID, b.warning.RuleID),
			strings.Compare(a.scanID, b.scanID),
			strings.Compare(a.warning.Message, b.warning.Message),
		)
	})
	rows := make([]recordrelations.ScanCoverageRow, 0, len(all))
	for _, item := range all {
		w := item.warning
		rows = append(rows, recordrelations.ScanCoverageRow{
			ScanId:      item.scanID,
			Scanner:     item.scanner,
			Path:        stringPtr(w.File),
			Line:        int64Ptr(w.StartLine),
			StartColumn: int64Ptr(w.StartColumn),
			WarningKind: string(w.Kind),
			Construct:   stringPtr(w.Construct),
			RuleId:      stringPtr(w.RuleID),
			Detail:      stringPtr(w.Message),
			RowUntrusted: w.Message != "",
		})
	}
	return rows, nil
}
