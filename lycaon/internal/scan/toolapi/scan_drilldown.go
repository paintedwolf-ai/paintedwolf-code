package toolapi

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/owedresults"
	"github.com/lycaon/lycaon/internal/policycode"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

const (
	toolScanList    = "scan_list"
	toolScanSummary = "scan_summary"
	toolScanQuery   = "scan_query"
)

func rejectSuppliedProjectDir(args map[string]any, sessionProjectDir string) error {
	sessionProjectDir = strings.TrimSpace(sessionProjectDir)
	if sessionProjectDir == "" {
		return fmt.Errorf("session has no project_dir")
	}
	sessionProjectDir = filepath.Clean(sessionProjectDir)
	supplied := strings.TrimSpace(drilldownStringArg(args, "project_dir"))
	if supplied == "" {
		return nil
	}
	if filepath.Clean(supplied) == sessionProjectDir {
		return nil
	}
	return &toolrejection.ToolReject{
		Code: policycode.ScanProjectDirHost,
		Data: map[string]any{"supplied": supplied},
	}
}

func (v ResultViews) runScanList(ctx context.Context, args map[string]any, tctx tools.ToolContext, coord scanbase.ScanCoordinator) (string, error) {
	projectDir := strings.TrimSpace(tctx.ActiveRootPath())
	if err := rejectSuppliedProjectDir(args, projectDir); err != nil {
		return "", err
	}
	scope, err := v.resolveCallerScope(ctx, tctx)
	if err != nil {
		return "", err
	}
	visible := visibleScans{Scope: scope, Coordinator: coord, Passes: v.FullPasses}
	scans, truncated, err := visible.page(ctx, []string{projectDir}, drilldownIntArg(args, "limit", 20), false)
	if err != nil {
		return "", err
	}
	resp := NewListScansResponse(ctx, scans)
	resp.Truncated = truncated
	out, err := marshalDrilldownJSON(resp)
	if err != nil {
		return "", err
	}
	for _, scan := range scans {
		showScanEnd(tctx.Effects.Out, scan.ID, scan.Status)
	}
	return out, nil
}

func (v ResultViews) runScanSummary(ctx context.Context, args map[string]any, tctx tools.ToolContext, coord scanbase.ScanCoordinator, rejectFmt *guidance.StaticRejectFormatter) (string, error) {
	if err := rejectSuppliedProjectDir(args, tctx.ActiveRootPath()); err != nil {
		return "", err
	}
	scope, err := v.resolveCallerScope(ctx, tctx)
	if err != nil {
		return "", err
	}
	scanIDs := drilldownStringSliceArg(args, "scan_ids")
	if !scope.Enforced {
		tctx.SetDisplaySubject(scanDisplaySubject(ctx, tctx, coord, scanIDs))
	}
	passID := strings.TrimSpace(drilldownStringArg(args, "pass_id"))
	view, err := scanbase.ParseScanView(drilldownStringArg(args, "view"))
	if err != nil {
		return "", err
	}
	switch {
	case passID != "" && len(scanIDs) > 0:
		return "", fmt.Errorf("give scan_ids or pass_id, not both")
	case passID != "":
		if !scope.Enforced {
			v.captureFullPassSubject(ctx, tctx, passID)
		}
		return v.SummarizeFullPass(ctx, passID, view, rejectFmt, scope)
	case len(scanIDs) == 0:
		return "", fmt.Errorf("scan_ids or pass_id is required")
	}
	if len(scanIDs) > 1 {
		out, err := v.scanPackReceipt(ctx, scanIDs, ReceiptOptions{full: view == "full", scope: scope})
		return out, scanbase.MapDrilldownReject(err, rejectFmt)
	}
	scanID := scanIDs[0]
	read := coord.Summary
	if view == "full" || scope.Enforced {
		read = coord.Get
	}
	rec, err := read(ctx, scanID)
	if err != nil {
		return "", err
	}
	var counts scanfindings.ScanCounts
	if scope.Enforced {
		folder, allowed, err := scope.AuthorizeScan(ctx, v.FullPasses, rec)
		if err != nil {
			return "", err
		}
		if !allowed {
			return "", scanbase.FormatDrilldownReject(&scanbase.DrilldownReject{
				Code: policycode.ScanNotFound,
				Data: map[string]any{"scan_id": scanID},
			}, rejectFmt)
		}
		narrowed, scopedCounts, _ := scope.NarrowScan(*rec, folder)
		rec = &narrowed
		counts = scopedCounts
		tctx.SetDisplaySubject(scanDisplaySubject(ctx, tctx, coord, scanIDs))
	}
	if rec == nil {
		return "", scanbase.FormatDrilldownReject(&scanbase.DrilldownReject{
			Code: policycode.ScanNotFound,
			Data: map[string]any{"scan_id": scanID},
		}, rejectFmt)
	}
	if !scope.Enforced {
		counts = (scanfindings.InventoryScope{}).Counts(*rec)
		if counts.Unchecked || (rec.Status == api.CodeScanStatusComplete && !counts.Known) {
			copied := *rec
			copied.DetailsUnavailable = true
			rec = &copied
		}
	}
	if counts.Known {
		stateFindings(tctx, *rec)
	}
	if trimmed := scanbase.ApplyScanView(rec, view); trimmed != nil {
		rec = trimmed
	}
	if v.FullPasses != nil {
		worker, err := v.FullPasses.WorkerSource(ctx, rec.ID)
		if err != nil {
			return "", err
		}
		if worker != nil {
			rec.CanonicalPath = ""
		}
	}
	out, err := marshalDrilldownJSON(rec)
	if err != nil {
		return "", err
	}
	if scanbase.StatusTerminal(rec.Status) {
		tctx.Effects.Out.AddLastingEnd(owedresults.KindScan.End(rec.ID))
	}
	return out, nil
}

