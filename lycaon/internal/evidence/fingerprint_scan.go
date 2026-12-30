package evidence

import (
	"encoding/json"
	"net/url"
	"regexp"
	"strings"

	"github.com/lycaon/lycaon/internal/sandbox"
)

var (
	scanFindingFileRE = regexp.MustCompile(`"file"\s*:\s*"([^"]+)"`)
	scanFindingURIRE  = regexp.MustCompile(`"uri"\s*:\s*"([^"]+)"`)
	toolBodyURLRE     = regexp.MustCompile(`https?://[^\s\])>'"]+`)
)

// captureRecordBody retains bounded tool output without trailing host feedback.
func captureRecordBody(rec *Record, content string) string {
	body := strings.TrimSpace(content)
	if len(body) > EvidenceCaptureBodyCapBytes {
		body = body[:EvidenceCaptureBodyCapBytes]
		rec.Truncated = true
	}
	if body != "" {
		rec.Body = append(rec.Body, body)
	}
	return body
}

func populateMCPEvidenceRecord(roots CitationRoots, rec *Record, out ToolOutput) {
	if rec == nil {
		return
	}
	if out.MCP != nil {
		var textParts []string
		for _, part := range out.MCP.Text {
			if part != "" {
				textParts = append(textParts, part)
			}
		}
		bodyText := strings.Join(textParts, "\n")
		if strings.TrimSpace(bodyText) == "" && out.MCP.StructuredContent != nil {
			if raw, err := json.Marshal(out.MCP.StructuredContent); err == nil && strings.TrimSpace(string(raw)) != "null" {
				bodyText = string(raw)
			}
		}
		if strings.TrimSpace(bodyText) == "" {
			bodyText = out.Body
		}
		captureRecordBody(rec, bodyText)
		for _, uri := range out.MCP.ResourceURIs {
			recordMCPURI(roots, rec, uri)
		}
		if out.MCP.StructuredContent != nil {
			collectMCPStructuredFields(roots, rec, out.MCP.StructuredContent)
		}
		return
	}
	body := captureRecordBody(rec, out.Body)
	if obj, ok := jsonToolPayload(body); ok {
		collectMCPStructuredFields(roots, rec, obj)
	}
}

func recordMCPURI(roots CitationRoots, rec *Record, raw string) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return
	}
	lower := strings.ToLower(raw)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		rec.touchURL(raw)
		return
	}
	if strings.HasPrefix(lower, "file://") {
		if parsed, err := url.Parse(raw); err == nil && strings.TrimSpace(parsed.Path) != "" {
			addRecordPath(roots, rec, parsed.Path, FidelityStructured)
		}
	}
}

func collectMCPStructuredFields(roots CitationRoots, rec *Record, value any) {
	switch v := value.(type) {
	case map[string]any:
		for key, item := range v {
			switch strings.ToLower(strings.TrimSpace(key)) {
			case "url", "uri", "final_url", "href":
				if s, ok := item.(string); ok {
					recordMCPURI(roots, rec, s)
					continue
				}
			case "path", "file":
				if s, ok := item.(string); ok {
					addRecordPath(roots, rec, s, FidelityStructured)
					continue
				}
			}
			collectMCPStructuredFields(roots, rec, item)
		}
	case []any:
		for _, item := range v {
			collectMCPStructuredFields(roots, rec, item)
		}
	}
}

func populateSearchRecord(rec *Record, content string) {
	if rec == nil {
		return
	}
	body := strings.TrimSpace(content)
	for _, url := range urlsInToolBody(body) {
		rec.touchURL(url)
	}
	// Search titles supply citation labels.
	obj, ok := jsonToolPayload(content)
	if !ok {
		return
	}
	results, _ := obj["results"].([]any)
	for _, item := range results {
		hit, ok := item.(map[string]any)
		if !ok {
			continue
		}
		url, _ := hit["url"].(string)
		title, _ := hit["title"].(string)
		rec.touchURLTitle(url, title)
	}
}

// populateFetchTitle records the fetched page's title against the URL asked
// for and the URL the tool reports, which differ after a redirect.
func populateFetchTitle(rec *Record, requested, content string) {
	obj, ok := jsonToolPayload(content)
	if !ok {
		return
	}
	title, _ := obj["title"].(string)
	if strings.TrimSpace(title) == "" {
		return
	}
	rec.touchURLTitle(requested, title)
	if final, _ := obj["url"].(string); strings.TrimSpace(final) != "" {
		rec.touchURLTitle(final, title)
	}
}

func populateURLFromPayload(rec *Record, content string) {
	if rec == nil {
		return
	}
	obj, ok := jsonToolPayload(content)
	if !ok {
		return
	}
	if finalURL, ok := obj["final_url"].(string); ok && strings.TrimSpace(finalURL) != "" {
		rec.touchURL(finalURL)
	}
	if u, ok := obj["url"].(string); ok && strings.TrimSpace(u) != "" {
		rec.touchURL(u)
	}
}

