package evidence

import (
	"regexp"
	"strings"

	"github.com/lycaon/lycaon/internal/sandbox"
)

var (
	gitJSONPathRE   = regexp.MustCompile(`"path"\s*:\s*"([^"]+)"`)
	gitDiffHeaderRE = regexp.MustCompile(`(?:diff --git |[-+]{3} |rename (?:from|to) )([ab]/[^\s"\\]+)`)
)

// populateGitRecord indexes paths from Git receipts and embedded diffs.
func populateGitRecord(roots CitationRoots, rec *Record, content string) {
	if rec == nil {
		return
	}
	body := captureRecordBody(rec, content)
	for _, p := range gitPathsFromOutput(body) {
		addRecordPath(roots, rec, p, FidelityStructured)
	}
}

func populateSurveyRepoRecord(roots CitationRoots, rec *Record, args map[string]any, content string) {
	if rec == nil {
		return
	}
	captureRecordBody(rec, content)
	addRecordPath(roots, rec, stringArg(args, "path"), FidelityStructured)
	obj, ok := jsonToolPayload(content)
	if !ok {
		return
	}
	if p, ok := obj["path"].(string); ok {
		addRecordPath(roots, rec, p, FidelityStructured)
	}
	raw, ok := obj["snapshot"].([]any)
	if !ok {
		return
	}
	for _, item := range raw {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if p, ok := m["path"].(string); ok {
			addRecordPath(roots, rec, p, FidelityStructured)
		}
	}
}

// gitPathsFromOutput extracts repo-relative paths from a git tool's JSON body — stat-mode
// files[], structured "path" fields, and the a/ and b/ headers of any embedded unified diff —
// with git's a/ b/ prefixes stripped and /dev/null dropped.
func gitPathsFromOutput(body string) []string {
	var out []string
	seen := map[string]struct{}{}
	add := func(raw string) {
		p := stripGitPathPrefix(strings.TrimSpace(raw))
		if p == "" || sandbox.HasParentTraversal(p) {
			return
		}
		if _, ok := seen[p]; ok {
			return
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	if obj, ok := jsonToolPayload(body); ok {
		if paths, ok := obj["paths"].([]any); ok {
			for _, raw := range paths {
				if path, ok := raw.(string); ok {
					add(path)
				}
			}
		}
		if raw, ok := obj["files"].([]any); ok {
			for _, item := range raw {
				m, ok := item.(map[string]any)
				if !ok {
					continue
				}
				if p, ok := m["path"].(string); ok {
					add(p)
				}
			}
		}
	}
	for _, m := range gitJSONPathRE.FindAllStringSubmatch(body, -1) {
		add(m[1])
	}
	for _, m := range gitDiffHeaderRE.FindAllStringSubmatch(body, -1) {
		add(m[1])
	}
	return out
}

// scanCommandPaths indexes path tokens after an optional prefix transformation.
func scanCommandPaths(roots CitationRoots, rec *Record, text string, transform func(string) string) {
	if rec == nil || strings.TrimSpace(text) == "" {
		return
	}
	seen := map[string]struct{}{}
	for _, field := range strings.Fields(text) {
		field = strings.Trim(field, `"'`)
		if transform != nil {
			field = transform(field)
		}
		if !looksLikeShellPathToken(field) {
			continue
		}
		if _, ok := seen[field]; ok {
			continue
		}
		seen[field] = struct{}{}
		addRecordPath(roots, rec, field, FidelityScraped)
	}
}

// stripGitPathPrefix drops git's a/ and b/ diff path prefixes and discards /dev/null.
func stripGitPathPrefix(token string) string {
	token = strings.Trim(token, `"'`)
	if token == "/dev/null" { //nolint:gosec // G101 — POSIX null-device path git uses for added/deleted sides, not a secret
		return ""
	}
	if strings.HasPrefix(token, "a/") || strings.HasPrefix(token, "b/") {
		return token[2:]
	}
	return token
}

func findResultPaths(content string) []string {
	obj, ok := jsonToolPayload(content)
	if !ok {
		return nil
	}
	raw, ok := obj["results"].([]any)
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

func listDirPaths(content string) []string {
	obj, ok := jsonToolPayload(content)
	if !ok {
		return nil
	}
	if p, ok := obj["path"].(string); ok && strings.TrimSpace(p) != "" {
		out := []string{NormalizeLedgerPath(p)}
		raw, ok := obj["entries"].([]any)
		if !ok {
			out = append(out, listDirMapTagFiles(obj)...)
			return out
		}
		for _, item := range raw {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if ep, ok := m["path"].(string); ok && strings.TrimSpace(ep) != "" {
				out = append(out, NormalizeLedgerPath(ep))
			}
		}
		return out
	}
	return nil
}

func listDirMapTagFiles(obj map[string]any) []string {
	raw, ok := obj["tags"].([]any)
	if !ok {
		return nil
	}
	var out []string
	for _, item := range raw {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if f, ok := m["file"].(string); ok && strings.TrimSpace(f) != "" {
			out = append(out, NormalizeLedgerPath(f))
		}
	}
	return out
}