// stateFindings puts a completed scan's findings by severity on the call's
// action card. Critical findings count as high.
func stateFindings(tctx tools.ToolContext, scan api.CodeScan) {
	if scan.Status != api.CodeScanStatusComplete {
		return
	}
	levels := scan.FindingsByLevel
	count := scan.FindingsCount
	if scan.FindingsStored != nil {
		count = *scan.FindingsStored
	}
	tctx.Effects.Out.StateCardFact(api.ActionFact{
		Kind: api.ActionFactFound, Count: count, Noun: "findings",
		High:   levels[string(api.FindingLevelCritical)] + levels[string(api.FindingLevelHigh)],
		Medium: levels[string(api.FindingLevelMedium)],
		Low:    levels[string(api.FindingLevelLow)],
	})
}

// SummarizeFullPass reads a full pass by id, including members that have not started.
func (v ResultViews) SummarizeFullPass(ctx context.Context, passID, view string, rejectFmt *guidance.StaticRejectFormatter, scopes ...CallerScope) (string, error) {
	if v.FullPasses == nil {
		return "", fmt.Errorf("scan coordinator not configured")
	}
	snap, err := v.FullPasses.FullPassForReceipt(ctx, passID)
	if err != nil {
		return "", err
	}
	if snap == nil {
		return "", scanbase.FormatDrilldownReject(&scanbase.DrilldownReject{
			Code: policycode.ScanPassNotFound,
			Data: map[string]any{"pass_id": passID},
		}, rejectFmt)
	}
	var scope CallerScope
	if len(scopes) > 0 {
		scope = scopes[0]
	}
	out, err := v.FullPassReceipt(ctx, snap.Pass, ReceiptOptions{full: view == "full", scope: scope, scanPaths: snap.ScanPaths})
	return out, scanbase.MapDrilldownReject(err, rejectFmt)
}

