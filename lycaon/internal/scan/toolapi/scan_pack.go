package toolapi

import (
	"context"
	"crypto/sha256"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/policycode"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/workcount"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// Unstarted full-pass members have no scan; PassPhase explains their state.
type ScanPackPerScan struct {
	ScanID                string                   `json:"scan_id,omitempty"`
	RootID                string                   `json:"root_id,omitempty"`
	ScannerID             string                   `json:"scanner_id,omitempty"`
	PassPhase             api.FullPassMemberPhase  `json:"pass_phase,omitempty"`
	Categories            []api.ScanCategory       `json:"categories,omitempty"`
	Status                api.CodeScanStatus       `json:"status"`
	FindingsCount         int                      `json:"findings_count,omitempty"`
	FindingsByLevel       map[string]int           `json:"findings_by_level,omitempty"`
	ScanScope             string                   `json:"scan_scope,omitempty"`
	SupportedQueryFilters []string                 `json:"supported_query_filters,omitempty"`
	Warnings              []api.ScanWarning        `json:"warnings,omitempty"`
	WarningSummary        []api.ScanWarningSummary `json:"warning_summary,omitempty"`
	CoverageStatus        api.ScanCoverageStatus   `json:"coverage_status,omitempty"`
	// Progress is how far a chunked pass has come; Delta is what a
	// path-scoped scan introduced and fixed against its base.
	Progress           *api.ScanProgress         `json:"progress,omitempty"`
	Delta              *api.ScanDelta            `json:"delta,omitempty"`
	DetailsUnavailable bool                      `json:"details_unavailable,omitempty"`
	Error              string                    `json:"error,omitempty"`
	Guidance           []api.ScanGuidanceSummary `json:"guidance_preview,omitempty"`
}

type ScanPackUncoveredRoot struct {
	RootID            string             `json:"root_id"`
	MissingCategories []api.ScanCategory `json:"missing_categories"`
}

type ScanPackToolResult struct {
	PassID             string                  `json:"pass_id,omitempty"`
	ScanIDs            []string                `json:"scan_ids"`
	PerScan            []ScanPackPerScan       `json:"per_scan"`
	Status             api.CodeScanStatus      `json:"status"`
	CoverageStatus     api.ScanCoverageStatus  `json:"coverage_status,omitempty"`
	UncoveredRoots     []ScanPackUncoveredRoot `json:"uncovered_roots,omitempty"`
	FindingsCount      int                     `json:"findings_count,omitempty"`
	Error              string                  `json:"error,omitempty"`
	GuidancePreview    []ScanPackGuidance      `json:"guidance_preview,omitempty"`
	FindingsStored     int                     `json:"findings_stored,omitempty"`
	Findings           []ScanPackFinding       `json:"findings,omitempty"`
	Withheld           bool                    `json:"withheld,omitempty"`
	DetailsUnavailable bool                    `json:"details_unavailable,omitempty"`
	Message            string                  `json:"message,omitempty"`
	WaitTimedOut       bool                    `json:"wait_timed_out,omitempty"`
}

type ReceiptOptions struct {
	full         bool
	waitTimedOut bool
	scope        CallerScope
	scanPaths    map[string][]string
}

// ResultViews reads scan and full pass results for tool responses.
type ResultViews struct {
	Reads        *scanbase.ReadStore
	FullPasses   *scanbase.FullPassStore
	ResolveScope func(ctx context.Context, tctx tools.ToolContext) (CallerScope, error)
	// call is the tool call the views answer; nil outside one.
	call *tools.ToolInvocationOut
}

// answering returns the views for one tool call.
func (v ResultViews) answering(tctx tools.ToolContext) ResultViews {
	v.call = tctx.Effects.Out
	return v
}

// showScanEnd records that a call's result states how the scan ended.
func showScanEnd(call *tools.ToolInvocationOut, scanID string, status api.CodeScanStatus) {
	if scanbase.StatusTerminal(status) {
		call.AddShownEnd(owedresults.KindScan.End(scanID))
	}
}

func (v ResultViews) scanPackReceipt(ctx context.Context, scanIDs []string, options ReceiptOptions) (string, error) {
	out, err := v.scanPackResult(ctx, scanIDs, options)
	if err != nil {
		return "", err
	}
	return v.encodeScanPackResult(out)
}

// Include unstarted members; aggregate results only after every member finishes.
func (v ResultViews) FullPassReceipt(ctx context.Context, pass scanbase.FullPass, options ReceiptOptions) (string, error) {
	scopedPass, omitted, folderByPath := options.scope.ScopeFullPass(pass)
	if options.scope.Enforced && len(scopedPass.Members) == 0 && len(scopedPass.RequiredRoots) == 0 {
		return "", &scanbase.DrilldownReject{
			Code: policycode.ScanPassNotFound,
			Data: map[string]any{"pass_id": pass.ID},
		}
	}
	rootIDs := passRootIDMap(scopedPass.RequiredRoots)
	out := ScanPackToolResult{
		PassID:  scopedPass.ID,
		ScanIDs: make([]string, 0, len(scopedPass.Members)),
		PerScan: make([]ScanPackPerScan, 0, len(scopedPass.Members)),
	}
	var (
		missing               []string
		records               []*api.CodeScan
		anyFailed             bool
		anyWithheld           = omitted
		anyDetailsUnavailable bool
		errMsg                string
		totalFindings         int
	)
	for _, member := range scopedPass.Members {
		canon := member.CanonicalPath
		if canon == "" {
			canon = scopedPass.CanonicalPath
		}
		rootID := rootIDForPath(rootIDs, canon)
		switch member.Phase {
		case api.FullPassMemberWaitingForScanner, api.FullPassMemberWaitingForPass:
			out.PerScan = append(out.PerScan, ScanPackPerScan{
				RootID: rootID, ScannerID: member.ScannerID, Status: api.CodeScanStatusPending, PassPhase: member.Phase,
			})
		case api.FullPassMemberNotStarted:
			missing = append(missing, member.ScannerID)
			out.PerScan = append(out.PerScan, ScanPackPerScan{
				RootID: rootID, ScannerID: member.ScannerID, Status: api.CodeScanStatusCanceled, PassPhase: member.Phase,
			})
		case api.FullPassMemberStarted:
			if member.Scan == nil {
				out.PerScan = append(out.PerScan, ScanPackPerScan{
					RootID: rootID, ScannerID: member.ScannerID, Status: api.CodeScanStatusPending,
				})
				continue
			}
			rec := member.Scan
			if options.scanPaths == nil {
				hydrated, err := v.hydrateTerminalScanFindings(ctx, []*api.CodeScan{rec})
				if err != nil {
					return "", err
				}
				rec = hydrated[0]
			}
			var counts scanfindings.ScanCounts
			if options.scope.Enforced {
				var withheld bool
				scopedRec, scopedCounts, withheld := options.scope.NarrowScan(*rec, folderByPath[normalizeScopePath(canon)])
				rec = &scopedRec
				counts = scopedCounts
				anyWithheld = anyWithheld || withheld
			}
			unavailable := scanDetailsUnavailable(rec, counts)
			anyDetailsUnavailable = anyDetailsUnavailable || unavailable
			out.ScanIDs = append(out.ScanIDs, rec.ID)
			records = append(records, rec)
			row, failed, recErr, err := perScanRowFromScan(rec, rootID, options.full, unavailable)
			if err != nil {
				return "", err
			}
			totalFindings += rec.FindingsCount
			if failed {
				anyFailed = true
				if recErr != "" {
					errMsg = recErr
				}
			}
			out.PerScan = append(out.PerScan, row)
		}
	}
	out.FindingsCount = totalFindings
	out.Withheld = anyWithheld
	out.DetailsUnavailable = anyDetailsUnavailable
	if !scopedPass.Finished() {
		out.Status = api.CodeScanStatusPending
		if options.waitTimedOut {
			out.WaitTimedOut = true
			out.Message = "scan wait timed out; the full pass continues in the background. Wait with a scan_done condition, then call scan_summary with this pass_id. Do not re-run scan_pack for the same scope."
		} else {
			out.Message = "full pass requested; its scanners start together once each has finished earlier work. Wait with a scan_done condition, then call scan_summary with this pass_id for its scan_ids and cross-engine aggregate. Do not re-run scan_pack for the same scope."
		}
		return v.encodeScanPackResult(out)
	}
	out.UncoveredRoots = uncoveredPassRoots(scopedPass.RequiredRoots)
	scopedCoverage := scopedPass.Coverage()
	if options.scope.Enforced {
		scopedCoverage = coverageOfScopedScans(records, scopedPass.RequiredRoots, anyWithheld)
	}
	switch {
	case len(missing) > 0:
		out.Status = api.CodeScanStatusFailed
		out.Error = fmt.Sprintf("scanner(s) %s did not start", strings.Join(missing, ", "))
		if len(out.UncoveredRoots) > 0 {
			out.Message = fmt.Sprintf("one or more scanners did not start, so this pass covers less than was requested (%s); read per_scan and uncovered_roots", formatUncoveredRoots(out.UncoveredRoots))
		} else {
			out.Message = "one or more scanners did not start, so this pass covers less than was requested; read per_scan"
		}
	case anyFailed:
		out.Status = api.CodeScanStatusFailed
		out.CoverageStatus = scopedCoverage
		out.Error = errMsg
		if len(out.UncoveredRoots) > 0 {
			out.Message = fmt.Sprintf("one or more scanners failed (%s); read per_scan error fields and uncovered_roots", formatUncoveredRoots(out.UncoveredRoots))
		} else {
			out.Message = "one or more scanners failed; read per_scan error fields or GET /v1/projects/{id}/scans/{scan_id}?view=full"
		}
	default:
		out.Status = api.CodeScanStatusComplete
		out.CoverageStatus = scopedCoverage
		storeForPaths := v.Reads
		if options.scanPaths != nil {
			storeForPaths = nil
		}
		if err := populateScanPackAggregate(ctx, storeForPaths, records, rootIDs, options, &out); err != nil {
			return "", err
		}
		out.Message = finishedPackCompleteMessage(out, out.CoverageStatus != api.ScanCoverageComplete, len(out.ScanIDs))
	}
	return v.encodeScanPackResult(out)
}

func scanDetailsUnavailable(rec *api.CodeScan, counts scanfindings.ScanCounts) bool {
	if counts.Unchecked {
		return true
	}
	if rec == nil {
		return false
	}
	if rec.DetailPrunedAt != "" && (rec.FindingsCount > 0 || (rec.FindingsStored != nil && *rec.FindingsStored > 0)) {
		return true
	}
	return len(rec.Findings) == 0 && rec.FindingsStored != nil && *rec.FindingsStored > 0
}

func populateScanPackAggregate(
	ctx context.Context,
	storeForPaths *scanbase.ReadStore,
	records []*api.CodeScan,
	rootIDs map[string]string,
	options ReceiptOptions,
	out *ScanPackToolResult,
) error {
	if len(records) == 0 {
		return nil
	}
	folders, err := aggregateScanPackByRoot(ctx, storeForPaths, records, rootIDs, options.scanPaths)
	if err != nil {
		return err
	}
	merged := flattenFolderFindings(folders)
	if !out.DetailsUnavailable {
		out.FindingsStored = len(merged)
	}
	if options.full {
		out.Findings = merged
		out.GuidancePreview = previewGuidanceByRoot(folders, 0)
	} else {
		out.GuidancePreview = previewGuidanceByRoot(folders, 12)
	}
	return nil
}

func finishedPackCompleteMessage(out ScanPackToolResult, incompleteCoverage bool, engineCount int) string {
	if out.Withheld || out.DetailsUnavailable {
		return ""
	}
	if incompleteCoverage {
		if len(out.UncoveredRoots) > 0 {
			return fmt.Sprintf("scan finished with incomplete coverage (%s): %s; review per_scan and uncovered_roots", out.CoverageStatus, formatUncoveredRoots(out.UncoveredRoots))
		}
		return "scan finished with incomplete coverage; review per_scan coverage_status and warning_summary, and use scan_summary with view=full for diagnostic locations"
	}
	if out.FindingsCount == 0 {
		return "scan complete with zero findings"
	}
	return fmt.Sprintf("scan complete with %d raw finding(s) and %d package-aware merged finding(s) across %d engine(s); pass scan_ids to scan_query", out.FindingsCount, out.FindingsStored, engineCount)
}

func (v ResultViews) hydrateTerminalScanFindings(ctx context.Context, records []*api.CodeScan) ([]*api.CodeScan, error) {
	if v.Reads == nil {
		return records, nil
	}
	out := make([]*api.CodeScan, len(records))
	for i, rec := range records {
		if rec == nil || rec.FindingSetID == "" || len(rec.Findings) > 0 {
			out[i] = rec
			continue
		}
		full, err := v.Reads.Get(ctx, rec.ID)
		if err != nil {
			return nil, err
		}
		if full == nil {
			out[i] = rec
			continue
		}
		copied := *rec
		copied.Findings = full.Findings
		copied.FindingsStored = full.FindingsStored
		copied.FindingsByLevel = full.FindingsByLevel
		copied.Guidance = full.Guidance
		out[i] = &copied
	}
	return out, nil
}

func uncoveredPassRoots(roots []scanbase.RequiredRoot) []ScanPackUncoveredRoot {
	var out []ScanPackUncoveredRoot
	for _, root := range roots {
		if len(root.MissingCategories) == 0 {
			continue
		}
		cats := append([]api.ScanCategory(nil), root.MissingCategories...)
		sort.Slice(cats, func(i, j int) bool { return cats[i] < cats[j] })
		out = append(out, ScanPackUncoveredRoot{RootID: rootNameForRequiredRoot(root), MissingCategories: cats})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].RootID < out[j].RootID })
	return out
}

