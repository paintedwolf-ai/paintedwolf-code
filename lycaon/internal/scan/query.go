package scan

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/advisory"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/pagecursor"
	"github.com/lycaon/lycaon/internal/paginate"
	"github.com/lycaon/lycaon/internal/policycode"
	scancfg "github.com/lycaon/lycaon/internal/scan/configuration"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/pkg/api"
)

const maxQueryPageSize = 1000

var scanQueryPages = pagecursor.For[int]("scan_query")

func queryScope(req QueryRequest) string {
	introStr, fixedStr := "", ""
	if req.IntroducedSince != nil {
		introStr = req.IntroducedSince.UTC().Format(time.RFC3339Nano)
	}
	if req.FixedSince != nil {
		fixedStr = req.FixedSince.UTC().Format(time.RFC3339Nano)
	}
	return pagecursor.Scope(
		req.ScanID, req.Level, req.Kind, req.AdvisoryID,
		req.Fingerprint, req.RuleID, req.Path, req.Code,
		fmt.Sprint(req.Dedupe), introStr, fixedStr,
	)
}

// QueryRequest filters stored scan findings for drill-down.
type QueryRequest struct {
	ScanID      string
	Level       string
	Kind        string
	AdvisoryID  string
	Fingerprint string
	RuleID      string
	Path        string
	Code        string
	Cursor      string
	Offset      int
	Limit       int
	Dedupe      bool
	// IntroducedSince keeps only findings the series first observed at or
	// after this time; FixedSince also returns what it fixed since then.
	IntroducedSince *time.Time
	FixedSince      *time.Time
	// Scope narrows findings, guidance, and fixed_since to what one caller may
	// see. Nil means unscoped (the caller sees the whole stored scan).
	Scope *scanfindings.InventoryScope
}

// queryStringFilters declares every string-valued scan_query filter: its
// argument name and the request field it sets. Argument parsing and the filter
// names each scan advertises read this one table.
var queryStringFilters = []struct {
	name string
	set  func(*QueryRequest, string)
}{
	{"level", func(r *QueryRequest, v string) { r.Level = v }},
	{"kind", func(r *QueryRequest, v string) { r.Kind = v }},
	{"code", func(r *QueryRequest, v string) { r.Code = v }},
	{"path", func(r *QueryRequest, v string) { r.Path = v }},
	{"rule_id", func(r *QueryRequest, v string) { r.RuleID = v }},
	{"fingerprint", func(r *QueryRequest, v string) { r.Fingerprint = v }},
	{"advisory_id", func(r *QueryRequest, v string) { r.AdvisoryID = v }},
}

// QueryFilterNames lists the string-valued scan_query filters in declared order.
func QueryFilterNames() []string {
	out := make([]string, 0, len(queryStringFilters))
	for _, filter := range queryStringFilters {
		out = append(out, filter.name)
	}
	return out
}

// SetStringFilters fills every declared string filter from arg, trimmed.
func (r *QueryRequest) SetStringFilters(arg func(name string) string) {
	for _, filter := range queryStringFilters {
		filter.set(r, strings.TrimSpace(arg(filter.name)))
	}
}

// QueryableStatus describes execution, independently of the coverage achieved.
func QueryableStatus(status api.CodeScanStatus) bool {
	return status == api.CodeScanStatusComplete
}