func (v ResultViews) runScanQuery(ctx context.Context, args map[string]any, tctx tools.ToolContext, coord scanbase.ScanCoordinator, rejectFmt *guidance.StaticRejectFormatter) (string, error) {
	if err := rejectSuppliedProjectDir(args, tctx.ActiveRootPath()); err != nil {
		return "", err
	}
	scope, err := v.resolveCallerScope(ctx, tctx)
	if err != nil {
		return "", err
	}
	scanIDs := drilldownStringSliceArg(args, "scan_ids")
	if !scope.Enforced {
		tctx.SetDisplaySubject(scanDisplaySubject(ctx, tctx, coord, scanIDs))
	}
	if len(scanIDs) == 0 {
		return "", fmt.Errorf("scan_ids is required")
	}
	if _, present := args["selector"]; present {
		return "", &toolrejection.ToolReject{Code: policycode.ToolArgsInvalid, Data: map[string]any{"tool": "scan_query", "field": "selector", "reason": "requires_accounting_view"}}
	}
	if _, present := args["inventory_revision"]; present && drilldownStringArg(args, "view") != "groups" {
		return "", &toolrejection.ToolReject{Code: policycode.ToolArgsInvalid, Data: map[string]any{"tool": "scan_query", "field": "inventory_revision", "reason": "requires_inventory_view"}}
	}
	if drilldownStringArg(args, "view") == "coverage" {
		out, err := queryCoverage(ctx, coord, v.FullPasses, scope, scanIDs, args)
		return out, scanbase.MapDrilldownReject(err, rejectFmt)
	}
	for _, field := range []string{"warning_kind", "construct"} {
		if _, present := args[field]; present {
			return "", fmt.Errorf("field %q requires view coverage", field)
		}
	}
	scanID := scanIDs[0]
	req := scanbase.QueryRequest{
		ScanID: scanID,
		Cursor: drilldownStringArg(args, "cursor"),
		Offset: drilldownIntArg(args, "offset", 0),
		Limit:  drilldownIntArg(args, "limit", 0),
		Dedupe: drilldownBoolArg(args, "dedupe"),
	}
	req.SetStringFilters(func(name string) string { return drilldownStringArg(args, name) })
	for name, target := range map[string]**time.Time{"introduced_since": &req.IntroducedSince, "fixed_since": &req.FixedSince} {
		raw := strings.TrimSpace(drilldownStringArg(args, name))
		if raw == "" {
			continue
		}
		at, err := time.Parse(time.RFC3339, raw)
		if err != nil {
			return "", fmt.Errorf("%s must be an RFC 3339 time", name)
		}
		*target = &at
	}
	if view := drilldownStringArg(args, "view"); view == "groups" {
		out, err := v.queryFindingGroups(ctx, coord, scope, scanIDs, req, drilldownStringArg(args, "inventory_revision"))
		return out, scanbase.MapDrilldownReject(err, rejectFmt)
	} else if view != "" && view != "findings" {
		return "", fmt.Errorf("view must be findings, groups, or coverage")
	}
	if len(scanIDs) > 1 {
		packResp, err := v.queryScanPack(ctx, scope, scanIDs, req)
		if err != nil {
			return "", scanbase.MapDrilldownReject(err, rejectFmt)
		}
		return marshalDrilldownJSON(packResp)
	}
	if scope.Enforced {
		rec, err := coord.Summary(ctx, scanID)
		if err != nil {
			return "", err
		}
		folder, allowed, err := scope.AuthorizeScan(ctx, v.FullPasses, rec)
		if err != nil {
			return "", err
		}
		if !allowed {
			return "", scanbase.FormatDrilldownReject(&scanbase.DrilldownReject{
				Code: policycode.ScanNotFound,
				Data: map[string]any{"scan_id": scanID},
			}, rejectFmt)
		}
		tctx.SetDisplaySubject(scanDisplaySubject(ctx, tctx, coord, scanIDs))
		inv := folder.Inventory
		req.Scope = &inv
	}
	resp, err := coord.Query(ctx, req)
	if err != nil {
		return "", scanbase.MapDrilldownReject(err, rejectFmt)
	}
	// Only this view names its scan in a value of its own.
	tctx.Effects.Out.AddLastingEnd(owedresults.KindScan.End(scanID))
	return marshalDrilldownJSON(resp)
}

// ScanGroupsQueryResult is the typed result of scan_query's groups view.
type ScanGroupsQueryResult struct {
	PageContract       tooloutput.PageContract     `json:"page_contract"`
	InventoryRevision  string                      `json:"inventory_revision"`
	ScanIDs            []string                    `json:"scan_ids"`
	Groups             []scanfindings.FindingGroup `json:"groups"`
	FixedFindings      []ScanPackFinding           `json:"fixed_findings,omitempty"`
	TotalMatch         int                         `json:"total_match"`
	Offset             int                         `json:"offset"`
	NextOffset         *int                        `json:"next_offset,omitempty"`
	Truncated          bool                        `json:"truncated"`
	DetailsUnavailable bool                        `json:"details_unavailable,omitempty"`
}

