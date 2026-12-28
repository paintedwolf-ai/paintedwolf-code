package providerboundary

import (
	"os"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

var (
	pongoBranchPattern = regexp.MustCompile(`(?s)\{%-?\s*(?:if|elif)\s+(.*?)\s*-?%\}`)
	goBranchPattern    = regexp.MustCompile(`(?s)\{\{-?\s*(?:if|else\s+if)\s+(.*?)\s*-?\}\}`)
	identPattern       = regexp.MustCompile(`\b[a-zA-Z_][a-zA-Z0-9_.]*\b`)
	compareOpPattern   = regexp.MustCompile(`(==|!=|<=|>=|<|>|\bin\b|\bnot\s+in\b|\bcontains\b|\bstartsWith\b|\bendsWith\b|\bmatches\b|\beq\b|\bne\b)`)
)

// alwaysForbiddenRuleFacts name tier, family, size, locality, or provider kind
// facts that no rule condition or template branch may test at all.
var alwaysForbiddenRuleFacts = map[string]bool{
	"tier":              true,
	"model_tier":        true,
	"provider_tier":     true,
	"model_family":      true,
	"model_size":        true,
	"provider_kind":     true,
	"provider_type":     true,
	"provider_locality": true,
	"is_local_provider": true,
	"local_provider":    true,
	"compact_native":    true,
}

// comparisonForbiddenRuleFacts name model or provider identity variables that
// may appear in display-presence checks (e.g. {% if provider_id %}) but must
// never be compared against a value in a rule or template branch.
var comparisonForbiddenRuleFacts = map[string]bool{
	"model":       true,
	"model_id":    true,
	"model_name":  true,
	"provider":    true,
	"provider_id": true,
}

func checkYAMLAndTemplates(r *invariants.Run) {
	dirs := []string{packsDir}
	if info, err := os.Stat(r.Path(portablePackDir)); err == nil && info.IsDir() {
		dirs = append(dirs, portablePackDir)
	}
	scanned := 0
	for _, dir := range dirs {
		for _, f := range r.Tree(dir, ".yaml", ".yml", ".md", ".tmpl") {
			rel := dir + "/" + f.Rel
			text := f.Text()
			scanned++
			if strings.HasSuffix(rel, ".yaml") || strings.HasSuffix(rel, ".yml") {
				inspectYAMLWhenNodes(r, rel, text)
			}
			inspectTemplateBranches(r, rel, text)
		}
	}
	r.Expect(scanned, "pack YAML and template files")
}

func inspectYAMLWhenNodes(r *invariants.Run, rel, text string) {
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		r.Fatalf("parse %s: %v", rel, err)
	}
	walkYAMLWhen(r, rel, &doc)
}

func walkYAMLWhen(r *invariants.Run, rel string, node *yaml.Node) {
	if node == nil {
		return
	}
	if node.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(node.Content); i += 2 {
			keyNode, valNode := derefYAMLNode(node.Content[i]), node.Content[i+1]
			if keyNode != nil && keyNode.Kind == yaml.ScalarNode && keyNode.Value == "when" {
				checkWhenValue(r, rel, valNode, map[*yaml.Node]bool{})
				continue
			}
			walkYAMLWhen(r, rel, valNode)
		}
		return
	}
	for _, child := range node.Content {
		walkYAMLWhen(r, rel, child)
	}
}

func derefYAMLNode(node *yaml.Node) *yaml.Node {
	var seen map[*yaml.Node]bool
	for node != nil && node.Kind == yaml.AliasNode {
		if seen == nil {
			seen = map[*yaml.Node]bool{}
		}
		if seen[node] {
			return nil
		}
		seen[node] = true
		node = node.Alias
	}
	return node
}

func checkWhenValue(r *invariants.Run, rel string, val *yaml.Node, seen map[*yaml.Node]bool) {
	if val == nil || seen[val] {
		return
	}
	seen[val] = true
	switch val.Kind {
	case yaml.ScalarNode:
		if reason := forbiddenConditionReason(val.Value, true); reason != "" {
			id := invariants.ID{Call: "check", Finding: "violation", Key: rel}
			if !r.Exempt(id) {
				r.ReportInput(invariants.InputSite{File: rel, Line: val.Line, Key: rel}, id, "%s:%d: when condition %s (%q)", rel, val.Line, reason, strings.TrimSpace(val.Value))
			}
		}
	case yaml.MappingNode:
		for i := 0; i+1 < len(val.Content); i += 2 {
			k := derefYAMLNode(val.Content[i])
			v := val.Content[i+1]
			if k != nil && k.Kind == yaml.ScalarNode {
				if k.ShortTag() == "!!merge" {
					checkWhenValue(r, rel, v, seen)
					continue
				}
				base := factBaseName(k.Value)
				if alwaysForbiddenRuleFacts[base] || comparisonForbiddenRuleFacts[base] {
					id := invariants.ID{Call: "check", Finding: "violation", Key: rel}
					if !r.Exempt(id) {
						r.ReportInput(invariants.InputSite{File: rel, Line: k.Line, Key: rel}, id, "%s:%d: structured when tests %q", rel, k.Line, k.Value)
					}
				}
			}
		}
	case yaml.SequenceNode:
		for _, item := range val.Content {
			checkWhenValue(r, rel, item, seen)
		}
	case yaml.AliasNode:
		if val.Alias != nil {
			checkWhenValue(r, rel, val.Alias, seen)
		}
	case yaml.DocumentNode:
		for _, child := range val.Content {
			checkWhenValue(r, rel, child, seen)
		}
	}
}

func inspectTemplateBranches(r *invariants.Run, rel, text string) {
	for _, re := range []*regexp.Regexp{pongoBranchPattern, goBranchPattern} {
		for _, loc := range re.FindAllStringSubmatchIndex(text, -1) {
			cond := strings.TrimSpace(text[loc[2]:loc[3]])
			if reason := forbiddenConditionReason(cond, false); reason != "" {
				id := invariants.ID{Call: "check", Finding: "violation", Key: rel}
				if !r.Exempt(id) {
					line := 1 + strings.Count(text[:loc[0]], "\n")
					r.ReportInput(invariants.InputSite{File: rel, Line: line, Key: rel}, id, "%s:%d: template branch %s (%q)", rel, line, reason, cond)
				}
			}
		}
	}
}

func forbiddenConditionReason(expr string, isWhen bool) string {
	stripped := stripQuotedStrings(expr)
	hasComparison := compareOpPattern.MatchString(stripped)
	for _, ident := range identPattern.FindAllString(stripped, -1) {
		base := factBaseName(ident)
		if alwaysForbiddenRuleFacts[base] {
			return "tests forbidden model/provider fact " + ident
		}
		if comparisonForbiddenRuleFacts[base] && hasComparison {
			return "compares model/provider identity " + ident
		}
		if isWhen && comparisonForbiddenRuleFacts[base] && strings.Contains(ident, ".") {
			return "tests model/provider fact " + ident
		}
	}
	return ""
}

func factBaseName(ident string) string {
	if idx := strings.LastIndexByte(ident, '.'); idx >= 0 {
		return strings.ToLower(ident[idx+1:])
	}
	return strings.ToLower(ident)
}

func stripQuotedStrings(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	var quote byte
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if quote != 0 {
			if ch == '\\' && i+1 < len(s) {
				i++
				continue
			}
			if ch == quote {
				quote = 0
			}
			b.WriteByte(' ')
			continue
		}
		if ch == '"' || ch == '\'' {
			quote = ch
			b.WriteByte(' ')
			continue
		}
		b.WriteByte(ch)
	}
	return b.String()
}