// Query filters persisted findings and their attached guidance for a completed scan.
func (c *CoordinatorImpl) Query(ctx context.Context, req QueryRequest) (*api.ScanQueryResponse, error) {
	if c == nil || c.reads == nil {
		return nil, fmt.Errorf("scan coordinator not configured")
	}
	scanID := strings.TrimSpace(req.ScanID)
	if scanID == "" {
		return nil, fmt.Errorf("scan_id required")
	}
	if req.Scope != nil {
		return c.queryScoped(ctx, scanID, req)
	}
	scan, err := c.Summary(ctx, scanID)
	if err != nil {
		return nil, err
	}
	if scan == nil {
		return nil, &DrilldownReject{
			Code: policycode.ScanNotFound,
			Data: map[string]any{"scan_id": scanID},
		}
	}
	if !QueryableStatus(scan.Status) {
		return nil, &DrilldownReject{
			Code: policycode.ScanNotComplete,
			Data: map[string]any{
				"scan_id": scanID,
				"status":  string(scan.Status),
			},
		}
	}
	if counts := (scanfindings.InventoryScope{}).Counts(*scan); counts.Unchecked {
		out, err := paginateQueryResponse(scanID, nil, nil, req)
		if err != nil {
			return nil, err
		}
		out.DetailsUnavailable = true
		return c.findings.attachFixedSince(ctx, scan, req, out)
	}
	if scan.FindingSetID != "" && scan.FindingsStored != nil && *scan.FindingsStored > 0 {
		var out *api.ScanQueryResponse
		if req.IntroducedSince != nil {
			// Introduction filters require history stored separately from the finding index.
			out, err = c.findings.queryIntroducedSince(ctx, scan, req)
		} else {
			out, err = c.findings.queryFindingEntries(ctx, scan, req)
		}
		if err != nil {
			return nil, err
		}
		return c.findings.attachFixedSince(ctx, scan, req, out)
	}
	filtered := filterGuidance(scan.Guidance, req)
	if req.Dedupe {
		filtered = dedupeQueryGuidance(filtered)
	}
	out, err := paginateQueryResponse(scanID, nil, filtered, req)
	if err != nil {
		return nil, err
	}
	return c.findings.attachFixedSince(ctx, scan, req, out)
}

// FilterAndDedupeFindings applies req's filters and optional per-scope dedupe
// without pagination clamping.
func FilterAndDedupeFindings(findings []api.SecurityFinding, req QueryRequest) []api.SecurityFinding {
	filtered := FilterFindings(findings, req)
	if req.Dedupe {
		filtered = dedupeQueryFindings(filtered)
	}
	return filtered
}

// GuidanceForFindings returns guidance rows whose location/rule match any
// finding in findings.
func GuidanceForFindings(findings []api.SecurityFinding, guidance []api.ScanGuidanceSummary) []api.ScanGuidanceSummary {
	return nonNilGuidance(guidanceForFindings(findings, guidance))
}

// ResolveQueryPage validates req's cursor against the full query scope and
// returns the [start, end) window, truncation flag, and next cursor for a
// collection of length total.
func ResolveQueryPage(req QueryRequest, total int) (start, end int, truncated bool, nextCursor string, err error) {
	scope := queryScope(req)
	offset := max(req.Offset, 0)
	if req.Cursor != "" {
		dec, err := scanQueryPages.Decode(req.Cursor, scope)
		if err != nil {
			return 0, 0, false, "", err
		}
		offset = max(dec, 0)
	}
	limit := req.Limit
	if limit <= 0 {
		limit = scancfg.DefaultAgentBudget().MaxQueryResults
	}
	limit = min(limit, maxQueryPageSize)
	start = min(offset, total)
	end = min(start+limit, total)
	truncated = end < total
	if truncated {
		token, err := scanQueryPages.Encode(scope, end)
		if err != nil {
			return 0, 0, false, "", err
		}
		nextCursor = token
	}
	return start, end, truncated, nextCursor, nil
}

func QuerySecurityFindings(scanID string, findings []api.SecurityFinding, guidance []api.ScanGuidanceSummary, req QueryRequest) (*api.ScanQueryResponse, error) {
	if req.ScanID == "" {
		req.ScanID = scanID
	}
	if req.Scope != nil {
		findings = req.Scope.Findings(findings)
	}
	introduced := FilterIntroducedSince(findings, req.IntroducedSince)
	filtered := FilterAndDedupeFindings(introduced, req)
	matchedGuidance := guidanceForFindings(filtered, guidance)
	return paginateQueryResponse(scanID, filtered, matchedGuidance, req)
}