// folderRootIDs names the folders of records. The caller's own folders carry
// their root ID (falling back to PolicyRoot for private worker scans); a pass
// names the rest.
func (v ResultViews) folderRootIDs(ctx context.Context, scope CallerScope, records []*api.CodeScan, folders []AuthorizedFolder) (scanbase.FolderRootIDs, error) {
	ids, err := scanbase.ScanFolderRootIDs(ctx, v.FullPasses, records)
	if err != nil {
		return nil, err
	}
	for i, rec := range records {
		if rec == nil {
			continue
		}
		path := strings.TrimSpace(rec.CanonicalPath)
		if i < len(folders) {
			if id := strings.TrimSpace(folders[i].RootID); id != "" {
				ids[path] = id
				continue
			}
		}
		if !scope.Enforced {
			continue
		}
		var worker *scanbase.WorkerSource
		if v.FullPasses != nil {
			worker, err = v.FullPasses.WorkerSource(ctx, rec.ID)
			if err != nil {
				return nil, err
			}
		}
		if folder, ok := scope.FolderForPath(scanbase.PolicyRoot(rec.CanonicalPath, worker)); ok {
			if id := strings.TrimSpace(folder.RootID); id != "" {
				ids[path] = id
			}
		}
	}
	return ids, nil
}

func (v ResultViews) fixedFindingsForScans(ctx context.Context, scope CallerScope, records []*api.CodeScan, folders []AuthorizedFolder, rootIDs scanbase.FolderRootIDs, req scanbase.QueryRequest) ([]ScanPackFinding, error) {
	if req.FixedSince == nil || v.Reads == nil {
		return nil, nil
	}
	var order []string
	byFolder := make(map[string][]api.SecurityFinding)
	for i, rec := range records {
		if rec == nil {
			continue
		}
		fixed, err := v.Reads.FixedFindingsSince(ctx, rec.CanonicalPath, rec.ScannerID, *req.FixedSince)
		if err != nil {
			return nil, err
		}
		var folder AuthorizedFolder
		if i < len(folders) {
			folder = folders[i]
		}
		if scope.Enforced {
			fixed = scope.NarrowFixedFindings(fixed, folder)
		}
		if len(fixed) == 0 {
			continue
		}
		canon := strings.TrimSpace(rec.CanonicalPath)
		if _, seen := byFolder[canon]; !seen {
			order = append(order, canon)
		}
		byFolder[canon] = append(byFolder[canon], fixed...)
	}
	var out []ScanPackFinding
	for _, canon := range order {
		merged := scanbase.FilterFindings(scanfindings.MergeByAdvisory(byFolder[canon]), req)
		rid := rootIDs.For(canon)
		for _, f := range merged {
			out = append(out, ScanPackFinding{SecurityFinding: f, RootID: rid})
		}
	}
	return out, nil
}

// filterGroupFindingsByIntroducedSince keeps the findings of groups that first
// appeared in this folder since the cutoff.
func filterGroupFindingsByIntroducedSince(folder scanfindings.FolderFindings, since *time.Time) []api.SecurityFinding {
	raw := folder.Findings
	if since == nil || len(raw) == 0 {
		return raw
	}
	cutoff := since.UTC()
	earliestByGroup := make(map[string]time.Time)
	for _, merged := range scanfindings.MergeByAdvisory(raw) {
		if merged.History == nil || merged.History.IntroducedAt.IsZero() {
			continue
		}
		id := scanfindings.FindingGroupID(folder.Folder, merged)
		if prev, ok := earliestByGroup[id]; !ok || merged.History.IntroducedAt.Before(prev) {
			earliestByGroup[id] = merged.History.IntroducedAt
		}
	}
	kept := make([]api.SecurityFinding, 0, len(raw))
	for _, f := range raw {
		introducedAt, ok := earliestByGroup[scanfindings.FindingGroupID(folder.Folder, f)]
		if !ok && f.History != nil {
			introducedAt = f.History.IntroducedAt
			ok = !introducedAt.IsZero()
		}
		if ok && !introducedAt.Before(cutoff) {
			kept = append(kept, f)
		}
	}
	return kept
}

