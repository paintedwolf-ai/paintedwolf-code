package records

import (
	"cmp"
	"context"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/pkg/api"
)

// statementPasses returns the authorized passes and pass-ID index for scope,
// sharing bounded work only within an explicit SQL statement lifetime.
func (p *Provider) statementPasses(ctx context.Context, scope RootScope, cache *statementScopeCache) ([]scanbase.PassRecord, map[string]bool, error) {
	if p.Passes == nil || scope.ProjectID == "" || scope.RootID == "" || scope.CanonicalPath == "" {
		return nil, nil, nil
	}
	stmt := recordrelations.StatementScopeFrom(ctx)
	if cache != nil && stmt != nil {
		cache.mu.Lock()
		if cache.stmt == stmt && cache.passesLoaded {
			passes, allowed := cache.passes, cache.allowedPasses
			cache.mu.Unlock()
			return passes, allowed, nil
		}
		cache.mu.Unlock()
	}
	passes, err := p.loadRootPasses(ctx, scope)
	if err != nil {
		return nil, nil, err
	}
	allowed := make(map[string]bool, len(passes))
	for _, pass := range passes {
		allowed[pass.PassID] = true
	}
	if cache != nil && stmt != nil {
		cache.mu.Lock()
		if cache.stmt != stmt {
			cache.stmt = stmt
			cache.scanPass = make(map[string]resolvedScanPass)
		}
		cache.passes = passes
		cache.allowedPasses = allowed
		cache.passesLoaded = true
		cache.mu.Unlock()
	}
	return passes, allowed, nil
}

// matchAuthorizedPassForScan queries the durable owner directly for the single
// deterministic authorized pass binding scanID without listing all passes or
// hydrating findings. Results are shared only within an explicit SQL statement
// lifetime.
func (p *Provider) matchAuthorizedPassForScan(ctx context.Context, scope RootScope, cache *statementScopeCache, scanID string) (string, bool, error) {
	if p.Passes == nil || scope.ProjectID == "" || scope.RootID == "" || scope.CanonicalPath == "" || strings.TrimSpace(scanID) == "" {
		return "", false, nil
	}
	stmt := recordrelations.StatementScopeFrom(ctx)
	if cache != nil && stmt != nil {
		cache.mu.Lock()
		if cache.stmt == stmt {
			if hit, ok := cache.scanPass[scanID]; ok {
				cache.mu.Unlock()
				return hit.passID, hit.ok, nil
			}
		}
		cache.mu.Unlock()
	}
	passID, ok, err := p.Passes.ResolveScanPassForScope(ctx, scope.ProjectID, scope.RootID, scope.RootIncarnation, scope.CanonicalPath, scanID)
	if err != nil {
		return "", false, err
	}
	if cache != nil && stmt != nil {
		cache.mu.Lock()
		if cache.stmt != stmt {
			cache.stmt = stmt
			cache.passes = nil
			cache.allowedPasses = nil
			cache.passesLoaded = false
			cache.scanPass = make(map[string]resolvedScanPass)
		}
		if cache.scanPass == nil {
			cache.scanPass = make(map[string]resolvedScanPass)
		}
		cache.scanPass[scanID] = resolvedScanPass{passID: passID, ok: ok}
		cache.mu.Unlock()
	}
	return passID, ok, nil
}

// listRootScans scopes to authorized passes at the durable owner BEFORE
// applying the scan page limit so newer foreign-project scans sharing
// CanonicalPath can never displace authorized rows. When legitimate authorized
// scans exceed the limit, it reports the listing as cut by the budget.
func (p *Provider) listRootScans(ctx context.Context, scope RootScope, hydrateFindings bool) ([]api.CodeScan, []recordrelations.Incomplete, error) {
	if p.Passes == nil || scope.ProjectID == "" || scope.RootID == "" || scope.CanonicalPath == "" {
		return nil, nil, nil
	}
	limit := p.ScopedScanLimit
	if limit <= 0 {
		limit = 500
	}
	scans, truncated, err := p.Passes.ListScopedScans(ctx, scope.ProjectID, scope.RootID, scope.RootIncarnation, scope.CanonicalPath, limit, hydrateFindings)
	if err != nil {
		return nil, nil, err
	}
	if truncated {
		return scans, []recordrelations.Incomplete{{Reason: recordrelations.ReasonBudget, Subject: scope.RootID, Count: 1}}, nil
	}
	return scans, nil, nil
}

