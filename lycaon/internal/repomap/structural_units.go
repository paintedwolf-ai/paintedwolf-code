package repomap

import (
	"context"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/tsparse"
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
	failure   *tsparse.Failure
}

// extractStructuralUnits walks the parsed CST to emit syntax-verified
// structural units for partial-read context, including anonymous multiline
// units and host-mapped embedded blocks.
func extractStructuralUnits(
	ctx context.Context,
	langName string,
	lang *gotreesitter.Language,
	tree *gotreesitter.Tree,
	src []byte,
	defs []DefinitionSpan,
	region RegionVisitor,
) ([]StructuralUnit, bool, embeddedAnalysis) {
	if tree == nil || lang == nil || tree.RootNode() == nil {
		return nil, false, embeddedAnalysis{}
	}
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
	emittedDefSpans := make(map[byteSpan]struct{}, len(defs))
	walkTruncated := false
	root := tree.RootNode()
	comments := filekind.CommentKinds(langName)

	var walk func(node *gotreesitter.Node, keyPrefix string)
	walk = func(node *gotreesitter.Node, keyPrefix string) {
		if node == nil || !node.IsNamed() || node.HasError() && node.IsError() || node.IsMissing() {
			return
		}
		if ctx.Err() != nil {
			return
		}
		kind := node.Type(lang)
		startByte := int(node.StartByte())
		endByte := int(node.EndByte())
		startPt := node.StartPoint()
		endPt := node.EndPoint()
		firstLine, lastLine := InclusiveLineSpan(startByte, endByte, int(startPt.Row), int(endPt.Row), int(endPt.Column))

		nextPrefix := keyPrefix
		span := byteSpan{start: startByte, end: endByte}
		def, hasDef := defBySpan[span]
		isRoot := node == root

		// Derive qualified key names for nested JSON/YAML mapping pairs.
		if (langName == "json" && kind == "pair") || (langName == "yaml" && kind == "block_mapping_pair") {
			if pairKey, keyLine := declarativePairKey(lang, node, src); pairKey != "" {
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

		if shouldEmitStructuralUnit(isRoot, comments, lang, node, src, kind, node.NamedChildCount(), firstLine, lastLine, hasDef) {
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
			// The limit is on units. Scripts further down still count.
			if len(units) < maxStructuralUnits {
				units = append(units, unit)
				if unit.Named {
					emittedDefSpans[span] = struct{}{}
				}
			} else {
				walkTruncated = true
			}
		}

		for i := 0; i < int(node.NamedChildCount()); i++ {
			walk(node.NamedChild(i), nextPrefix)
		}
	}

	walk(root, "")
	embedded := analyzeEmbedded(ctx, langName, tree, src, region)
	if embedded.failure != nil {
		return nil, false, embedded
	}

	// Ensure any tagged definition that wasn't matched to a CST node by exact byte
	// span is still represented, without re-adding bare duplicates for spans
	// already emitted (e.g. qualified JSON/YAML mapping pairs).
	for _, d := range defs {
		if d.Name == "" || d.FirstLine <= 0 {
			continue
		}
		if _, already := emittedDefSpans[byteSpan{start: d.StartByte, end: d.EndByte}]; already {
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
	units = append(units, embedded.units...)

	normalized, normTruncated := normalizeStructuralUnits(units)
	return normalized, walkTruncated || normTruncated || embedded.truncated, embedded
}

// isSignificantDirective reports whether a comment-shaped token carries an
// interpreter shebang or compiler/build directive that must remain semantically
// visible rather than being discarded as an inert comment.
func isSignificantDirective(text string) bool {
	trimmed := strings.TrimSpace(text)
	return strings.HasPrefix(trimmed, "#!") ||
		strings.HasPrefix(trimmed, "//go:") ||
		strings.HasPrefix(trimmed, "// +build") ||
		strings.HasPrefix(trimmed, "//+build") ||
		strings.HasPrefix(trimmed, "#pragma")
}

// isCommentNode reports whether node holds only a comment, given the grammar's
// comment kinds. A shebang or a compiler directive is not one.
func isCommentNode(comments []string, lang *gotreesitter.Language, node *gotreesitter.Node, src []byte) bool {
	if node == nil || !slices.Contains(comments, node.Type(lang)) {
		return false
	}
	if len(src) > 0 {
		sb := int(node.StartByte())
		eb := int(node.EndByte())
		if sb >= 0 && eb <= len(src) && eb > sb && isSignificantDirective(string(src[sb:eb])) {
			return false
		}
	}
	return true
}

func shouldEmitStructuralUnit(isRoot bool, comments []string, lang *gotreesitter.Language, node *gotreesitter.Node, src []byte, kind string, namedChildren int, firstLine, lastLine int, hasDef bool) bool {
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
	if namedChildren == 0 || lastLine <= firstLine {
		return false
	}
	if isCommentNode(comments, lang, node, src) {
		return false
	}
	return true
}

func declarativePairKey(lang *gotreesitter.Language, node *gotreesitter.Node, src []byte) (string, int) {
	keyNode := node.ChildByFieldName("key", lang)
	if keyNode == nil && node.NamedChildCount() > 0 {
		keyNode = node.NamedChild(0)
	}
	if keyNode == nil {
		return "", 0
	}
	raw := strings.TrimSpace(keyNode.Text(src))
	if len(raw) >= 2 && ((raw[0] == '"' && raw[len(raw)-1] == '"') || (raw[0] == '\'' && raw[len(raw)-1] == '\'')) {
		raw = raw[1 : len(raw)-1]
	}
	if raw == "" || strings.ContainsAny(raw, "\r\n") {
		return "", 0
	}
	return raw, int(keyNode.StartPoint().Row) + 1
}

// normalizeStructuralUnits deduplicates equal line spans, preferring named
// constructs over anonymous wrappers and qualified names over bare duplicates
// at the same byte span, while preserving distinct declarations sharing a line.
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
		// Prefer qualified names (e.g. "outer.key") over bare duplicates at the same span.
		aQual := strings.Contains(a.Name, ".")
		bQual := strings.Contains(b.Name, ".")
		if aQual != bQual {
			return aQual
		}
		if len(a.Name) != len(b.Name) {
			return len(a.Name) > len(b.Name)
		}
		return a.Name < b.Name
	})

	type lineSpan struct {
		first int
		last  int
	}
	type namedSpanKey struct {
		start int
		end   int
		kind  string
	}
	seenNamed := make(map[lineSpan]map[string]struct{})
	seenNamedSpan := make(map[namedSpanKey]struct{})
	seenAnon := make(map[lineSpan]struct{})
	out := make([]StructuralUnit, 0, min(len(units), maxStructuralUnits))
	truncated := false
	for _, u := range units {
		ls := lineSpan{first: u.FirstLine, last: u.LastLine}
		if u.Named {
			if u.EndByte > u.StartByte {
				sk := namedSpanKey{start: u.StartByte, end: u.EndByte, kind: u.Kind}
				if _, dup := seenNamedSpan[sk]; dup {
					continue
				}
				seenNamedSpan[sk] = struct{}{}
			}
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
			if len(out) >= maxStructuralUnits {
				truncated = true
				break
			}
			out = append(out, u)
		} else {
			if _, hasNamed := seenNamed[ls]; hasNamed {
				continue
			}
			if _, dup := seenAnon[ls]; dup {
				continue
			}
			seenAnon[ls] = struct{}{}
			if len(out) >= maxStructuralUnits {
				truncated = true
				break
			}
			out = append(out, u)
		}
	}
	return out, truncated
}
