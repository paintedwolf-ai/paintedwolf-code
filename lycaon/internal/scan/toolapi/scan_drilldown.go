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
		out, err := v.queryFindingGroups(ctx, coord, scanIDs, req, drilldownStringArg(args, "inventory_revision"))
		return out, scanbase.MapDrilldownReject(err, rejectFmt)
	} else if view != "" && view != "findings" {
		return "", fmt.Errorf("view must be findings, groups, or coverage")
	}
	var resp *api.ScanQueryResponse
	var err error
	if len(scanIDs) > 1 {
		resp, err = v.queryScanPack(ctx, scanIDs, req)
	} else {
		resp, err = coord.Query(ctx, req)
	}
	if err != nil {
		return "", scanbase.MapDrilldownReject(err, rejectFmt)
	}
	return marshalDrilldownJSON(resp)
}

func (v ResultViews) queryFindingGroups(ctx context.Context, coord scanbase.ScanCoordinator, ids []string, req scanbase.QueryRequest, expected string) (string, error) {
	var findings []api.SecurityFinding
	var scans []api.CodeScan
	var fixedAll []api.SecurityFinding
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
		inv := scanbase.FilterIntroducedSince(scanfindings.InventoryFindings([]api.CodeScan{*rec}), req.IntroducedSince)
		findings = append(findings, scanbase.FilterFindings(inv, req)...)
		if req.FixedSince != nil && v.Reads != nil {
			fixed, err := v.Reads.FixedFindingsSince(ctx, rec.CanonicalPath, rec.ScannerID, *req.FixedSince)
			if err != nil {
				return "", err
			}
			fixedAll = append(fixedAll, scanbase.FilterFindings(fixed, req)...)
		}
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
	if len(fixedAll) > 0 {
		fixedAll = scanfindings.MergeByAdvisory(fixedAll)
	}
	return marshalDrilldownJSON(struct {
		PageContract      tooloutput.PageContract     `json:"page_contract"`
		InventoryRevision string                      `json:"inventory_revision"`
		ScanIDs           []string                    `json:"scan_ids"`
		Groups            []scanfindings.FindingGroup `json:"groups"`
		FixedFindings     []api.SecurityFinding       `json:"fixed_findings,omitempty"`
		TotalMatch        int                         `json:"total_match"`
		Offset            int                         `json:"offset"`
		NextOffset        *int                        `json:"next_offset,omitempty"`
		Truncated         bool                        `json:"truncated"`
	}{tooloutput.PageContract{Collection: "groups", Revision: revision}, revision, ids, groups[offset:end], fixedAll, len(groups), offset, next, next != nil})
}

func (v ResultViews) queryScanPack(ctx context.Context, scanIDs []string, req scanbase.QueryRequest) (*api.ScanQueryResponse, error) {
	records, err := loadScanPackRecords(ctx, v.Reads, scanIDs)
	if err != nil {
		return nil, err
	}
	findings, guidance, err := aggregateScanPack(ctx, v.Reads, records)
	if err != nil {
		return nil, err
	}
	findings = scanbase.FilterIntroducedSince(findings, req.IntroducedSince)
	req.ScanID = scanPackIdentity(scanIDs)
	resp, err := scanbase.QuerySecurityFindings(req.ScanID, findings, guidance, req)
	if err != nil {
		return nil, err
	}
	if req.FixedSince != nil && v.Reads != nil {
		var fixedAll []api.SecurityFinding
		for _, rec := range records {
			fixed, err := v.Reads.FixedFindingsSince(ctx, rec.CanonicalPath, rec.ScannerID, *req.FixedSince)
			if err != nil {
				return nil, err
			}
			fixedAll = append(fixedAll, fixed...)
		}
		if len(fixedAll) > 0 {
			resp.FixedFindings = scanbase.FilterFindings(scanfindings.MergeByAdvisory(fixedAll), req)
		}
	}
	return resp, nil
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