func (c *CoordinatorImpl) queryScoped(ctx context.Context, scanID string, req QueryRequest) (*api.ScanQueryResponse, error) {
	scan, err := c.Get(ctx, scanID)
	if err != nil {
		return nil, err
	}
	if scan == nil {
		return nil, &DrilldownReject{
			Code: policycode.ScanNotFound,
			Data: map[string]any{"scan_id": scanID},
		}
	}
	if scan.Status != api.CodeScanStatusComplete {
		return nil, &DrilldownReject{
			Code: policycode.ScanNotComplete,
			Data: map[string]any{
				"scan_id": scanID,
				"status":  string(scan.Status),
			},
		}
	}
	scoped, counts := req.Scope.ViewScan(*scan)
	if !counts.Known || counts.Unchecked {
		scoped.Findings = nil
		scoped.Guidance = nil
	} else if len(scoped.Guidance) > 0 {
		scoped.Guidance = narrowQueryGuidance(scoped.Guidance, scoped.Findings, *req.Scope, len(scan.Findings) > 0)
	}
	var out *api.ScanQueryResponse
	if !counts.Known || counts.Unchecked || scan.FindingSetID != "" || len(scan.Findings) > 0 || counts.Withheld {
		// Pass req without re-running Scope.Findings since ViewScan already narrowed scoped.Findings.
		evalReq := req
		evalReq.Scope = nil
		out, err = QuerySecurityFindings(scanID, scoped.Findings, scoped.Guidance, evalReq)
	} else {
		filtered := filterGuidance(scoped.Guidance, req)
		if req.Dedupe {
			filtered = dedupeQueryGuidance(filtered)
		}
		out, err = paginateQueryResponse(scanID, nil, filtered, req)
	}
	if err != nil {
		return nil, err
	}
	out.DetailsUnavailable = counts.Unchecked
	return c.findings.attachFixedSince(ctx, scan, req, out)
}

func narrowQueryGuidance(guidance []api.ScanGuidanceSummary, visibleFindings []api.SecurityFinding, inv scanfindings.InventoryScope, hadFindings bool) []api.ScanGuidanceSummary {
	visibleRules := make(map[string]bool, len(visibleFindings))
	for _, f := range visibleFindings {
		if f.RuleID != "" {
			visibleRules[f.RuleID] = true
		}
	}
	kept := make([]api.ScanGuidanceSummary, 0, len(guidance))
	for _, g := range guidance {
		if g.File != "" && !inv.PathReadable(g.File) {
			continue
		}
		if hadFindings && g.RuleID != "" && !visibleRules[g.RuleID] {
			continue
		}
		kept = append(kept, g)
	}
	return kept
}

func paginateQueryResponse(scanID string, findings []api.SecurityFinding, guidance []api.ScanGuidanceSummary, req QueryRequest) (*api.ScanQueryResponse, error) {
	scope := queryScope(req)
	offset := req.Offset
	if req.Cursor != "" {
		dec, err := scanQueryPages.Decode(req.Cursor, scope)
		if err != nil {
			return nil, err
		}
		offset = dec
	}
	offset = max(offset, 0)
	limit := req.Limit
	if limit <= 0 {
		limit = scancfg.DefaultAgentBudget().MaxQueryResults
	}
	limit = min(limit, maxQueryPageSize)
	var (
		page       []api.SecurityFinding
		guidPage   []api.ScanGuidanceSummary
		total      int
		truncated  bool
		nextOffset *int
	)
	if len(findings) > 0 {
		page, total, truncated, nextOffset = paginate.Slice(findings, offset, limit)
		guidPage = guidanceForFindings(page, guidance)
	} else {
		guidPage, total, truncated, nextOffset = paginate.Slice(guidance, offset, limit)
	}
	resp := &api.ScanQueryResponse{
		ScanID:     scanID,
		Findings:   page,
		Guidance:   nonNilGuidance(guidPage),
		TotalMatch: total,
		Truncated:  truncated,
	}
	if nextOffset != nil {
		token, err := scanQueryPages.Encode(scope, *nextOffset)
		if err != nil {
			return nil, err
		}
		resp.NextCursor = token
	}
	return resp, nil
}

