package toolvocabtest

import (
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/toolschema"
)

// PlainToolArgViolation reports an undeclared plain-word `<tool> <field>:<value>`
// or `<tool> <field>=<value>` reference in model-facing prose.
type PlainToolArgViolation struct {
	Source string
	Line   int
	Tool   string
	Field  string
	Raw    string
}

var (
	plainJinjaTagRe = regexp.MustCompile(`(?s)\{\{.*?\}\}|\{%.*?%\}`)
	plainToolArgRe  = regexp.MustCompile(`\b([a-z][a-z0-9_]*)[ \t]+([a-z][a-z0-9_]*)([:=])([^\s,;.)\]"'` + "`" + `]+)`)
)

// StockToolSchemas loads the declared JSON schemas for every stock tool.
func StockToolSchemas() (map[string]map[string]any, error) {
	eff, err := extpacks.CatalogForConsumers()
	if err != nil {
		return nil, err
	}
	cfg, _, err := extpacks.LoadEffectiveToolSchemas(eff)
	if err != nil {
		return nil, err
	}
	return SchemasFromConfig(cfg), nil
}

// SchemasFromConfig extracts each declared tool's ArgsSchema map from cfg.
func SchemasFromConfig(cfg *toolschema.Config) map[string]map[string]any {
	if cfg == nil {
		return nil
	}
	out := make(map[string]map[string]any, len(cfg.Tools))
	for name := range cfg.Tools {
		if meta, ok := cfg.ToolMeta(name); ok {
			out[name] = meta.ArgsSchema
		}
	}
	return out
}

// CheckPlainToolArgs scans prose outside fenced code blocks for plain-word
// `<tool> <field>:<value>` or `<tool> <field>=<value>` references where `<tool>`
// is a declared tool and `<field>` is not a declared property of that tool's schema.
//
// Jinja template tags (`{{ ... }}` and `{% ... %}`) are replaced with spaces
// (preserving line numbers) so adjacent branches are never concatenated.
func CheckPlainToolArgs(source, text string, schemas map[string]map[string]any) []PlainToolArgViolation {
	if len(schemas) == 0 || text == "" {
		return nil
	}
	toolFields := make(map[string]map[string]bool, len(schemas))
	for tool, schema := range schemas {
		props := map[string]bool{}
		collectDeclaredSchemaFields(schema, props)
		toolFields[tool] = props
	}

	cleaned := stripPlainFences(replaceJinjaWithSpaces(text))
	var out []PlainToolArgViolation
	for idx, line := range strings.Split(cleaned, "\n") {
		for _, m := range plainToolArgRe.FindAllStringSubmatch(line, -1) {
			tool, field, sep, val := m[1], m[2], m[3], m[4]
			// Skip URL schemes such as `http://...` or `file://...`.
			if sep == ":" && strings.HasPrefix(val, "/") {
				continue
			}
			fields, knownTool := toolFields[tool]
			if !knownTool {
				continue
			}
			if !fields[field] {
				out = append(out, PlainToolArgViolation{
					Source: source,
					Line:   idx + 1,
					Tool:   tool,
					Field:  field,
					Raw:    m[0],
				})
			}
		}
	}
	return out
}

// FormatPlainToolArgViolations renders violations in source:line diagnostic form.
func FormatPlainToolArgViolations(violations []PlainToolArgViolation) string {
	if len(violations) == 0 {
		return ""
	}
	sorted := append([]PlainToolArgViolation(nil), violations...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Source != sorted[j].Source {
			return sorted[i].Source < sorted[j].Source
		}
		if sorted[i].Line != sorted[j].Line {
			return sorted[i].Line < sorted[j].Line
		}
		if sorted[i].Tool != sorted[j].Tool {
			return sorted[i].Tool < sorted[j].Tool
		}
		return sorted[i].Field < sorted[j].Field
	})
	var b strings.Builder
	for _, v := range sorted {
		fmt.Fprintf(&b, "%s:%d: plain tool argument %q references undeclared field %q on tool %q\n",
			v.Source, v.Line, v.Raw, v.Field, v.Tool)
	}
	return b.String()
}

func replaceJinjaWithSpaces(text string) string {
	return plainJinjaTagRe.ReplaceAllStringFunc(text, func(match string) string {
		if !strings.Contains(match, "\n") {
			return " "
		}
		var b strings.Builder
		for _, r := range match {
			if r == '\n' {
				b.WriteByte('\n')
			} else {
				b.WriteByte(' ')
			}
		}
		return b.String()
	})
}

func stripPlainFences(text string) string {
	lines := strings.Split(text, "\n")
	inFence := false
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "```") || strings.HasPrefix(trimmed, "~~~") {
			inFence = !inFence
			lines[i] = ""
			continue
		}
		if inFence {
			lines[i] = ""
		}
	}
	return strings.Join(lines, "\n")
}

func collectDeclaredSchemaFields(node map[string]any, out map[string]bool) {
	if len(node) == 0 {
		return
	}
	for _, mapKey := range []string{"properties", "patternProperties", "$defs", "definitions"} {
		sub, ok := node[mapKey].(map[string]any)
		if !ok {
			continue
		}
		for name, raw := range sub {
			if mapKey == "properties" {
				out[name] = true
			}
			if child, ok := raw.(map[string]any); ok {
				collectDeclaredSchemaFields(child, out)
			}
		}
	}
	switch items := node["items"].(type) {
	case map[string]any:
		collectDeclaredSchemaFields(items, out)
	case []any:
		for _, elem := range items {
			if child, ok := elem.(map[string]any); ok {
				collectDeclaredSchemaFields(child, out)
			}
		}
	}
	for _, singleKey := range []string{"additionalProperties", "not", "if", "then", "else"} {
		if child, ok := node[singleKey].(map[string]any); ok {
			collectDeclaredSchemaFields(child, out)
		}
	}
	for _, listKey := range []string{"anyOf", "oneOf", "allOf"} {
		list, ok := node[listKey].([]any)
		if !ok {
			continue
		}
		for _, elem := range list {
			if child, ok := elem.(map[string]any); ok {
				collectDeclaredSchemaFields(child, out)
			}
		}
	}
}