func formatUncoveredRoots(roots []ScanPackUncoveredRoot) string {
	parts := make([]string, 0, len(roots))
	for _, root := range roots {
		cats := make([]string, 0, len(root.MissingCategories))
		for _, c := range root.MissingCategories {
			cats = append(cats, string(c))
		}
		parts = append(parts, fmt.Sprintf("root %s had no scanner for %s", root.RootID, strings.Join(cats, ", ")))
	}
	return strings.Join(parts, "; ")
}

// waitForFullPass blocks until the pass finishes or ctx ends and returns its latest state.
func (v ResultViews) waitForFullPass(ctx context.Context, passID string) (scanbase.FullPass, error) {
	if v.FullPasses == nil {
		return scanbase.FullPass{}, fmt.Errorf("scan coordinator not configured")
	}
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	tick := workcount.StartPoll(ctx, "scan/toolapi.ResultViews.waitForFullPass", 250*time.Millisecond)
	defer tick.Stop()
	for {
		pass, err := v.FullPasses.FullPass(ctx, passID)
		if err != nil {
			return scanbase.FullPass{}, err
		}
		if pass == nil {
			return scanbase.FullPass{}, fmt.Errorf("full pass %s not found", passID)
		}
		if pass.Finished() {
			return *pass, nil
		}
		select {
		case <-ctx.Done():
			return *pass, ctx.Err()
		case <-ticker.C:
			tick.Wake()
		}
	}
}

