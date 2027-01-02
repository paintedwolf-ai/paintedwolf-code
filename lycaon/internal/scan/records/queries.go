package records

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/pkg/api"
)

func (p *Provider) scopedScanLimit() int {
	if p.ScopedScanLimit > 0 {
		return p.ScopedScanLimit
	}
	return 500
}

func (p *Provider) loadScanByID(ctx context.Context, view PassReadSession, scanID string) (*api.CodeScan, error) {
	if view != nil {
		return view.ScanByID(ctx, scanID)
	}
	if p.Coordinator == nil {
		return nil, nil
	}
	return p.Coordinator.Get(ctx, scanID)
}

// matchAuthorizedPassForScan resolves the single deterministic authorized pass
// binding scanID inside the statement's pinned read view.
func (p *Provider) matchAuthorizedPassForScan(ctx context.Context, view PassReadSession, scope RootScope, scanID string) (string, bool, error) {
	if p.Passes == nil || scope.ProjectID == "" || scope.RootID == "" || scope.CanonicalPath == "" || strings.TrimSpace(scanID) == "" {
		return "", false, nil
	}
	if view != nil {
		return view.ResolveScanPass(ctx, scope.ProjectID, scope.RootID, scope.RootIncarnation, scope.CanonicalPath, scanID)
	}
	return p.Passes.ResolveScanPassForScope(ctx, scope.ProjectID, scope.RootID, scope.RootIncarnation, scope.CanonicalPath, scanID)
}

// listScopedScans lists authorized scans for scope inside the statement's
// pinned read view BEFORE applying the scan page limit so newer foreign-project
// scans sharing CanonicalPath can never displace authorized rows. The gaps name
// the scans that could not be read and those past the limit.
func (p *Provider) listScopedScans(ctx context.Context, view PassReadSession, scope RootScope, hydrateFindings bool) (scopedScans, error) {
	if p.Passes == nil || scope.ProjectID == "" || scope.RootID == "" || scope.CanonicalPath == "" {
		return scopedScans{}, nil
	}
	list := p.Passes.ListScopedScans
	if view != nil {
		list = view.ScopedScans
	}
	scans, truncated, err := list(ctx, scope.ProjectID, scope.RootID, scope.RootIncarnation, scope.CanonicalPath, p.scopedScanLimit(), hydrateFindings)
	unread, err := unreadScans(err)
	if err != nil {
		return scopedScans{}, err
	}
	found := scopedScans{scans: scans, damaged: unread}
	for _, gap := range unread {
		if !slices.ContainsFunc(scans, func(s api.CodeScan) bool { return s.ID == gap.Subject }) {
			found.gaps = append(found.gaps, gap)
		}
	}
	found.cut = truncated || len(found.gaps) > 0
	if truncated {
		found.gaps = append(found.gaps, recordrelations.Incomplete{Reason: recordrelations.ReasonBudget, Subject: scope.RootID, Count: 1})
	}
	return found, nil
}

// scopedScans is the listing of a folder's scans. cut says that it lacks some,
// and gaps which. damaged names every scan with a damaged part, listed or not.
type scopedScans struct {
	scans   []api.CodeScan
	cut     bool
	gaps    []recordrelations.Incomplete
	damaged []recordrelations.Incomplete
}

// incomplete is what an answer from the listed scans lacks.
func (s scopedScans) incomplete() []recordrelations.Incomplete {
	return appendNew(s.gaps, s.damaged)
}

// unreadScans turns damaged scans into gaps and returns every other failure.
func unreadScans(err error) ([]recordrelations.Incomplete, error) {
	var unread *scanbase.UnreadScansError
	if !errors.As(err, &unread) {
		return nil, err
	}
	gaps := make([]recordrelations.Incomplete, 0, len(unread.ScanIDs))
	for _, id := range unread.ScanIDs {
		gaps = append(gaps, recordrelations.Incomplete{Reason: recordrelations.ReasonUnreadable, Subject: id, Count: 1})
	}
	return gaps, nil
}

