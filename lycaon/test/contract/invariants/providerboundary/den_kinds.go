package providerboundary

import (
	"go/ast"
	"os"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/test/contract/invariants"
)

func checkDenProviderKindLiterals(r *invariants.Run) {
	kinds := loadDeclaredProviderKinds(r)
	r.Expect(len(kinds), "declared provider kinds")

	checked := 0
	for _, f := range r.Tree(denSrcDir, ".ts", ".tsx") {
		if isExcludedDenFile(f.Rel) {
			continue
		}
		checked++
		inspectDenFileForKinds(r, f.Rel, f.Text(), kinds)
	}
	r.Expect(checked, "Den production TypeScript files")
}

func loadDeclaredProviderKinds(r *invariants.Run) map[string]bool {
	kinds := map[string]bool{}
	if _, err := os.Stat(r.Path(providerKindsCatalogPath)); err == nil {
		parseProviderKindsYAML(r, providerKindsCatalogPath, kinds)
	}
	parseProvidersYAML(r, providersCatalogPath, kinds)
	parseProviderKindSpecsGo(r, kinds)
	return kinds
}

func parseProviderKindsYAML(r *invariants.Run, rel string, out map[string]bool) {
	var doc struct {
		Kinds map[string]any `yaml:"kinds"`
	}
	if err := yaml.Unmarshal(r.Bytes(rel), &doc); err != nil {
		r.Fatalf("parse %s: %v", rel, err)
	}
	for k := range doc.Kinds {
		if trimmed := strings.TrimSpace(k); trimmed != "" {
			out[trimmed] = true
		}
	}
}

func parseProvidersYAML(r *invariants.Run, rel string, out map[string]bool) {
	var doc yaml.Node
	if err := yaml.Unmarshal(r.Bytes(rel), &doc); err != nil {
		r.Fatalf("parse %s: %v", rel, err)
	}
	var walk func(n *yaml.Node)
	walk = func(n *yaml.Node) {
		if n == nil {
			return
		}
		if n.Kind == yaml.MappingNode {
			for i := 0; i+1 < len(n.Content); i += 2 {
				k, v := n.Content[i], n.Content[i+1]
				if k.Kind == yaml.ScalarNode && k.Value == "kind" && v.Kind == yaml.ScalarNode {
					if trimmed := strings.TrimSpace(v.Value); trimmed != "" {
						out[trimmed] = true
					}
					continue
				}
				walk(v)
			}
			return
		}
		for _, child := range n.Content {
			walk(child)
		}
	}
	walk(&doc)
}

func parseProviderKindSpecsGo(r *invariants.Run, out map[string]bool) {
	f, ok := r.Go().File(providerHelpersPath)
	if !ok {
		return
	}
	ast.Inspect(f.Syntax(), func(n ast.Node) bool {
		vs, ok := n.(*ast.ValueSpec)
		if !ok {
			return true
		}
		for i, name := range vs.Names {
			if name.Name != "providerKindSpecs" || i >= len(vs.Values) {
				continue
			}
			lit, ok := vs.Values[i].(*ast.CompositeLit)
			if !ok {
				continue
			}
			for _, elt := range lit.Elts {
				kv, ok := elt.(*ast.KeyValueExpr)
				if !ok {
					continue
				}
				if key, ok := invariants.StringLit(kv.Key); ok && key != "" {
					out[key] = true
				}
			}
		}
		return true
	})
}

func isExcludedDenFile(rel string) bool {
	if strings.HasPrefix(rel, "test/") || strings.HasPrefix(rel, "api/mocks/") {
		return true
	}
	if strings.Contains(rel, ".test.") || strings.Contains(rel, ".spec.") {
		return true
	}
	if strings.HasSuffix(rel, ".generated.ts") || strings.HasSuffix(rel, ".generated.tsx") {
		return true
	}
	return rel == "api/types.ts"
}

type tsStringLiteral struct {
	value string
	line  int
}

func inspectDenFileForKinds(r *invariants.Run, rel, src string, kinds map[string]bool) {
	seen := map[string]bool{}
	var hits []tsStringLiteral
	for _, lit := range scanTSStringLiterals(src) {
		if !kinds[lit.value] {
			continue
		}
		key := rel + ":" + lit.value
		if seen[key] {
			continue
		}
		seen[key] = true
		hits = append(hits, lit)
	}
	if len(hits) == 0 {
		return
	}
	if r.Exempt(rel) {
		return
	}
	slices.SortFunc(hits, func(a, b tsStringLiteral) int {
		if a.line != b.line {
			return a.line - b.line
		}
		return strings.Compare(a.value, b.value)
	})
	for _, hit := range hits {
		r.Report("%s/%s:%d: provider kind literal %q outside generated provider catalog", denSrcDir, rel, hit.line, hit.value)
	}
}

func scanTSStringLiterals(src string) []tsStringLiteral {
	var out []tsStringLiteral
	line := 1
	n := len(src)
	for i := 0; i < n; i++ {
		ch := src[i]
		if ch == '\n' {
			line++
			continue
		}
		if ch == '/' && i+1 < n {
			if src[i+1] == '/' {
				i += 2
				for i < n && src[i] != '\n' {
					i++
				}
				if i < n && src[i] == '\n' {
					line++
				}
				continue
			}
			if src[i+1] == '*' {
				i += 2
				for i+1 < n && !(src[i] == '*' && src[i+1] == '/') {
					if src[i] == '\n' {
						line++
					}
					i++
				}
				i++
				continue
			}
		}
		if ch == '"' || ch == '\'' {
			startLine := line
			quote := ch
			var b strings.Builder
			i++
			for i < n && src[i] != quote {
				if src[i] == '\\' && i+1 < n {
					i++
					b.WriteByte(src[i])
					i++
					continue
				}
				if src[i] == '\n' {
					line++
					break
				}
				b.WriteByte(src[i])
				i++
			}
			out = append(out, tsStringLiteral{value: b.String(), line: startLine})
		}
	}
	return out
}
