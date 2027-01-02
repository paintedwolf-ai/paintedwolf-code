package filebriefing

import (
	"strings"
	"unicode"
)

// windowDeclarations returns the outline's declarations. A file without any
// starts its windows at headers, assignment keys or paragraphs instead.
func windowDeclarations(req windowRequest) ([]declaration, string) {
	if len(req.Outline.Symbols) > 0 {
		out := make([]declaration, 0, len(req.Outline.Symbols))
		for _, symbol := range req.Outline.Symbols {
			out = append(out, declaration{Kind: symbol.Kind, Name: symbol.Name, Line: symbol.Line})
		}
		return closeSections(out), "ok"
	}
	if headers := markdownHeaders(req.Source); len(headers) > 0 {
		return closeSections(headers), "degraded_headers"
	}
	if keys := assignmentKeys(req.Source); len(keys) > 0 {
		return keys, "degraded_keys"
	}
	return paragraphs(req.Source), "degraded_paragraphs"
}

// closeSections ends each section where the next declaration starts.
func closeSections(declarations []declaration) []declaration {
	for i := range declarations[:len(declarations)-1] {
		if d := &declarations[i]; d.Kind == "section" || d.Kind == "header" {
			d.EndLine = declarations[i+1].Line - 1
		}
	}
	return declarations
}

func markdownHeaders(source string) []declaration {
	var out []declaration
	for i, line := range strings.Split(source, "\n") {
		t := strings.TrimSpace(line)
		if !strings.HasPrefix(t, "#") {
			continue
		}
		level := 0
		for _, r := range t {
			if r == '#' {
				level++
				continue
			}
			break
		}
		if level == 0 || level > 6 || (level < len(t) && t[level] != ' ' && t[level] != '\t') {
			continue
		}
		rest := strings.TrimSpace(t[level:])
		if rest == "" {
			continue
		}
		out = append(out, declaration{Kind: "header", Name: rest, Line: i + 1})
	}
	return out
}

func assignmentKeys(source string) []declaration {
	var out []declaration
	seen := map[string]bool{}
	for i, line := range strings.Split(source, "\n") {
		t := strings.TrimSpace(line)
		if t == "" || strings.HasPrefix(t, "#") || strings.HasPrefix(t, "//") {
			continue
		}
		key := ""
		switch {
		case strings.HasPrefix(t, "\"") || strings.HasPrefix(t, "'"):
			quote := t[0]
			end := strings.IndexByte(t[1:], quote)
			if end < 0 {
				continue
			}
			key = t[1 : 1+end]
			rest := strings.TrimSpace(t[1+end+1:])
			if !strings.HasPrefix(rest, ":") {
				continue
			}
		default:
			for _, sep := range []string{":", "="} {
				if j := strings.Index(t, sep); j > 0 {
					cand := strings.TrimSpace(t[:j])
					if isSimpleIdent(cand) {
						key = cand
						break
					}
				}
			}
		}
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, declaration{Kind: "field", Name: key, Line: i + 1})
		if len(out) >= 24 {
			break
		}
	}
	return out
}

func paragraphs(source string) []declaration {
	lines := strings.Split(source, "\n")
	var out []declaration
	i := 0
	for i < len(lines) && len(out) < 6 {
		for i < len(lines) && strings.TrimSpace(lines[i]) == "" {
			i++
		}
		if i >= len(lines) {
			break
		}
		start := i
		var b strings.Builder
		for i < len(lines) && strings.TrimSpace(lines[i]) != "" {
			if b.Len() > 0 {
				b.WriteByte(' ')
			}
			b.WriteString(strings.TrimSpace(lines[i]))
			i++
			if b.Len() > 120 {
				break
			}
		}
		name := b.String()
		if len(name) > 80 {
			name = name[:80]
		}
		if name == "" {
			continue
		}
		out = append(out, declaration{Kind: "paragraph", Name: name, Line: start + 1})
	}
	return out
}

func isSimpleIdent(s string) bool {
	if s == "" || len(s) > 64 {
		return false
	}
	for i, r := range s {
		if unicode.IsLetter(r) || r == '_' {
			continue
		}
		if i > 0 && (unicode.IsDigit(r) || r == '-' || r == '.') {
			continue
		}
		return false
	}
	return true
}