func perScanRowFromScan(rec *api.CodeScan, rootID string, full, detailsUnavailable bool) (ScanPackPerScan, bool, string, error) {
	row := ScanPackPerScan{
		ScanID:                rec.ID,
		RootID:                rootID,
		ScannerID:             rec.ScannerID,
		Categories:            rec.Categories,
		Status:                rec.Status,
		FindingsCount:         rec.FindingsCount,
		FindingsByLevel:       rec.FindingsByLevel,
		ScanScope:             rec.ScanScope,
		SupportedQueryFilters: rec.SupportedQueryFilters,
		CoverageStatus:        rec.CoverageStatus,
		DetailsUnavailable:    detailsUnavailable,
		Error:                 rec.Error,
	}
	warnings := rec.Warnings
	if warnings == nil {
		warnings = scanbase.WarningsFromResult(rec.Result)
	}
	row.WarningSummary = scanbase.SummarizeWarnings(warnings)
	if warnings == nil {
		row.WarningSummary = rec.WarningSummary
	}
	if full {
		row.Warnings = warnings
	}
	switch rec.Status {
	case api.CodeScanStatusFailed, api.CodeScanStatusTimedOut,
		api.CodeScanStatusCanceled, api.CodeScanStatusSuperseded:
		return row, true, rec.Error, nil
	case api.CodeScanStatusComplete, api.CodeScanStatusPending, api.CodeScanStatusRunning:
		return row, false, "", nil
	default:
		return ScanPackPerScan{}, false, "", fmt.Errorf("scan_pack: unknown code scan status %q for %s", rec.Status, rec.ID)
	}
}

