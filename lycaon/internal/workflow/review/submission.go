package review

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/reviewcoverage"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	"github.com/lycaon/lycaon/internal/workflow/toolguard"
	workflowvalidation "github.com/lycaon/lycaon/internal/workflow/validation"
	"github.com/lycaon/lycaon/internal/workflow/verdictcall"
	"github.com/lycaon/lycaon/pkg/api"
)

// Structured verdict fields retain JSON in the durable string-valued record.
func ParseSubmission(def workflowdef.ReviewLoopDef, args map[string]any) (map[string]string, []api.CitationGroundingCitedEvidence, []string, error) {
	if args == nil {
		return nil, nil, nil, fmt.Errorf("verdict object required")
	}
	if err := rejectUnknownKeys(args, "the row", "verdict", "cited_evidence", "cited_urls"); err != nil {
		return nil, nil, nil, err
	}
	raw, ok := args["verdict"].(map[string]any)
	if !ok || len(raw) == 0 {
		return nil, nil, nil, fmt.Errorf("verdict must be a non-empty object of schema fields")
	}
	verdict := make(map[string]string, len(raw))
	for _, key := range slices.Sorted(maps.Keys(raw)) {
		kind, declared := def.VerdictSchema[key]
		encoded, err := encodeVerdictField(kind, declared, key, raw[key])
		if err != nil {
			return nil, nil, nil, err
		}
		verdict[key] = encoded
	}
	cited, err := parseVerdictCitedEvidence(args["cited_evidence"])
	if err != nil {
		return nil, nil, nil, err
	}
	urls, err := parseVerdictCitedURLs(args["cited_urls"])
	if err != nil {
		return nil, nil, nil, err
	}
	return verdict, cited, urls, nil
}

// encodeVerdictField checks a declared member against its declared type. An
// undeclared member keeps its value so validation can name it as undeclared
// instead of faulting it for a type the schema never asked for.
func encodeVerdictField(kind string, declared bool, field string, value any) (string, error) {
	if !declared {
		if text, ok := value.(string); ok {
			return text, nil
		}
		raw, err := json.Marshal(value)
		if err != nil {
			return "", fmt.Errorf("encode verdict field %q: %w", field, err)
		}
		return string(raw), nil
	}
	switch kind {
	case workflowdef.VerdictClaimsType, workflowdef.VerdictSetAsidesType:
		if _, ok := value.([]any); !ok {
			return "", fmt.Errorf("verdict field %q must be an array", field)
		}
	case workflowdef.VerdictCoverageType:
		if _, ok := value.(map[string]any); !ok {
			return "", fmt.Errorf("verdict field %q must be an object", field)
		}
	default:
		text, ok := value.(string)
		if !ok {
			return "", fmt.Errorf("verdict field %q must be a string", field)
		}
		return text, nil
	}
	raw, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("encode verdict field %q: %w", field, err)
	}
	return string(raw), nil
}

// parseVerdictCitedURLs decodes the strict URL citation channel.
func parseVerdictCitedURLs(raw any) ([]string, error) {
	if raw == nil {
		return nil, nil
	}
	items, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("cited_urls must be an array of non-empty http(s) URLs")
	}
	var out []string
	seen := map[string]struct{}{}
	for i, item := range items {
		s, ok := item.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return nil, fmt.Errorf("cited_urls[%d] must be a non-empty string", i)
		}
		s = strings.TrimSpace(s)
		parsed, err := url.ParseRequestURI(s)
		if err != nil || parsed.Host == "" || (parsed.Scheme != "https" && parsed.Scheme != "http") {
			return nil, fmt.Errorf("cited_urls[%d] must be an http(s) URL", i)
		}
		if _, dup := seen[s]; dup {
			return nil, fmt.Errorf("cited_urls[%d] duplicates %q", i, s)
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out, nil
}

// parseVerdictCitedEvidence decodes a citation list. Each entry cites an
// observed evidence handle, a repo path, or both, with an optional excerpt.
func parseVerdictCitedEvidence(raw any) ([]api.CitationGroundingCitedEvidence, error) {
	if raw == nil {
		return nil, nil
	}
	rawCited, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("cited_evidence must be an array of citation objects")
	}
	var cited []api.CitationGroundingCitedEvidence
	seen := map[string]struct{}{}
	for i, item := range rawCited {
		m, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("cited_evidence[%d] must be an object with handle or path/line/excerpt", i)
		}
		if err := rejectUnknownKeys(m, fmt.Sprintf("cited_evidence[%d]", i), "handle", "path", "line", "excerpt"); err != nil {
			return nil, err
		}
		ce := api.CitationGroundingCitedEvidence{
			Handle:  strings.TrimSpace(toolguard.StringArg(m["handle"])),
			Path:    strings.TrimSpace(toolguard.StringArg(m["path"])),
			Excerpt: strings.TrimSpace(toolguard.StringArg(m["excerpt"])),
		}
		if rawLine, present := m["line"]; present {
			n, ok := rawLine.(float64)
			if !ok || n < 1 || n != float64(int(n)) {
				return nil, fmt.Errorf("cited_evidence[%d].line must be a positive integer", i)
			}
			ce.Line = int(n)
		}
		if defect := reviewcoverage.CitationDefect(ce); defect != "" {
			return nil, fmt.Errorf("cited_evidence[%d] %s", i, defect)
		}
		key := fmt.Sprintf("%s\x00%s\x00%d\x00%s", ce.Handle, ce.Path, ce.Line, ce.Excerpt)
		if _, dup := seen[key]; dup {
			return nil, fmt.Errorf("cited_evidence[%d] duplicates an earlier citation", i)
		}
		seen[key] = struct{}{}
		cited = append(cited, ce)
	}
	return cited, nil
}