func (v ResultViews) queryFindingGroups(ctx context.Context, coord scanbase.ScanCoordinator, scope CallerScope, ids []string, req scanbase.QueryRequest, expected string) (string, error) {
	var scans []api.CodeScan
	var records []*api.CodeScan
	var folders []AuthorizedFolder
	anyDetailsUnavailable := false
	for _, id := range ids {
		rec, err := coord.Get(ctx, id)
		if err != nil {
			return "", err
		}
		var folder AuthorizedFolder
		var counts scanfindings.ScanCounts
		if scope.Enforced {
			var allowed bool
			folder, allowed, err = scope.AuthorizeScan(ctx, v.FullPasses, rec)
			if err != nil {
				return "", err
			}
			if !allowed {
				return "", &scanbase.DrilldownReject{Code: policycode.ScanNotFound, Data: map[string]any{"scan_id": id}}
			}
			narrowed, scopedCounts, _ := scope.NarrowScan(*rec, folder)
			rec = &narrowed
			counts = scopedCounts
		} else if rec != nil {
			counts = (scanfindings.InventoryScope{}).Counts(*rec)
		}
		if rec == nil {
			return "", &scanbase.DrilldownReject{Code: policycode.ScanNotFound, Data: map[string]any{"scan_id": id}}
		}
		if !scanbase.QueryableStatus(rec.Status) {
			return "", &scanbase.DrilldownReject{Code: policycode.ScanNotComplete, Data: map[string]any{"scan_id": id, "status": string(rec.Status)}}
		}
		anyDetailsUnavailable = anyDetailsUnavailable || counts.Unchecked
		scans = append(scans, *rec)
		records = append(records, rec)
		folders = append(folders, folder)
	}
	rootIDs, err := v.folderRootIDs(ctx, scope, records, folders)
	if err != nil {
		return "", err
	}
	fixedAll, err := v.fixedFindingsForScans(ctx, scope, records, folders, rootIDs, req)
	if err != nil {
		return "", err
	}
	findings := scanfindings.InventoryFindings(scans)
	for i, folder := range findings {
		findings[i].Findings = scanbase.FilterFindings(filterGroupFindingsByIntroducedSince(folder, req.IntroducedSince), req)
	}
	revision, err := scanfindings.InventoryRevision(scans)
	if err != nil {
		return "", err
	}
	if expected != "" && expected != revision {
		return "", &toolrejection.ToolReject{Code: policycode.ScanInventoryStale, Data: map[string]any{"inventory_revision": revision}}
	}
	groups := scanfindings.GroupFindings(findings, 10)
	offset := min(max(req.Offset, 0), len(groups))
	limit := req.Limit
	if limit <= 0 {
		limit = scancfg.DefaultAgentBudget().MaxQueryResults
	}
	limit = min(limit, 100)
	end := min(offset+limit, len(groups))
	for i := range groups[offset:end] {
		g := &groups[offset+i]
		g.RootID = rootIDs.For(g.Folder)
	}
	var next *int
	if end < len(groups) {
		next = &end
	}
	return marshalDrilldownJSON(ScanGroupsQueryResult{
		PageContract:       tooloutput.PageContract{Collection: "groups", Revision: revision},
		InventoryRevision:  revision,
		ScanIDs:            ids,
		Groups:             groups[offset:end],
		FixedFindings:      fixedAll,
		TotalMatch:         len(groups),
		Offset:             offset,
		NextOffset:         next,
		Truncated:          next != nil,
		DetailsUnavailable: anyDetailsUnavailable,
	})
}

// ScanPackQueryResponse mirrors api.ScanQueryResponse with root_id on each finding.
type ScanPackQueryResponse struct {
	ScanID             string             `json:"scan_id"`
	Findings           []ScanPackFinding  `json:"findings,omitempty"`
	Guidance           []ScanPackGuidance `json:"guidance"`
	TotalMatch         int                `json:"total_match"`
	Truncated          bool               `json:"truncated,omitempty"`
	NextCursor         string             `json:"next_cursor,omitempty"`
	DetailsUnavailable bool               `json:"details_unavailable,omitempty"`
	FixedFindings      []ScanPackFinding  `json:"fixed_findings,omitempty"`
}