func (v ResultViews) scanPackResult(ctx context.Context, scanIDs []string, options ReceiptOptions) (ScanPackToolResult, error) {
	if v.Reads == nil {
		return ScanPackToolResult{}, fmt.Errorf("scan coordinator not configured")
	}
	scanIDs = normalizeScanIDs(scanIDs)
	if len(scanIDs) == 0 {
		return ScanPackToolResult{}, fmt.Errorf("no scan ids")
	}
	loaded := make([]*api.CodeScan, len(scanIDs))
	loadedUnavailable := make([]bool, len(scanIDs))
	var records []*api.CodeScan
	anyWithheld := false
	anyDetailsUnavailable := false
	for i, id := range scanIDs {
		rec, err := v.Reads.Get(ctx, id)
		if err != nil {
			return ScanPackToolResult{}, err
		}
		var counts scanfindings.ScanCounts
		if options.scope.Enforced {
			folder, allowed, err := options.scope.AuthorizeScan(ctx, v.FullPasses, rec)
			if err != nil {
				return ScanPackToolResult{}, err
			}
			if !allowed {
				return ScanPackToolResult{}, &scanbase.DrilldownReject{Code: policycode.ScanNotFound, Data: map[string]any{"scan_id": id}}
			}
			scoped, scopedCounts, withheld := options.scope.NarrowScan(*rec, folder)
			rec = &scoped
			counts = scopedCounts
			anyWithheld = anyWithheld || withheld
		}
		unavailable := scanDetailsUnavailable(rec, counts)
		loadedUnavailable[i] = unavailable
		anyDetailsUnavailable = anyDetailsUnavailable || unavailable
		loaded[i] = rec
		if rec != nil {
			records = append(records, rec)
		}
	}
	rootIDs, err := resolvePackRootIDs(ctx, v.FullPasses, records)
	if err != nil {
		return ScanPackToolResult{}, err
	}
	var (
		totalFindings int
		anyFailed     bool
		anyRunning    bool
		errMsg        string
		perScan       []ScanPackPerScan
	)
	for i, id := range scanIDs {
		rec := loaded[i]
		if rec == nil {
			anyRunning = true
			perScan = append(perScan, ScanPackPerScan{ScanID: id, Status: api.CodeScanStatusPending})
			continue
		}
		row, failed, recErr, err := perScanRowFromScan(rec, rootIDForPath(rootIDs, rec.CanonicalPath), options.full, loadedUnavailable[i])
		if err != nil {
			return ScanPackToolResult{}, err
		}
		totalFindings += rec.FindingsCount
		if failed {
			anyFailed = true
			if recErr != "" {
				errMsg = recErr
			}
		}
		if rec.Status.IsActive() {
			anyRunning = true
		}
		perScan = append(perScan, row)
	}
	out := ScanPackToolResult{
		ScanIDs:            scanIDs,
		PerScan:            perScan,
		FindingsCount:      totalFindings,
		Withheld:           anyWithheld,
		DetailsUnavailable: anyDetailsUnavailable,
		Error:              errMsg,
	}
	if !anyRunning && !anyFailed && len(records) == len(scanIDs) {
		if err := populateScanPackAggregate(ctx, v.Reads, records, rootIDs, options, &out); err != nil {
			return ScanPackToolResult{}, err
		}
	}
	switch {
	case anyRunning:
		out.Status = api.CodeScanStatusPending
		if options.waitTimedOut {
			out.WaitTimedOut = true
			out.Message = "scan wait timed out; scans continue in the background. Wait with a scan_done condition, then pass this exact scan_ids array to scan_summary or scan_query. Do not re-run scan_pack for the same scope."
		} else {
			out.Message = "scan enqueued; wait with a scan_done condition parks until it finishes, then pass this exact scan_ids array to scan_summary or scan_query for a cross-engine aggregate. Do not re-run scan_pack for the same scope."
		}
	case anyFailed:
		out.Status = api.CodeScanStatusFailed
		out.Message = "one or more scanners failed; read per_scan error fields or GET /v1/projects/{id}/scans/{scan_id}?view=full"
	default:
		out.Status = api.CodeScanStatusComplete
		out.Message = finishedPackCompleteMessage(out, packHasIncompleteCoverage(perScan), len(scanIDs))
	}
	return out, nil
}