// unrecordedRoots reports how many of the named passes were recorded without
// their roots: they are shown to everyone who works in the folder, and for
// which project they were made is not known.
func (p *Provider) unrecordedRoots(ctx context.Context, scope RootScope, passIDs ...string) ([]recordrelations.Incomplete, error) {
	unrooted, err := p.Passes.PassIDsWithoutRoots(ctx, scope.CanonicalPath)
	if err != nil || len(unrooted) == 0 {
		return nil, err
	}
	var count int64
	for _, id := range unrooted {
		if slices.Contains(passIDs, id) {
			count++
		}
	}
	return unrecordedPassRoots(scope.RootID, count), nil
}

func unrecordedPassRoots(subject string, count int64) []recordrelations.Incomplete {
	if count == 0 {
		return nil
	}
	return []recordrelations.Incomplete{{Reason: recordrelations.ReasonUnrecordedHistory, Subject: subject, Count: count}}
}

func (p *Provider) unrecordedScanRoots(ctx context.Context, scope RootScope, scans []api.CodeScan) ([]recordrelations.Incomplete, error) {
	if len(scans) == 0 {
		return nil, nil
	}
	passIDs := make([]string, len(scans))
	for i, s := range scans {
		passIDs[i] = s.AssessmentID
	}
	return p.unrecordedRoots(ctx, scope, passIDs...)
}

func (p *Provider) loadScopedScanByID(ctx context.Context, scope RootScope, cache *statementScopeCache, scanID string) (*api.CodeScan, error) {
	if p.Coordinator == nil || scope.CanonicalPath == "" || strings.TrimSpace(scanID) == "" {
		return nil, nil
	}
	matchedPassID, ok, err := p.matchAuthorizedPassForScan(ctx, scope, cache, scanID)
	if err != nil || !ok {
		return nil, err
	}
	rec, err := p.Coordinator.Get(ctx, scanID)
	if err != nil || rec == nil || rec.CanonicalPath != scope.CanonicalPath {
		return nil, err
	}
	rec.AssessmentID = matchedPassID
	return rec, nil
}

