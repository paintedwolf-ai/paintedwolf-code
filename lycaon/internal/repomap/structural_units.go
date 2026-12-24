package repomap

import (
	"sort"
	"strings"

	"github.com/odvcencio/gotreesitter"
)

const maxStructuralUnits = 4096

// genericFileRoots are top-level parser roots that wrap an entire file rather
// than a specific syntactic construct.
var genericFileRoots = map[string]bool{
	"source_file":      true,
	"source":           true,
	"program":          true,
	"document":         true,
	"stream":           true,
	"translation_unit": true,
	"compilation_unit": true,
	"module":           true,
	"chunk":            true,
	"fragment":         true,
	"stylesheet":       true,
	"query":            true,
	"ql":               true,
	"script":           true,
	"config_file":      true,
}

// parserWrapperKinds are pure grouping wrappers whose span duplicates a
// meaningful parent or child without adding structural identity.
var parserWrapperKinds = map[string]bool{
	"block_node":             true,
	"flow_node":              true,
	"statement_list":         true,
	"statements":             true,
	"declaration_list":       true,
	"field_declaration_list": true,
	"expression_statement":   true,
	"simple_statements":      true,
	"body_statement":         true,
	"script_block_body":      true,
	"statement":              true,
	"expression":             true,
	"pipeline":               true,
	"pipeline_chain":         true,
	"moduleMember":           true,
	"document_root":          true,
}

type embeddedAnalysis struct {
	units     []StructuralUnit
	calls     []CallReference
	callables []CallableFact
	gaps      []EmbeddedGap
	truncated bool
}

// extractStructuralUnits lists the syntax-verified structural units that give a
// partial read its context, including anonymous multiline units. It says
// whether the limit left some out.
func extractStructuralUnits(w *treeWalk, root *gotreesitter.Node, defs []DefinitionSpan, embedded []StructuralUnit) ([]StructuralUnit, bool) {
	if root == nil {
		return nil, false
	}
	lang, langName := w.lang, w.name
	type byteSpan struct {
		start int
		end   int
	}
	defBySpan := make(map[byteSpan]DefinitionSpan, len(defs))
	for _, d := range defs {
		key := byteSpan{start: d.StartByte, end: d.EndByte}
		if existing, ok := defBySpan[key]; !ok || (existing.Name == "" && d.Name != "") {
			defBySpan[key] = d
		}
	}

	var units []StructuralUnit
	truncated := false

	var walk func(node *gotreesitter.Node, keyPrefix string)
	walk = func(node *gotreesitter.Node, keyPrefix string) {
		if node == nil || !node.IsNamed() || node.HasError() && node.IsError() || node.IsMissing() {
			return
		}
		kind := node.Type(lang)
		startByte := int(node.StartByte())
		endByte := int(node.EndByte())
		startPt := node.StartPoint()
		endPt := node.EndPoint()
		firstLine, lastLine := InclusiveLineSpan(startByte, endByte, int(startPt.Row), int(endPt.Row), int(endPt.Column))

		nextPrefix := keyPrefix
		def, hasDef := defBySpan[byteSpan{start: startByte, end: endByte}]
		isRoot := node == root

		// Derive qualified key names for nested JSON/YAML mapping pairs.
		if (langName == "json" && kind == "pair") || (langName == "yaml" && kind == "block_mapping_pair") {
			if pairKey, keyLine := declarativePairKey(w, node); pairKey != "" {
				qualified := pairKey
				if keyPrefix != "" {
					qualified = keyPrefix + "." + pairKey
				}
				nextPrefix = qualified
				if !hasDef || def.Name == "" || strings.Contains(qualified, ".") {
					def = DefinitionSpan{
						Kind:      "field",
						Name:      qualified,
						NameLine:  keyLine,
						FirstLine: firstLine,
						LastLine:  lastLine,
						StartByte: startByte,
						EndByte:   endByte,
					}
					hasDef = true
				}
			}
		}

		if shouldEmitStructuralUnit(isRoot, kind, len(w.firstNamed(node, 1)) > 0, firstLine, lastLine, hasDef) {
			if len(units) >= maxStructuralUnits {
				truncated = true
				return
			}
			unit := StructuralUnit{
				Kind:      kind,
				FirstLine: firstLine,
				LastLine:  lastLine,
				StartByte: startByte,
				EndByte:   endByte,
			}
			if hasDef && def.Name != "" {
				unit.Kind = def.Kind
				unit.Name = def.Name
				unit.NameLine = def.NameLine
				if unit.NameLine <= 0 {
					unit.NameLine = firstLine
				}
				unit.Named = true
			}
			units = append(units, unit)
		}

		for child := range w.named(node) {
			if walk(child, nextPrefix); truncated {
				return
			}
		}
	}

	walk(root, "")

	// Ensure any tagged definition that wasn't matched to a CST node by exact byte
	// span is still represented.
	for _, d := range defs {
		if d.Name == "" || d.FirstLine <= 0 {
			continue
		}
		units = append(units, StructuralUnit{
			Kind:      d.Kind,
			Name:      d.Name,
			NameLine:  d.NameLine,
			FirstLine: d.FirstLine,
			LastLine:  d.LastLine,
			StartByte: d.StartByte,
			EndByte:   d.EndByte,
			Named:     true,
		})
	}
	units = append(units, embedded...)
	units, over := normalizeStructuralUnits(units)
	return units, truncated || over
}