func packHasIncompleteCoverage(rows []ScanPackPerScan) bool {
	for _, row := range rows {
		if len(row.WarningSummary) > 0 || (row.CoverageStatus != "" && row.CoverageStatus != api.ScanCoverageComplete) {
			return true
		}
	}
	return false
}

type scanPackWaitResult struct {
	index  int
	record *api.CodeScan
	err    error
}

func (v ResultViews) waitForScanPack(ctx context.Context, scanIDs []string) ([]string, error) {
	if v.Reads == nil {
		return nil, fmt.Errorf("scan coordinator not configured")
	}
	ids := normalizeScanIDs(scanIDs)
	if len(ids) == 0 {
		return nil, fmt.Errorf("no scan ids")
	}
	waitCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan scanPackWaitResult, len(ids))
	for index, id := range ids {
		go func() {
			record, err := scanbase.WaitForScanID(waitCtx, v.Reads, id, 250*time.Millisecond)
			results <- scanPackWaitResult{index: index, record: record, err: err}
		}()
	}
	var firstErr error
	for range ids {
		result := <-results
		if result.record != nil && strings.TrimSpace(result.record.ID) != "" {
			ids[result.index] = strings.TrimSpace(result.record.ID)
		}
		if result.err != nil && firstErr == nil {
			firstErr = result.err
			cancel()
		}
	}
	return normalizeScanIDs(ids), firstErr
}