func nonNilGuidance(in []api.ScanGuidanceSummary) []api.ScanGuidanceSummary {
	if in == nil {
		return []api.ScanGuidanceSummary{}
	}
	return in
}

func FilterFindings(in []api.SecurityFinding, req QueryRequest) []api.SecurityFinding {
	if len(in) == 0 {
		return nil
	}
	levelFilter := strings.TrimSpace(req.Level)
	out := make([]api.SecurityFinding, 0, len(in))
	for _, f := range in {
		if levelFilter != "" && !strings.EqualFold(string(f.Level), levelFilter) {
			continue
		}
		if req.Kind != "" && !strings.EqualFold(string(scanfindings.FindingKind(f)), req.Kind) {
			continue
		}
		if req.AdvisoryID != "" && !advisoryIDMatch(f, req.AdvisoryID) {
			continue
		}
		if req.Fingerprint != "" && !strings.EqualFold(strings.TrimSpace(f.Fingerprints.Primary), req.Fingerprint) {
			continue
		}
		if req.Code != "" && !strings.EqualFold(hintCode(f), req.Code) {
			continue
		}
		if req.RuleID != "" && !strings.Contains(f.RuleID, req.RuleID) {
			continue
		}
		if req.Path != "" {
			uri, _ := primaryLocation(f)
			if uri == "" || !strings.HasPrefix(uri, req.Path) {
				continue
			}
		}
		out = append(out, f)
	}
	return out
}

func advisoryIDMatch(f api.SecurityFinding, want string) bool {
	want = strings.TrimSpace(strings.ToLower(want))
	if want == "" {
		return true
	}
	for _, id := range advisory.IDs(scanfindings.Advisory(f)) {
		if strings.EqualFold(id, want) {
			return true
		}
	}
	return false
}

func dedupeQueryFindings(in []api.SecurityFinding) []api.SecurityFinding {
	seen := map[string]struct{}{}
	out := make([]api.SecurityFinding, 0, len(in))
	for _, f := range in {
		key := strings.TrimSpace(f.Fingerprints.Primary)
		if key == "" {
			uri, line := primaryLocation(f)
			key = f.RuleID + "\x00" + uri + "\x00" + fmt.Sprintf("%d", line)
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, f)
	}
	return out
}

func guidanceForFindings(findings []api.SecurityFinding, guidance []api.ScanGuidanceSummary) []api.ScanGuidanceSummary {
	if len(findings) == 0 || len(guidance) == 0 {
		return nil
	}
	type ruleFileKey struct {
		rule string
		file string
	}
	byCluster := make(map[guidanceClusterKey]int, len(guidance))
	byRuleFile := make(map[ruleFileKey][]int, len(guidance))
	var general []int
	for i, g := range guidance {
		if g.RuleID == "" && g.File == "" {
			general = append(general, i)
			continue
		}
		k := guidanceSummaryClusterKey(g)
		if k.code != "" {
			if _, exists := byCluster[k]; !exists {
				byCluster[k] = i
			}
		}
		rf := ruleFileKey{rule: g.RuleID, file: g.File}
		byRuleFile[rf] = append(byRuleFile[rf], i)
	}
	emitted := make([]bool, len(guidance))
	out := make([]api.ScanGuidanceSummary, 0, len(findings)+len(general))
	emit := func(idx int) {
		if emitted[idx] {
			return
		}
		emitted[idx] = true
		out = append(out, guidance[idx])
	}
	for _, f := range findings {
		k := findingClusterKey(f)
		if k.code != "" {
			if idx, ok := byCluster[k]; ok {
				emit(idx)
			}
			continue
		}
		rows := byRuleFile[ruleFileKey{rule: f.RuleID, file: k.file}]
		if len(rows) == 0 {
			continue
		}
		_, line := primaryLocation(f)
		matched := rows[0]
		for _, idx := range rows {
			if line == 0 || guidance[idx].Line == line {
				matched = idx
				break
			}
		}
		emit(matched)
	}
	for _, idx := range general {
		emit(idx)
	}
	return out
}

