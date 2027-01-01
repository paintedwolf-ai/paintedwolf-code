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
	body := content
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
	captureRecordBody(rec, out.Body)
	if out.MCP == nil {
		return
	}
	// Ordinary text can look like JSON without being a protocol field.
	if n := out.MCP.StructuredBytes; n > 0 && n <= len(out.Body) {
		var fields any
		if json.Unmarshal([]byte(out.Body[:n]), &fields) == nil {
			collectMCPStructuredFields(roots, rec, fields)
		}
	}
	for _, span := range out.MCP.Resources {
		if span.Start >= 0 && span.Start < span.End && span.End <= len(out.Body) {
			recordMCPURI(roots, rec, out.Body[span.Start:span.End])
		}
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
	body := content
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

func populateFetchRecord(roots CitationRoots, rec *Record, args map[string]any, content string) {
	requested := stringArg(args, "url")
	rec.touchURL(requested)
	populateFetchTitle(rec, requested, content)
	for _, shown := range urlsInToolBody(content) {
		rec.showURL(shown)
	}
	if dest := stringArg(args, "dest"); dest != "" {
		rec.touchIdentity(custodyIdentity(roots, dest), FidelityStructured)
		rec.Custody.External = true
	}
}

func populatePageRecord(rec *Record, args map[string]any, content string) {
	rec.touchURL(stringArg(args, "url"))
	populateURLFromPayload(rec, content)
	captureRecordBody(rec, content)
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
		named := roots
		if p.rootID != "" {
			named.ActiveRootID = p.rootID
		}
		addRecordPath(named, rec, p.path, FidelityStructured)
	}
}

// scanPath is a flagged file and the project folder its scan row names.
// An empty rootID means the row names no folder.
type scanPath struct{ rootID, path string }

// scanPathsFromArtifactJSON walks the real scan tool wire shapes (ScanQueryResponse,
// ScanPackToolResult, CodeScan, ListScansResponse) and returns the flagged files.
func scanPathsFromArtifactJSON(body string) []scanPath {
	obj, ok := jsonToolPayload(body)
	if !ok {
		return scanJSONFilePaths(body)
	}
	var out scanPathSet
	collectScanArtifactPaths(obj, "", out.add)
	return out.paths
}

type scanPathSet struct {
	seen  map[scanPath]struct{}
	paths []scanPath
}

func (s *scanPathSet) add(rootID, raw string) {
	p := scanPath{rootID: rootID, path: NormalizeLedgerPath(raw)}
	if p.path == "" || sandbox.HasParentTraversal(p.path) {
		return
	}
	if _, dup := s.seen[p]; dup {
		return
	}
	if s.seen == nil {
		s.seen = map[scanPath]struct{}{}
	}
	s.seen[p] = struct{}{}
	s.paths = append(s.paths, p)
}

// scanRowRoot is the folder a row names, or the folder of the result around it.
func scanRowRoot(row map[string]any, enclosing string) string {
	if id, _ := row["root_id"].(string); strings.TrimSpace(id) != "" {
		return strings.TrimSpace(id)
	}
	return enclosing
}

func collectScanArtifactPaths(obj map[string]any, enclosing string, add func(rootID, path string)) {
	if obj == nil {
		return
	}
	rootID := scanRowRoot(obj, enclosing)
	collectScanGuidancePaths(obj["guidance"], rootID, add)
	collectScanGuidancePaths(obj["guidance_preview"], rootID, add)
	collectScanFindingPaths(obj["findings"], rootID, add)
	collectScanFindingPaths(obj["new_findings"], rootID, add)
	collectScanFindingPaths(obj["resolved_findings"], rootID, add)
	collectScanFindingPaths(obj["persisted_findings"], rootID, add)
	collectScanFindingPaths(obj["new_findings_sample"], rootID, add)
	collectScanFindingPaths(obj["groups"], rootID, add)
	if perScan, ok := obj["per_scan"].([]any); ok {
		for _, row := range perScan {
			if m, ok := row.(map[string]any); ok {
				collectScanGuidancePaths(m["guidance_preview"], scanRowRoot(m, rootID), add)
			}
		}
	}
	if scans, ok := obj["scans"].([]any); ok {
		for _, row := range scans {
			if m, ok := row.(map[string]any); ok {
				collectScanArtifactPaths(m, rootID, add)
			}
		}
	}
}

func collectScanGuidancePaths(raw any, enclosing string, add func(rootID, path string)) {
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
			add(scanRowRoot(m, enclosing), f)
		}
	}
}

func collectScanFindingPaths(raw any, enclosing string, add func(rootID, path string)) {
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
				add(scanRowRoot(m, enclosing), uri)
			}
		}
	}
}

func scanJSONFilePaths(body string) []scanPath {
	var out scanPathSet
	for _, re := range []*regexp.Regexp{scanFindingFileRE, scanFindingURIRE, gitJSONPathRE} {
		for _, m := range re.FindAllStringSubmatch(body, -1) {
			out.add("", m[1])
		}
	}
	return out.paths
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