// passGaps says which of the named passes are damaged or never recorded for
// which project they ran. The latter are shown to everyone who works in the folder.
func (p *Provider) passGaps(ctx context.Context, view PassReadSession, scope RootScope, passIDs ...string) ([]recordrelations.Incomplete, error) {
	if p.Passes == nil {
		return nil, nil
	}
	read := p.Passes.PassGaps
	if view != nil {
		read = view.PassGaps
	}
	found, err := read(ctx, scope.ProjectID, scope.RootID, scope.RootIncarnation, scope.CanonicalPath)
	if err != nil {
		return nil, err
	}
	found = slices.DeleteFunc(found, func(pass scanbase.PassGap) bool { return !slices.Contains(passIDs, pass.PassID) })
	gaps := unrecordedPassRoots(scope.RootID, unrecordedPasses(found))
	for _, pass := range found {
		if pass.Damaged {
			gaps = append(gaps, unreadablePass(pass.PassID))
		}
	}
	return gaps, nil
}

func unrecordedPasses(found []scanbase.PassGap) int64 {
	var count int64
	for _, pass := range found {
		if !pass.Damaged {
			count++
		}
	}
	return count
}

func unrecordedPassRoots(subject string, count int64) []recordrelations.Incomplete {
	if count == 0 {
		return nil
	}
	return []recordrelations.Incomplete{{Reason: recordrelations.ReasonUnrecordedHistory, Subject: subject, Count: count}}
}

// appendNew adds the gaps that are not listed yet.
func appendNew(listed, gaps []recordrelations.Incomplete) []recordrelations.Incomplete {
	for _, gap := range gaps {
		if !slices.Contains(listed, gap) {
			listed = append(listed, gap)
		}
	}
	return listed
}

func (p *Provider) scanPassGaps(ctx context.Context, view PassReadSession, scope RootScope, scans []api.CodeScan) ([]recordrelations.Incomplete, error) {
	if len(scans) == 0 {
		return nil, nil
	}
	passIDs := make([]string, len(scans))
	for i, s := range scans {
		passIDs[i] = s.AssessmentID
	}
	return p.passGaps(ctx, view, scope, passIDs...)
}

func (p *Provider) loadScopedScanByID(ctx context.Context, view PassReadSession, scope RootScope, scanID string) (*api.CodeScan, error) {
	if p.Coordinator == nil || scope.CanonicalPath == "" || strings.TrimSpace(scanID) == "" {
		return nil, nil
	}
	matchedPassID, ok, err := p.matchAuthorizedPassForScan(ctx, view, scope, scanID)
	if err != nil || !ok {
		return nil, err
	}
	rec, err := p.loadScanByID(ctx, view, scanID)
	if db.IsDamaged(err) {
		return nil, &scanbase.UnreadScansError{ScanIDs: []string{scanID}, Err: err}
	}
	if err != nil || rec == nil || rec.CanonicalPath != scope.CanonicalPath {
		return nil, err
	}
	rec.AssessmentID = matchedPassID
	return rec, nil
}