func shouldEmitStructuralUnit(isRoot bool, kind string, hasChildren bool, firstLine, lastLine int, hasDef bool) bool {
	if isRoot && genericFileRoots[kind] {
		return false
	}
	if genericFileRoots[kind] || parserWrapperKinds[kind] {
		return false
	}
	if hasDef {
		return true
	}
	// Exclude leaf tokens and single-line anonymous nodes.
	if !hasChildren || lastLine <= firstLine {
		return false
	}
	if strings.Contains(kind, "comment") {
		return false
	}
	return true
}

func declarativePairKey(w *treeWalk, node *gotreesitter.Node) (string, int) {
	keyNode := node.ChildByFieldName("key", w.lang)
	if keyNode == nil {
		first := w.firstNamed(node, 1)
		if len(first) == 0 {
			return "", 0
		}
		keyNode = first[0]
	}
	raw := strings.TrimSpace(keyNode.Text(w.src))
	if len(raw) >= 2 && ((raw[0] == '"' && raw[len(raw)-1] == '"') || (raw[0] == '\'' && raw[len(raw)-1] == '\'')) {
		raw = raw[1 : len(raw)-1]
	}
	if raw == "" || strings.ContainsAny(raw, "\r\n") {
		return "", 0
	}
	return raw, int(keyNode.StartPoint().Row) + 1
}

// normalizeStructuralUnits deduplicates equal line spans, preferring named
// constructs over anonymous wrappers, and sorts deterministically. It keeps the
// first units up to the limit and says whether there were more.
func normalizeStructuralUnits(units []StructuralUnit) ([]StructuralUnit, bool) {
	if len(units) == 0 {
		return nil, false
	}
	sort.Slice(units, func(i, j int) bool {
		a, b := units[i], units[j]
		if a.FirstLine != b.FirstLine {
			return a.FirstLine < b.FirstLine
		}
		if a.LastLine != b.LastLine {
			return a.LastLine > b.LastLine
		}
		if a.Named != b.Named {
			return a.Named
		}
		if a.StartByte != b.StartByte {
			return a.StartByte < b.StartByte
		}
		if a.EndByte != b.EndByte {
			return a.EndByte > b.EndByte
		}
		if a.Kind != b.Kind {
			return a.Kind < b.Kind
		}
		return a.Name < b.Name
	})

	type lineSpan struct {
		first int
		last  int
	}
	seenNamed := make(map[lineSpan]map[string]struct{})
	seenAnon := make(map[lineSpan]struct{})
	out := make([]StructuralUnit, 0, len(units))
	for _, u := range units {
		ls := lineSpan{first: u.FirstLine, last: u.LastLine}
		if u.Named {
			names := seenNamed[ls]
			if names == nil {
				names = make(map[string]struct{})
				seenNamed[ls] = names
			}
			key := u.Kind + "\x00" + u.Name
			if _, dup := names[key]; dup {
				continue
			}
			names[key] = struct{}{}
		} else {
			if _, hasNamed := seenNamed[ls]; hasNamed {
				continue
			}
			if _, dup := seenAnon[ls]; dup {
				continue
			}
			seenAnon[ls] = struct{}{}
		}
		if len(out) == maxStructuralUnits {
			return out, true
		}
		out = append(out, u)
	}
	return out, false
}
