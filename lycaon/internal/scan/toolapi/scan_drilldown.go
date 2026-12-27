package toolapi

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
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

func runScanList(ctx context.Context, args map[string]any, tctx tools.ToolContext, coord scanbase.ScanCoordinator) (string, error) {
	projectDir := strings.TrimSpace(tctx.ActiveRootPath())
	if err := rejectSuppliedProjectDir(args, projectDir); err != nil {
		return "", err
	}
	limit := drilldownIntArg(args, "limit", 20)
	scans, err := coord.List(ctx, []string{projectDir}, limit)
	if err != nil {
		return "", err
	}
	return marshalDrilldownJSON(NewListScansResponse(ctx, scans))
}

func (v ResultViews) runScanSummary(ctx context.Context, args map[string]any, tctx tools.ToolContext, coord scanbase.ScanCoordinator, rejectFmt *guidance.StaticRejectFormatter) (string, error) {
	if err := rejectSuppliedProjectDir(args, tctx.ActiveRootPath()); err != nil {
		return "", err
	}
	scanIDs := drilldownStringSliceArg(args, "scan_ids")
	tctx.SetDisplaySubject(scanDisplaySubject(ctx, tctx, coord, scanIDs))
	passID := strings.TrimSpace(drilldownStringArg(args, "pass_id"))
	view, err := scanbase.ParseScanView(drilldownStringArg(args, "view"))
	if err != nil {
		return "", err
	}
	switch {
	case passID != "" && len(scanIDs) > 0:
		return "", fmt.Errorf("give scan_ids or pass_id, not both")
	case passID != "":
		v.captureFullPassSubject(ctx, tctx, passID)
		return v.SummarizeFullPass(ctx, passID, view, rejectFmt)
	case len(scanIDs) == 0:
		return "", fmt.Errorf("scan_ids or pass_id is required")
	}
	if len(scanIDs) > 1 {
		return v.scanPackReceipt(ctx, scanIDs, ReceiptOptions{full: view == "full"})
	}
	scanID := scanIDs[0]
	read := coord.Summary
	if view == "full" {
		read = coord.Get
	}
	rec, err := read(ctx, scanID)
	if err != nil {
		return "", err
	}
	if rec == nil {
		return "", scanbase.FormatDrilldownReject(&scanbase.DrilldownReject{
			Code: policycode.ScanNotFound,
			Data: map[string]any{"scan_id": scanID},
		}, rejectFmt)
	}
	stateFindings(tctx, *rec)
	if trimmed := scanbase.ApplyScanView(rec, view); trimmed != nil {
		rec = trimmed
	}
	return marshalDrilldownJSON(rec)
}

// stateFindings puts a completed scan's findings by severity on the call's
// action card. Critical findings count as high.
func stateFindings(tctx tools.ToolContext, scan api.CodeScan) {
	if scan.Status != api.CodeScanStatusComplete {
		return
	}
	levels := scan.FindingsByLevel
	tctx.Effects.Out.StateCardFact(api.ActionFact{
		Kind: api.ActionFactFound, Count: scan.FindingsCount, Noun: "findings",
		High:   levels[string(api.FindingLevelCritical)] + levels[string(api.FindingLevelHigh)],
		Medium: levels[string(api.FindingLevelMedium)],
		Low:    levels[string(api.FindingLevelLow)],
	})
}

// SummarizeFullPass reads a full pass by id, including members that have not started.
func (v ResultViews) SummarizeFullPass(ctx context.Context, passID, view string, rejectFmt *guidance.StaticRejectFormatter) (string, error) {
	if v.FullPasses == nil {
		return "", fmt.Errorf("scan coordinator not configured")
	}
	pass, err := v.FullPasses.FullPass(ctx, passID)
	if err != nil {
		return "", err
	}
	if pass == nil {
		return "", scanbase.FormatDrilldownReject(&scanbase.DrilldownReject{
			Code: policycode.ScanPassNotFound,
			Data: map[string]any{"pass_id": passID},
		}, rejectFmt)
	}
	return v.FullPassReceipt(ctx, *pass, ReceiptOptions{full: view == "full"})
}

func (v ResultViews) runScanQuery(ctx context.Context, args map[string]any, tctx tools.ToolContext, coord scanbase.ScanCoordinator, rejectFmt *guidance.StaticRejectFormatter) (string, error) {
	if err := rejectSuppliedProjectDir(args, tctx.ActiveRootPath()); err != nil {
		return "", err
	}
	scanIDs := drilldownStringSliceArg(args, "scan_ids")
	tctx.SetDisplaySubject(scanDisplaySubject(ctx, tctx, coord, scanIDs))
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
		out, err := queryCoverage(ctx, coord, scanIDs, args)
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
		out, err := queryFindingGroups(ctx, coord, scanIDs, req, drilldownStringArg(args, "inventory_revision"))
		return out, scanbase.MapDrilldownReject(err, rejectFmt)
	} else if view != "" && view != "findings" {
		return "", fmt.Errorf("view must be findings, groups, or coverage")
	}
	if len(scanIDs) > 1 {
		packResp, err := v.queryScanPack(ctx, scanIDs, req)
		if err != nil {
			return "", scanbase.MapDrilldownReject(err, rejectFmt)
		}
		return marshalDrilldownJSON(packResp)
	}
	resp, err := coord.Query(ctx, req)
	if err != nil {
		return "", scanbase.MapDrilldownReject(err, rejectFmt)
	}
	return marshalDrilldownJSON(resp)
}