func rejectUnknownKeys(values map[string]any, object string, allowed ...string) error {
	allow := make(map[string]struct{}, len(allowed))
	for _, key := range allowed {
		allow[key] = struct{}{}
	}
	var unknown []string
	for key := range values {
		if _, ok := allow[key]; !ok {
			unknown = append(unknown, key)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	sort.Strings(unknown)
	return fmt.Errorf("%s has undeclared field(s): %s", object, strings.Join(unknown, ", "))
}

// scanGroupRejectDetails names the cited ids that are not the run's groups,
// and for any that name a scan, the group ids that scan holds in the run.
func scanGroupRejectDetails(check ScanGroupCheck) map[string]any {
	const sample = 8
	unknown := check.Unknown
	if len(unknown) > sample {
		unknown = unknown[:sample]
	}
	scans := make([]string, 0, len(check.ScanIDs))
	for id := range check.ScanIDs {
		scans = append(scans, id)
	}
	sort.Strings(scans)
	var hints []string
	for _, id := range scans {
		groups := check.ScanIDs[id]
		if len(groups) > sample {
			groups = groups[:sample]
		}
		hint := id + " is a scan id"
		if len(groups) > 0 {
			hint += "; its groups in this run include " + strings.Join(groups, ", ")
		} else {
			hint += "; none of its groups are in this run's inventory"
		}
		hints = append(hints, hint)
	}
	return map[string]any{
		"unknown_groups": unknown,
		"scan_id_groups": hints,
	}
}

// verdictGroundingRejectDetails returns bounded machine-readable citation audit facts.
func verdictGroundingRejectDetails(outline string, out runstate.ReviewOutcome) map[string]any {
	details := map[string]any{
		"ungrounded_count":  out.UngroundedCount,
		"ungrounded_sample": out.UngroundedSample,
		"uncited_reviewers": out.UncitedReviewers,
		"observed_handles":  out.ObservedHandles,
		"expected_call":     outline,
	}
	maps.Copy(details, out.Uncredited.Facts())
	return details
}

func verdictRepairs(outline string, out runstate.ReviewOutcome) []runstate.VerdictRepair {
	var repairs []runstate.VerdictRepair
	if issue := out.InventoryIssue; issue != nil {
		details := issue.Details()
		code := policycode.SubmitVerdictInventoryUnaccounted
		if issue.Code == policycode.SubmitVerdictScansPending {
			code = policycode.SubmitVerdictScansPending
		}
		repairs = append(repairs, runstate.VerdictRepair{Code: code, Details: details})
	}
	if len(out.MissingAgents) > 0 {
		repairs = append(repairs, runstate.VerdictRepair{Code: policycode.SubmitVerdictReviewerMissing, Details: map[string]any{"missing_reviewers": out.MissingAgents, "expected_call": outline}})
	}
	if !out.GroundingCode.IsZero() {
		repairs = append(repairs, runstate.VerdictRepair{Code: out.GroundingCode, Details: verdictGroundingRejectDetails(outline, out)})
	}
	if issue := out.QuestionIssue; issue != nil {
		repairs = append(repairs, runstate.VerdictRepair{Code: issue.Code, Details: issueRepairDetails(outline, issue)})
	}
	if issue := out.CoverageIssue; issue != nil && !slices.ContainsFunc(repairs, func(r runstate.VerdictRepair) bool { return r.Code.String() == issue.Code.String() }) {
		repairs = append(repairs, runstate.VerdictRepair{Code: issue.Code, Details: issueRepairDetails(outline, issue)})
	}
	return repairs
}

// issueRepairDetails adds the accepted verdict to an invalid verdict's repair.
func issueRepairDetails(outline string, issue *toolrejection.ToolReject) map[string]any {
	details := maps.Clone(issue.Data)
	if details == nil {
		details = map[string]any{}
	}
	if _, ok := details["expected_call"]; !ok && issue.Code == policycode.SubmitVerdictInvalid {
		details["expected_call"] = outline
	}
	return details
}