func (v ResultViews) queryScanPack(ctx context.Context, scope CallerScope, scanIDs []string, req scanbase.QueryRequest) (*ScanPackQueryResponse, error) {
	records, err := loadScanPackRecords(ctx, v.Reads, scanIDs)
	if err != nil {
		return nil, err
	}
	authorizedFolders := make([]AuthorizedFolder, len(records))
	anyDetailsUnavailable := false
	for i, rec := range records {
		var counts scanfindings.ScanCounts
		if scope.Enforced {
			folder, allowed, err := scope.AuthorizeScan(ctx, v.FullPasses, rec)
			if err != nil {
				return nil, err
			}
			if !allowed {
				return nil, &scanbase.DrilldownReject{Code: policycode.ScanNotFound, Data: map[string]any{"scan_id": rec.ID}}
			}
			narrowed, scopedCounts, _ := scope.NarrowScan(*rec, folder)
			records[i] = &narrowed
			authorizedFolders[i] = folder
			counts = scopedCounts
		} else if rec != nil {
			counts = (scanfindings.InventoryScope{}).Counts(*rec)
		}
		anyDetailsUnavailable = anyDetailsUnavailable || counts.Unchecked
	}
	rootIDs, err := v.folderRootIDs(ctx, scope, records, authorizedFolders)
	if err != nil {
		return nil, err
	}
	folders, err := aggregateScanPackByRoot(ctx, v.Reads, records, rootIDs)
	if err != nil {
		return nil, err
	}
	packID := scanPackIdentity(scanIDs)
	req.ScanID = packID

	var allTagged []ScanPackFinding
	for _, folder := range folders {
		filtered := scanbase.FilterIntroducedSince(folder.Findings, req.IntroducedSince)
		for _, f := range scanbase.FilterAndDedupeFindings(filtered, req) {
			allTagged = append(allTagged, ScanPackFinding{SecurityFinding: f, RootID: folder.RootID})
		}
	}
	start, end, truncated, nextCursor, err := scanbase.ResolveQueryPage(req, len(allTagged))
	if err != nil {
		return nil, err
	}
	fixedAll, err := v.fixedFindingsForScans(ctx, scope, records, authorizedFolders, rootIDs, req)
	if err != nil {
		return nil, err
	}
	if len(allTagged) == 0 {
		return &ScanPackQueryResponse{
			ScanID:             packID,
			Guidance:           []ScanPackGuidance{},
			TotalMatch:         0,
			DetailsUnavailable: anyDetailsUnavailable,
			FixedFindings:      fixedAll,
		}, nil
	}
	page := allTagged[start:end]
	return &ScanPackQueryResponse{
		ScanID:             packID,
		Findings:           page,
		Guidance:           guidanceForTaggedFindings(folders, page),
		TotalMatch:         len(allTagged),
		Truncated:          truncated,
		NextCursor:         nextCursor,
		DetailsUnavailable: anyDetailsUnavailable,
		FixedFindings:      fixedAll,
	}, nil
}

func marshalDrilldownJSON(v any) (string, error) {
	raw, err := literaljson.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func drilldownStringArg(args map[string]any, key string) string {
	if args == nil {
		return ""
	}
	v, ok := args[key]
	if !ok {
		return ""
	}
	s, _ := v.(string)
	return s
}

func drilldownStringSliceArg(args map[string]any, key string) []string {
	if args == nil {
		return nil
	}
	switch values := args[key].(type) {
	case []string:
		return normalizeScanIDs(values)
	case []any:
		out := make([]string, 0, len(values))
		for _, value := range values {
			if text, ok := value.(string); ok {
				out = append(out, text)
			}
		}
		return normalizeScanIDs(out)
	default:
		return nil
	}
}

func drilldownIntArg(args map[string]any, key string, def int) int {
	if args == nil {
		return def
	}
	v, ok := args[key]
	if !ok {
		return def
	}
	switch n := v.(type) {
	case int:
		return n
	case int64:
		return int(n)
	case float64:
		return int(n)
	default:
		return def
	}
}

func drilldownBoolArg(args map[string]any, key string) bool {
	if args == nil {
		return false
	}
	v, ok := args[key]
	if !ok {
		return false
	}
	b, _ := v.(bool)
	return b
}