func urlsInToolBody(text string) []string {
	text = strings.TrimSpace(text)
	if text == "" {
		return nil
	}
	var out []string
	seen := map[string]struct{}{}
	for _, match := range toolBodyURLRE.FindAllString(text, -1) {
		url := strings.TrimSpace(match)
		if url == "" {
			continue
		}
		if _, dup := seen[url]; dup {
			continue
		}
		seen[url] = struct{}{}
		out = append(out, url)
	}
	return out
}

// populateScanArtifactRecord captures scan tool JSON and indexes finding paths.
func populateScanArtifactRecord(roots CitationRoots, rec *Record, content string) {
	if rec == nil {
		return
	}
	body := captureRecordBody(rec, content)
	for _, p := range scanPathsFromArtifactJSON(body) {
		addRecordPath(roots, rec, p, FidelityStructured)
	}
}

// scanPathsFromArtifactJSON walks the real scan tool wire shapes (ScanQueryResponse,
// ScanPackToolResult, CodeScan, ListScansResponse) and returns repo-relative finding paths.
func scanPathsFromArtifactJSON(body string) []string {
	obj, ok := jsonToolPayload(body)
	if !ok {
		return scanJSONFilePaths(body)
	}
	seen := map[string]struct{}{}
	var out []string
	add := func(raw string) {
		p := NormalizeLedgerPath(raw)
		if p == "" || sandbox.HasParentTraversal(p) {
			return
		}
		if _, dup := seen[p]; dup {
			return
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	collectScanArtifactPaths(obj, add)
	return out
}

func collectScanArtifactPaths(obj map[string]any, add func(string)) {
	if obj == nil {
		return
	}
	collectScanGuidancePaths(obj["guidance"], add)
	collectScanGuidancePaths(obj["guidance_preview"], add)
	collectScanFindingPaths(obj["findings"], add)
	collectScanFindingPaths(obj["new_findings"], add)
	collectScanFindingPaths(obj["resolved_findings"], add)
	collectScanFindingPaths(obj["persisted_findings"], add)
	collectScanFindingPaths(obj["new_findings_sample"], add)
	collectScanGroupPaths(obj["groups"], add)
	if perScan, ok := obj["per_scan"].([]any); ok {
		for _, row := range perScan {
			if m, ok := row.(map[string]any); ok {
				collectScanGuidancePaths(m["guidance_preview"], add)
			}
		}
	}
	if scans, ok := obj["scans"].([]any); ok {
		for _, row := range scans {
			if m, ok := row.(map[string]any); ok {
				collectScanArtifactPaths(m, add)
			}
		}
	}
}

func collectScanGroupPaths(raw any, add func(string)) {
	if raw == nil {
		return
	}
	bytes, err := json.Marshal(raw)
	if err != nil {
		return
	}
	var groups []struct {
		Locations []struct {
			URI string `json:"uri"`
		} `json:"locations"`
	}
	if err := json.Unmarshal(bytes, &groups); err != nil {
		return
	}
	for _, g := range groups {
		for _, loc := range g.Locations {
			if loc.URI != "" {
				add(loc.URI)
			}
		}
	}
}

func collectScanGuidancePaths(raw any, add func(string)) {
	arr, ok := raw.([]any)
	if !ok {
		return
	}
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if f, ok := m["file"].(string); ok {
			add(f)
		}
	}
}

func collectScanFindingPaths(raw any, add func(string)) {
	arr, ok := raw.([]any)
	if !ok {
		return
	}
	for _, item := range arr {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		locs, ok := m["locations"].([]any)
		if !ok {
			continue
		}
		for _, loc := range locs {
			lm, ok := loc.(map[string]any)
			if !ok {
				continue
			}
			if uri, ok := lm["uri"].(string); ok {
				add(uri)
			}
		}
	}
}

func scanJSONFilePaths(body string) []string {
	var out []string
	seen := map[string]struct{}{}
	add := func(raw string) {
		p := NormalizeLedgerPath(raw)
		if p == "" || sandbox.HasParentTraversal(p) {
			return
		}
		if _, dup := seen[p]; dup {
			return
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	for _, m := range scanFindingFileRE.FindAllStringSubmatch(body, -1) {
		add(m[1])
	}
	for _, m := range scanFindingURIRE.FindAllStringSubmatch(body, -1) {
		add(m[1])
	}
	for _, m := range gitJSONPathRE.FindAllStringSubmatch(body, -1) {
		add(m[1])
	}
	return out
}

func grepMatchPaths(content string) []string {
	obj, ok := jsonToolPayload(content)
	if !ok {
		return nil
	}
	raw, ok := obj["matches"].([]any)
	if !ok {
		return nil
	}
	var out []string
	for _, item := range raw {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if p, ok := m["path"].(string); ok && strings.TrimSpace(p) != "" {
			out = append(out, NormalizeLedgerPath(p))
		}
	}
	return out
}