// ScanGroupsQueryResult is the typed result of scan_query's groups view.
type ScanGroupsQueryResult struct {
	PageContract      tooloutput.PageContract     `json:"page_contract"`
	InventoryRevision string                      `json:"inventory_revision"`
	ScanIDs           []string                    `json:"scan_ids"`
	Groups            []scanfindings.FindingGroup `json:"groups"`
	TotalMatch        int                         `json:"total_match"`
	Offset            int                         `json:"offset"`
	NextOffset        *int                        `json:"next_offset,omitempty"`
	Truncated         bool                        `json:"truncated"`
}

func queryFindingGroups(ctx context.Context, coord scanbase.ScanCoordinator, ids []string, req scanbase.QueryRequest, expected string) (string, error) {
	var findings []api.SecurityFinding
	var scans []api.CodeScan
	for _, id := range ids {
		rec, err := coord.Get(ctx, id)
		if err != nil {
			return "", err
		}
		if rec == nil {
			return "", &scanbase.DrilldownReject{Code: policycode.ScanNotFound, Data: map[string]any{"scan_id": id}}
		}
		if rec.Status != api.CodeScanStatusComplete {
			return "", &scanbase.DrilldownReject{Code: policycode.ScanNotComplete, Data: map[string]any{"scan_id": id, "status": string(rec.Status)}}
		}
		scans = append(scans, *rec)
		findings = append(findings, scanbase.FilterFindings(scanfindings.InventoryFindings([]api.CodeScan{*rec}), req)...)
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
	var next *int
	if end < len(groups) {
		next = &end
	}
	return marshalDrilldownJSON(ScanGroupsQueryResult{
		PageContract:      tooloutput.PageContract{Collection: "groups", Revision: revision},
		InventoryRevision: revision,
		ScanIDs:           ids,
		Groups:            groups[offset:end],
		TotalMatch:        len(groups),
		Offset:            offset,
		NextOffset:        next,
		Truncated:         next != nil,
	})
}

// ScanPackQueryResponse mirrors api.ScanQueryResponse with root_id on each finding.
type ScanPackQueryResponse struct {
	ScanID        string                    `json:"scan_id"`
	Findings      []ScanPackFinding         `json:"findings,omitempty"`
	Guidance      []api.ScanGuidanceSummary `json:"guidance"`
	TotalMatch    int                       `json:"total_match"`
	Truncated     bool                      `json:"truncated,omitempty"`
	NextCursor    string                    `json:"next_cursor,omitempty"`
	FixedFindings []api.SecurityFinding     `json:"fixed_findings,omitempty"`
}

func (v ResultViews) queryScanPack(ctx context.Context, scanIDs []string, req scanbase.QueryRequest) (*ScanPackQueryResponse, error) {
	records, err := loadScanPackRecords(ctx, v.Reads, scanIDs)
	if err != nil {
		return nil, err
	}
	rootIDs := resolvePackRootIDs(ctx, v.FullPasses, records)
	folders, guidance, err := aggregateScanPackByRoot(ctx, v.Reads, records, rootIDs)
	if err != nil {
		return nil, err
	}
	packID := scanPackIdentity(scanIDs)
	req.ScanID = packID

	var (
		allTagged []ScanPackFinding
		allPlain  []api.SecurityFinding
	)
	for _, folder := range folders {
		folderReq := req
		folderReq.Cursor = ""
		folderReq.Offset = 0
		folderReq.Limit = len(folder.Findings) + 1
		if folderReq.Limit < 1 {
			folderReq.Limit = 1
		}
		folderResp, err := scanbase.QuerySecurityFindings(packID, folder.Findings, nil, folderReq)
		if err != nil {
			return nil, err
		}
		for _, f := range folderResp.Findings {
			allTagged = append(allTagged, ScanPackFinding{SecurityFinding: f, RootID: folder.RootID})
			allPlain = append(allPlain, f)
		}
	}
	pageReq := scanbase.QueryRequest{
		ScanID: packID,
		Cursor: req.Cursor,
		Offset: req.Offset,
		Limit:  req.Limit,
	}
	page, err := scanbase.QuerySecurityFindings(packID, allPlain, guidance, pageReq)
	if err != nil {
		return nil, err
	}
	start := max(req.Offset, 0)
	if req.Cursor != "" {
		// Reconstruct page offset from TotalMatch and remaining items when cursor was used.
		// QuerySecurityFindings paginates allPlain[offset:end] in order.
		start = findPageStart(allPlain, page.Findings)
	}
	end := min(start+len(page.Findings), len(allTagged))
	var pageFindings []ScanPackFinding
	if start < end {
		pageFindings = allTagged[start:end]
	}
	pageGuidance := page.Guidance
	if pageGuidance == nil {
		pageGuidance = []api.ScanGuidanceSummary{}
	}
	return &ScanPackQueryResponse{
		ScanID:        page.ScanID,
		Findings:      pageFindings,
		Guidance:      pageGuidance,
		TotalMatch:    page.TotalMatch,
		Truncated:     page.Truncated,
		NextCursor:    page.NextCursor,
		FixedFindings: page.FixedFindings,
	}, nil
}

func findPageStart(all, page []api.SecurityFinding) int {
	if len(page) == 0 || len(all) == 0 {
		return 0
	}
	target := page[0].Fingerprints.Primary
	for i := range all {
		if all[i].Fingerprints.Primary == target && all[i].RuleID == page[0].RuleID && all[i].Message == page[0].Message {
			return i
		}
	}
	return 0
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