func (p *Provider) readScanRuns(ctx context.Context, scope RootScope, req recordrelations.Request) ([]recordrelations.ScanRunsRow, []recordrelations.Incomplete, error) {
	visible, err := scope.inventory(ctx)
	if err != nil {
		return nil, nil, err
	}
	wantScanID := reqString(req, "scan_id")
	var scans []api.CodeScan
	var incomplete []recordrelations.Incomplete
	err = p.inView(ctx, func(view PassReadSession) error {
		if wantScanID != "" {
			rec, lErr := p.loadScopedScanByID(ctx, view, scope, wantScanID)
			if lErr != nil {
				return lErr
			}
			if rec != nil {
				scans = []api.CodeScan{*rec}
			}
		} else {
			needFindings := visible.Readable != nil && (req.Reads("findings_stored") || req.Reads("findings_merged"))
			listed, err := p.listScopedScans(ctx, view, scope, needFindings)
			if err != nil {
				return err
			}
			scans, incomplete = listed.scans, listed.incomplete()
		}
		unplaced, err := p.scanPassGaps(ctx, view, scope, scans)
		if err != nil {
			return err
		}
		incomplete = appendNew(incomplete, unplaced)
		return nil
	})
	unread, err := unreadScans(err)
	if err != nil {
		return nil, nil, err
	}
	incomplete = appendNew(incomplete, unread)
	rows := make([]recordrelations.ScanRunsRow, 0, len(scans))
	hidden := false
	var unchecked int64
	for _, s := range scans {
		if wantScanID != "" && s.ID != wantScanID {
			continue
		}
		counts := visible.Counts(s)
		targets, deleted := visible.PathsReadable(s.TargetPaths), visible.PathsReadable(s.DeletedPaths)
		hidden = hidden ||
			req.Reads("target_paths") && len(targets) < len(s.TargetPaths) ||
			req.Reads("deleted_paths") && len(deleted) < len(s.DeletedPaths) ||
			req.Reads("findings_stored") && counts.Withheld ||
			req.Reads("findings_merged") && counts.MergedWithheld
		if req.Reads("findings_stored") && !counts.Known && counts.Unchecked {
			unchecked++
		}
		var startedAt *string
		if s.StartedAt != nil && !s.StartedAt.IsZero() {
			v := s.StartedAt.UTC().Format(time.RFC3339)
			startedAt = &v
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
			State:                s.Status,
			CoverageState:        stringPtr(s.CoverageStatus),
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
			FindingsStored:       counts.Stored,
			FindingsMerged:       counts.Merged,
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
	if unchecked > 0 {
		incomplete = append(incomplete, recordrelations.Incomplete{Reason: recordrelations.ReasonNotRetained, Subject: scope.RootID, Count: unchecked})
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

// completeScans returns the root's complete scans, or only the one the read
// pinned. A scan the statement itself names must exist and be complete; one
// reached from another relation's row may be neither, and leaves a gap when it
// has no result. Without a scan the answer is about the whole folder.
func (p *Provider) completeScans(ctx context.Context, scope RootScope, req recordrelations.Request) ([]api.CodeScan, []recordrelations.Incomplete, error) {
	if p.Coordinator == nil || scope.CanonicalPath == "" {
		return nil, nil, nil
	}
	var scans []api.CodeScan
	var incomplete []recordrelations.Incomplete
	err := p.inView(ctx, func(view PassReadSession) error {
		if scanID := reqString(req, "scan_id"); scanID != "" {
			rec, err := p.loadScopedScanByID(ctx, view, scope, scanID)
			if err != nil {
				return err
			}
			stated := req.States("scan_id")
			switch {
			case rec == nil && stated:
				return &scanbase.DrilldownReject{Code: policycode.ScanNotFound, Data: map[string]any{"scan_id": scanID}}
			case rec == nil:
				return nil
			case rec.Status != api.CodeScanStatusComplete && stated:
				return &scanbase.DrilldownReject{Code: policycode.ScanNotComplete, Data: map[string]any{"scan_id": scanID, "status": string(rec.Status)}}
			}
			scans = []api.CodeScan{*rec}
			work, err := p.withReplacements(ctx, view, scope, scans)
			if err != nil {
				return err
			}
			incomplete = resultGaps(scope.RootID, work)
		} else {
			listed, err := p.listScopedScans(ctx, view, scope, true)
			if err != nil {
				return err
			}
			passes, err := p.loadScopedPasses(ctx, view, scope)
			if err != nil {
				return err
			}
			scans, incomplete = slices.Clone(listed.scans), listed.incomplete()
			gaps, err := p.folderGaps(ctx, view, scope, passes, scans, listed.cut)
			if err != nil {
				return err
			}
			incomplete = append(incomplete, gaps...)
		}
		scans = slices.DeleteFunc(slices.Clone(scans), func(s api.CodeScan) bool { return s.Status != api.CodeScanStatusComplete })
		unplaced, err := p.scanPassGaps(ctx, view, scope, scans)
		if err != nil {
			return err
		}
		incomplete = appendNew(incomplete, unplaced)
		return nil
	})
	unread, err := unreadScans(err)
	return scans, appendNew(incomplete, unread), err
}

func (p *Provider) readScanFindings(ctx context.Context, scope RootScope, req recordrelations.Request) ([]recordrelations.ScanFindingsRow, []recordrelations.Incomplete, error) {
	visible, err := scope.inventory(ctx)
	if err != nil {
		return nil, nil, err
	}
	targetScans, incomplete, err := p.visibleScans(ctx, scope, visible, req)
	if err != nil {
		return nil, nil, err
	}
	var rows []recordrelations.ScanFindingsRow
	fingerprint, _ := req.Equal["fingerprint"].(string)
	for _, s := range targetScans {
		scanRev := s.SourceSnapshotID
		if scanRev == "" {
			scanRev = s.HeadSHA
		}
		digests := map[string]string{}
		for _, f := range s.Findings {
			if fingerprint != "" && f.Fingerprints.Primary != fingerprint {
				continue
			}
			sev := normalizeSeverity(f.Level)
			state := "open"
			kind := scanfindings.FindingKind(f)
			var code, advisoryID string
			var pkg api.AdvisoryPackageRef
			if f.Properties != nil && f.Properties.Lycaon != nil {
				if f.Properties.Lycaon.HintCode != "" {
					code = f.Properties.Lycaon.HintCode
				}
				if a := scanfindings.Advisory(f); a != nil {
					advisoryID = a.OSVID
					if a.Package != nil {
						pkg = *a.Package
					}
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
				var digestErr error
				artifactDigest, digestErr = p.ScannedDigest(ctx, s.SourceSnapshotID, scope.CanonicalPath, path)
				if digestErr != nil {
					return nil, nil, digestErr
				}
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
				Ecosystem:        stringPtr(pkg.Ecosystem),
				PackageName:      stringPtr(pkg.Name),
				PackageVersion:   stringPtr(pkg.Version),
				Level:            string(f.Level),
				Severity:         sev,
				SeverityRank:     int64(api.FindingLevelRank(api.FindingLevel(sev))),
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
func (p *Provider) visibleScans(ctx context.Context, scope RootScope, visible scanfindings.InventoryScope, req recordrelations.Request) ([]api.CodeScan, []recordrelations.Incomplete, error) {
	scans, incomplete, err := p.completeScans(ctx, scope, req)
	if err != nil {
		return nil, nil, err
	}
	scans, withheld := visible.Scans(scans)
	return scans, append(incomplete, detailGaps(scope.RootID, withheld, scans)...), nil
}

// readScanGroups gives a group the workflow run's inventory revision only when
// its scan belongs to the session's settled run, whichever scans the read
// pinned, so a group's id and revision are what scan_accounting() takes.
func (p *Provider) readScanGroups(ctx context.Context, scope RootScope, sessionID string, req recordrelations.Request) ([]recordrelations.ScanGroupsRow, []recordrelations.Incomplete, error) {
	visible, err := scope.inventory(ctx)
	if err != nil {
		return nil, nil, err
	}
	scans, incomplete, err := p.visibleScans(ctx, scope, visible, req)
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
				Kind:              stringPtr(g.Kind),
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
	var open, dismissed scanfindings.FolderFindings
	for _, folder := range scanfindings.InventoryFindings([]api.CodeScan{scan}) {
		open.Folder, dismissed.Folder = folder.Folder, folder.Folder
		for _, f := range folder.Findings {
			if scanfindings.Open(f) {
				open.Findings = append(open.Findings, f)
			} else {
				dismissed.Findings = append(dismissed.Findings, f)
			}
		}
	}
	var out []stateGroup
	seen := map[string]bool{}
	for _, g := range scanfindings.GroupFindings([]scanfindings.FolderFindings{open}, 10) {
		seen[g.ID] = true
		out = append(out, stateGroup{FindingGroup: g, state: "open"})
	}
	states := scanfindings.GroupDispositionStates(dismissed)
	for _, g := range scanfindings.GroupFindings([]scanfindings.FolderFindings{dismissed}, 10) {
		if !seen[g.ID] {
			out = append(out, stateGroup{FindingGroup: g, state: states[g.ID]})
		}
	}
	return out
}

func (p *Provider) readScanCoverage(ctx context.Context, scope RootScope, req recordrelations.Request) ([]recordrelations.ScanCoverageRow, []recordrelations.Incomplete, error) {
	visible, err := scope.inventory(ctx)
	if err != nil {
		return nil, nil, err
	}
	scans, incomplete, err := p.completeScans(ctx, scope, req)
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
		for _, w := range s.Warnings {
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