func filterGuidance(in []api.ScanGuidanceSummary, req QueryRequest) []api.ScanGuidanceSummary {
	if len(in) == 0 {
		return nil
	}
	levelFilter := strings.TrimSpace(req.Level)
	out := make([]api.ScanGuidanceSummary, 0, len(in))
	for _, g := range in {
		if req.Code != "" && !strings.EqualFold(g.Code, req.Code) {
			continue
		}
		if levelFilter != "" && !strings.EqualFold(string(scanfindings.NormalizeVendorSeverity(string(g.Severity))), levelFilter) {
			continue
		}
		if req.RuleID != "" && !strings.Contains(g.RuleID, req.RuleID) {
			continue
		}
		if req.Path != "" {
			if g.File == "" || !strings.HasPrefix(g.File, req.Path) {
				continue
			}
		}
		out = append(out, g)
	}
	return out
}

func dedupeQueryGuidance(in []api.ScanGuidanceSummary) []api.ScanGuidanceSummary {
	seen := map[string]struct{}{}
	out := make([]api.ScanGuidanceSummary, 0, len(in))
	for _, g := range in {
		key := g.Code + "\x00" + g.File
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, g)
	}
	return out
}

// FilterIntroducedSince keeps only findings whose stamped history records
// first observation at or after since.
func FilterIntroducedSince(in []api.SecurityFinding, since *time.Time) []api.SecurityFinding {
	if since == nil || len(in) == 0 {
		return in
	}
	cutoff := since.UTC()
	kept := make([]api.SecurityFinding, 0, len(in))
	for _, finding := range in {
		if finding.History != nil && !finding.History.IntroducedAt.Before(cutoff) {
			kept = append(kept, finding)
		}
	}
	return kept
}

// queryIntroducedSince loads the set, stamps history, and keeps the findings
// the series first observed at or after the requested time.
func (s *FindingStore) queryIntroducedSince(ctx context.Context, scan *api.CodeScan, req QueryRequest) (*api.ScanQueryResponse, error) {
	var findings []api.SecurityFinding
	err := s.tx.readSnapshot(ctx, func(qtx *db.Queries) error {
		loaded, err := loadFindingEntries(ctx, qtx, scan.FindingSetID)
		if err != nil {
			return err
		}
		if err := attachFindingHistory(ctx, qtx, scan.CanonicalPath, scan.ScannerID, loaded); err != nil {
			return err
		}
		findings = loaded
		return nil
	})
	if err != nil {
		return nil, err
	}
	kept := FilterIntroducedSince(findings, req.IntroducedSince)
	return QuerySecurityFindings(scan.ID, kept, scan.Guidance, req)
}

// attachFixedSince adds the findings the series fixed at or after the
// requested time, under the same filters as the page.
func (s *FindingStore) attachFixedSince(ctx context.Context, scan *api.CodeScan, req QueryRequest, out *api.ScanQueryResponse) (*api.ScanQueryResponse, error) {
	if req.FixedSince == nil || out == nil {
		return out, nil
	}
	fixed, err := s.FixedFindingsSince(ctx, scan.CanonicalPath, scan.ScannerID, *req.FixedSince)
	if err != nil {
		return nil, err
	}
	if req.Scope != nil {
		if req.Scope.Readable != nil {
			fixed = req.Scope.Findings(fixed)
		} else if req.Scope.Limited() {
			fixed = nil
		}
	}
	out.FixedFindings = FilterFindings(fixed, req)
	return out, nil
}