func loadScanPackRecords(ctx context.Context, store *scanbase.ReadStore, scanIDs []string) ([]*api.CodeScan, error) {
	if store == nil {
		return nil, fmt.Errorf("scan store not configured")
	}
	scanIDs = normalizeScanIDs(scanIDs)
	if len(scanIDs) == 0 {
		return nil, fmt.Errorf("scan_ids required")
	}
	records := make([]*api.CodeScan, 0, len(scanIDs))
	for _, id := range scanIDs {
		record, err := store.Get(ctx, id)
		if err != nil {
			return nil, err
		}
		if record == nil {
			return nil, &scanbase.DrilldownReject{Code: policycode.ScanNotFound, Data: map[string]any{"scan_id": id}}
		}
		if record.Status != api.CodeScanStatusComplete {
			return nil, &scanbase.DrilldownReject{
				Code: policycode.ScanNotComplete,
				Data: map[string]any{"scan_id": id, "status": string(record.Status)},
			}
		}
		records = append(records, record)
	}
	return records, nil
}

func normalizeScanIDs(scanIDs []string) []string {
	seen := make(map[string]struct{}, len(scanIDs))
	out := make([]string, 0, len(scanIDs))
	for _, raw := range scanIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

func scanPackIdentity(scanIDs []string) string {
	hash := sha256.Sum256([]byte(strings.Join(normalizeScanIDs(scanIDs), "\x00")))
	return fmt.Sprintf("pack:%x", hash[:8])
}

func (v ResultViews) encodeScanPackResult(out ScanPackToolResult) (string, error) {
	raw, err := literaljson.Marshal(out)
	if err != nil {
		return "", err
	}
	for _, row := range out.PerScan {
		showScanEnd(v.call, row.ScanID, row.Status)
	}
	return string(raw), nil
}