func (p *Provider) readScanRuns(ctx context.Context, scope RootScope, cache *statementScopeCache, req recordrelations.Request) ([]recordrelations.ScanRunsRow, []recordrelations.Incomplete, error) {
	wantScanID := reqString(req, "scan_id")
	var scans []api.CodeScan
	var incomplete []recordrelations.Incomplete
	var err error
	if wantScanID != "" {
		rec, lErr := p.loadScopedScanByID(ctx, scope, cache, wantScanID)
		if lErr != nil {
			return nil, nil, lErr
		}
		if rec != nil {
			scans = []api.CodeScan{*rec}
		}
	} else {
		scans, incomplete, err = p.listRootScans(ctx, scope, false)
		if err != nil {
			return nil, nil, err
		}
	}
	unrecorded, err := p.unrecordedScanRoots(ctx, scope, scans)
	if err != nil {
		return nil, nil, err
	}
	incomplete = append(incomplete, unrecorded...)
	visible, err := scope.inventory(ctx)
	if err != nil {
		return nil, nil, err
	}
	rows := make([]recordrelations.ScanRunsRow, 0, len(scans))
	hidden := false
	for _, s := range scans {
		if wantScanID != "" && s.ID != wantScanID {
			continue
		}
		targets, deleted := visible.PathsReadable(s.TargetPaths), visible.PathsReadable(s.DeletedPaths)
		hidden = hidden || req.Reads("target_paths") && len(targets) < len(s.TargetPaths) || req.Reads("deleted_paths") && len(deleted) < len(s.DeletedPaths)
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
			TargetPaths:          marshalJSONPtr(targets),
			DeletedPaths:         marshalJSONPtr(deleted),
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
	return rows, append(incomplete, withheldGap(scope.RootID, hidden)...), nil
}

func running(s api.CodeScan) bool {
	return s.Status.IsActive()
}

func detailPruned(s api.CodeScan) bool { return s.DetailPrunedAt != "" }

// scanGap reports the scans for which lacks holds as one gap.
func scanGap(reason recordrelations.IncompleteReason, subject string, scans []api.CodeScan, lacks func(api.CodeScan) bool) []recordrelations.Incomplete {
	var count int64
	for _, s := range scans {
		if lacks(s) {
			count++
		}
	}
	if count == 0 {
		return nil
	}
	return []recordrelations.Incomplete{{Reason: reason, Subject: subject, Count: count}}
}

// withheldGap says that something was hidden from the reader, and not what.
func withheldGap(subject string, withheld bool) []recordrelations.Incomplete {
	if !withheld {
		return nil
	}
	return []recordrelations.Incomplete{{Reason: recordrelations.ReasonWithheld, Subject: subject, Count: 1}}
}

// notCompletedGap counts the scanners whose newest of these scans ended without
// a result. An older one says nothing about a scanner that completed since.
func notCompletedGap(subject string, scans []api.CodeScan) []recordrelations.Incomplete {
	newest := map[string]api.CodeScan{}
	for _, s := range scans {
		if last, ok := newest[s.ScannerID]; !ok || s.CreatedAt.After(last.CreatedAt) {
			newest[s.ScannerID] = s
		}
	}
	return scanGap(recordrelations.ReasonNotCompleted, subject, slices.Collect(maps.Values(newest)), func(s api.CodeScan) bool {
		return s.Status != api.CodeScanStatusComplete && !running(s)
	})
}

// scanGaps reports what findings of these scans an answer lacks: those of
// scans that still run or ended without a result, those no longer kept, and
// those the reader may not see.
func scanGaps(subject string, withheld bool, scans ...api.CodeScan) []recordrelations.Incomplete {
	return slices.Concat(
		scanGap(recordrelations.ReasonSettling, subject, scans, running),
		notCompletedGap(subject, scans),
		scanGap(recordrelations.ReasonNotRetained, subject, scans, countsUnchecked),
		withheldGap(subject, withheld),
	)
}

// completeScans returns the root's complete scans, or only the one the read
// pinned. A scan the statement itself names must exist and be complete; one
// reached from another relation's row may be neither, and leaves a gap when it
// has no result.
func (p *Provider) completeScans(ctx context.Context, scope RootScope, cache *statementScopeCache, req recordrelations.Request) ([]api.CodeScan, []recordrelations.Incomplete, error) {
	if p.Coordinator == nil || scope.CanonicalPath == "" {
		return nil, nil, nil
	}
	var scans []api.CodeScan
	var incomplete []recordrelations.Incomplete
	if scanID := reqString(req, "scan_id"); scanID != "" {
		rec, err := p.loadScopedScanByID(ctx, scope, cache, scanID)
		if err != nil {
			return nil, nil, err
		}
		stated := req.States("scan_id")
		switch {
		case rec == nil && stated:
			return nil, nil, &scanbase.DrilldownReject{Code: policycode.ScanNotFound, Data: map[string]any{"scan_id": scanID}}
		case rec == nil:
			return nil, nil, nil
		case rec.Status != api.CodeScanStatusComplete && stated:
			return nil, nil, &scanbase.DrilldownReject{Code: policycode.ScanNotComplete, Data: map[string]any{"scan_id": scanID, "status": string(rec.Status)}}
		}
		scans = []api.CodeScan{*rec}
	} else {
		var err error
		if scans, incomplete, err = p.listRootScans(ctx, scope, true); err != nil {
			return nil, nil, err
		}
	}
	incomplete = append(incomplete, scanGap(recordrelations.ReasonSettling, scope.RootID, scans, running)...)
	incomplete = append(incomplete, notCompletedGap(scope.RootID, scans)...)
	scans = slices.DeleteFunc(scans, func(s api.CodeScan) bool { return s.Status != api.CodeScanStatusComplete })
	unrecorded, err := p.unrecordedScanRoots(ctx, scope, scans)
	if err != nil {
		return nil, nil, err
	}
	return scans, append(incomplete, unrecorded...), nil
}

func (p *Provider) readScanFindings(ctx context.Context, scope RootScope, cache *statementScopeCache, req recordrelations.Request) ([]recordrelations.ScanFindingsRow, []recordrelations.Incomplete, error) {
	visible, err := scope.inventory(ctx)
	if err != nil {
		return nil, nil, err
	}
	targetScans, incomplete, err := p.visibleScans(ctx, scope, visible, cache, req)
	if err != nil {
		return nil, nil, err
	}
	var rows []recordrelations.ScanFindingsRow
	for _, s := range targetScans {
		scanRev := s.SourceSnapshotID
		if scanRev == "" {
			scanRev = s.HeadSHA
		}
		digests := map[string]string{}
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
			artifactDigest, known := digests[path]
			if !known && p.ScannedDigest != nil && path != "" && s.SourceSnapshotID != "" {
				artifactDigest = p.ScannedDigest(ctx, s.SourceSnapshotID, scope.CanonicalPath, path)
				digests[path] = artifactDigest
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
	return rows, incomplete, nil
}

// visibleScans narrows complete scans to the findings the reader may see.
func (p *Provider) visibleScans(ctx context.Context, scope RootScope, visible scanfindings.InventoryScope, cache *statementScopeCache, req recordrelations.Request) ([]api.CodeScan, []recordrelations.Incomplete, error) {
	scans, incomplete, err := p.completeScans(ctx, scope, cache, req)
	if err != nil {
		return nil, nil, err
	}
	for i, s := range scans {
		if !detailPruned(s) {
			continue
		}
		summary, err := p.Coordinator.Summary(ctx, s.ID)
		if err != nil {
			return nil, nil, err
		}
		if summary != nil {
			scans[i].FindingsCount = summary.FindingsCount
		}
	}
	scans, withheld := visible.Scans(scans)
	return scans, append(incomplete, scanGaps(scope.RootID, withheld, scans...)...), nil
}

// readScanGroups gives a group the workflow run's inventory revision only when
// its scan belongs to the session's settled run, whichever scans the read
// pinned, so a group's id and revision are what scan_accounting() takes.
func (p *Provider) readScanGroups(ctx context.Context, scope RootScope, cache *statementScopeCache, sessionID string, req recordrelations.Request) ([]recordrelations.ScanGroupsRow, []recordrelations.Incomplete, error) {
	visible, err := scope.inventory(ctx)
	if err != nil {
		return nil, nil, err
	}
	scans, incomplete, err := p.visibleScans(ctx, scope, visible, cache, req)
	if err != nil || len(scans) == 0 {
		return nil, incomplete, err
	}
	var run RunInventory
	if p.Accounting != nil && strings.TrimSpace(sessionID) != "" {
		if run, err = p.Accounting.RunInventory(ctx, sessionID, visible); err != nil {
			return nil, nil, err
		}
	}
	var rows []recordrelations.ScanGroupsRow
	for _, s := range scans {
		revision := ""
		if slices.Contains(run.ScanIDs, s.ID) {
			revision = run.Revision
		}
		for _, g := range groupsByState(s) {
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
				State:             g.state,
				FindingCount:      int64(g.Count),
				LocationCount:     int64(g.LocationCount),
				AdvisoryId:        stringPtr(advisoryID),
				InventoryRevision: stringPtr(revision),
				RowUntrusted:      g.Message != "",
			})
		}
	}
	return rows, incomplete, nil
}

type stateGroup struct {
	scanfindings.FindingGroup
	state string
}

// groupsByState groups a scan's findings and counts what scan_status counts: a
// group with open findings counts only those. A group nobody needs to look at
// anymore carries the disposition its findings were given.
func groupsByState(scan api.CodeScan) []stateGroup {
	var open, dismissed []api.SecurityFinding
	for _, f := range scanfindings.InventoryFindings([]api.CodeScan{scan}) {
		if scanfindings.Open(f) {
			open = append(open, f)
		} else {
			dismissed = append(dismissed, f)
		}
	}
	var out []stateGroup
	seen := map[string]bool{}
	for _, g := range scanfindings.GroupFindings(open, 10) {
		seen[g.ID] = true
		out = append(out, stateGroup{FindingGroup: g, state: "open"})
	}
	states := map[string]string{}
	for _, f := range dismissed {
		id := scanfindings.FindingGroupID(f)
		states[id] = max(states[id], string(f.Properties.Lycaon.Disposition))
	}
	for _, g := range scanfindings.GroupFindings(dismissed, 10) {
		if !seen[g.ID] {
			out = append(out, stateGroup{FindingGroup: g, state: states[g.ID]})
		}
	}
	return out
}

func (p *Provider) readScanCoverage(ctx context.Context, scope RootScope, cache *statementScopeCache, req recordrelations.Request) ([]recordrelations.ScanCoverageRow, []recordrelations.Incomplete, error) {
	visible, err := scope.inventory(ctx)
	if err != nil {
		return nil, nil, err
	}
	scans, incomplete, err := p.completeScans(ctx, scope, cache, req)
	if err != nil {
		return nil, nil, err
	}
	type warningRow struct {
		scanID  string
		scanner string
		warning api.ScanWarning
	}
	var all []warningRow
	hidden := false
	for _, s := range scans {
		src := s.Warnings
		if src == nil {
			src = scanbase.WarningsFromResult(s.Result)
		}
		for _, w := range src {
			if !visible.PathReadable(w.File) {
				hidden = true
				continue
			}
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
			ScanId:       item.scanID,
			Scanner:      item.scanner,
			Path:         stringPtr(w.File),
			Line:         int64Ptr(w.StartLine),
			StartColumn:  int64Ptr(w.StartColumn),
			WarningKind:  string(w.Kind),
			Construct:    stringPtr(w.Construct),
			RuleId:       stringPtr(w.RuleID),
			Detail:       stringPtr(w.Message),
			RowUntrusted: w.Message != "",
		})
	}
	incomplete = append(incomplete, scanGap(recordrelations.ReasonNotRetained, scope.RootID, scans, detailPruned)...)
	return rows, append(incomplete, withheldGap(scope.RootID, hidden)...), nil
}
