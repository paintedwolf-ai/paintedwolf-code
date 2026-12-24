package repomap

import (
	"bytes"
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// MaxEmbeddedRegions bounds the child parses of one host file.
const MaxEmbeddedRegions = 256

// EmbeddedRegion is a stretch of another language inside a page or component.
type EmbeddedRegion struct {
	Element EmbedElement
	// Language is the registered grammar. It is empty when the element
	// declares an unsupported, dynamic or conflicting one.
	Language string
	// Declared is the language or type written on the element.
	Declared   string
	Start, End int
	// Row and Column locate Start, zero-based.
	Row, Column int
	LastRow     int
	// Setup marks a Vue script whose bindings a template can use.
	Setup bool
	// Scoped marks a handler that reads its names from a template scope or
	// the component instance, not from a script's own bindings.
	Scoped bool
}

// EmbeddedDeclarations are the tags of one script, at their place in the file.
type EmbeddedDeclarations struct {
	Language string
	Tags     []gotreesitter.Tag
}

// fileTags moves tags of the region's own source to their place in the file.
func (r EmbeddedRegion) fileTags(tags []gotreesitter.Tag) []gotreesitter.Tag {
	out := make([]gotreesitter.Tag, 0, len(tags))
	for _, tag := range tags {
		tag.Range, tag.NameRange = r.fileRange(tag.Range), r.fileRange(tag.NameRange)
		out = append(out, tag)
	}
	return out
}

func (r EmbeddedRegion) fileRange(at gotreesitter.Range) gotreesitter.Range {
	at.StartByte += uint32(r.Start)
	at.EndByte += uint32(r.Start)
	for _, point := range []*gotreesitter.Point{&at.StartPoint, &at.EndPoint} {
		if point.Row == 0 {
			point.Column += uint32(r.Column)
		}
		point.Row += uint32(r.Row)
	}
	return at
}

func tooManyRegions(host string, size int) *tsparse.Failure {
	return &tsparse.Failure{Reason: string(gotreesitter.ParseStopIterationLimit), Language: host, SourceBytes: size, Detail: "embedded analysis limit", ResourceLimit: MaxEmbeddedRegions, ResourceUnit: "embedded regions"}
}

// EmbeddedRegions lists the scripts, styles and Vue event handlers of a host
// file in source order. The support catalog says which hosts have them. Blank
// regions and scripts that hold data are left out. Readers choose from this
// list, so they agree on where code is. It stops after one region more than a
// reader may parse.
func EmbeddedRegions(host string, tree *gotreesitter.Tree) []EmbeddedRegion {
	if !filekind.EmbedsScripts(host) || tree == nil || tree.RootNode() == nil {
		return nil
	}
	w := regionWalk{vue: host == "vue", script: "javascript", lang: tree.Language(), src: tree.Source()}
	if host == "astro" { // Astro compiles every script as TypeScript.
		w.script = "typescript"
	}
	w.visit(tree.RootNode(), false)
	setup, handler := false, "javascript"
	for _, r := range w.out {
		if r.Element == EmbedScript {
			setup = setup || r.Setup
			if r.Language != "" && handler == "javascript" {
				handler = r.Language
			}
		}
	}
	for i := range w.out {
		if r := &w.out[i]; r.Element == EmbedHandler {
			r.Language = handler
			r.Scoped = r.Scoped || !setup
		}
	}
	return w.out
}

type regionWalk struct {
	vue bool
	// script is the language of a script that declares none.
	script string
	lang   *gotreesitter.Language
	src    []byte
	out    []EmbeddedRegion
	// parsed counts the regions a reader would parse.
	parsed int
}

func (w *regionWalk) visit(node *gotreesitter.Node, scoped bool) {
	if node == nil || !node.IsNamed() || node.IsError() || node.IsMissing() || w.parsed > MaxEmbeddedRegions {
		return
	}
	switch kind := node.Type(w.lang); kind {
	case "script_element", "style_element":
		w.element(node, kind == "script_element")
		return
	case "frontmatter_js_block":
		w.add(EmbeddedRegion{Element: EmbedScript, Language: w.script}, node)
		return
	case "directive_attribute":
		if text := node.Text(w.src); w.vue && (strings.HasPrefix(text, "@") || strings.HasPrefix(text, "v-on:")) {
			w.add(EmbeddedRegion{Element: EmbedHandler, Language: "javascript", Scoped: scoped}, w.attributeValue(node))
		}
		return
	default:
	}
	scoped = scoped || w.opensScope(node)
	for i := range node.NamedChildCount() {
		w.visit(node.NamedChild(i), scoped)
	}
}

// opensScope reports an element whose tag binds names for its subtree.
func (w *regionWalk) opensScope(element *gotreesitter.Node) bool {
	for i := range element.NamedChildCount() {
		tag := element.NamedChild(i)
		if kind := tag.Type(w.lang); kind != "start_tag" && kind != "self_closing_tag" {
			continue
		}
		for k := range tag.NamedChildCount() {
			attr := tag.NamedChild(k)
			if attr.Type(w.lang) != "directive_attribute" {
				continue
			}
			text := attr.Text(w.src)
			if strings.HasPrefix(text, "v-slot") || strings.HasPrefix(text, "v-for") || strings.HasPrefix(text, "#") {
				return true
			}
		}
	}
	return false
}

func (w *regionWalk) attributeValue(node *gotreesitter.Node) *gotreesitter.Node {
	for i := range node.NamedChildCount() {
		child := node.NamedChild(i)
		switch child.Type(w.lang) {
		case "attribute_value":
			return child
		case "quoted_attribute_value":
			return w.attributeValue(child)
		default:
		}
	}
	return nil
}

func (w *regionWalk) element(node *gotreesitter.Node, script bool) {
	var raw *gotreesitter.Node
	var attrs EmbedAttributes
	for i := range node.NamedChildCount() {
		child := node.NamedChild(i)
		switch child.Type(w.lang) {
		case "start_tag":
			for k := range child.NamedChildCount() {
				attr := child.NamedChild(k)
				if kind := attr.Type(w.lang); kind == "attribute" || kind == "directive_attribute" {
					attrs.Add(attr.Text(w.src))
				}
			}
		case "raw_text":
			raw = child
		default:
		}
	}
	region := EmbeddedRegion{Element: EmbedStyle, Language: attrs.StyleLanguage(), Declared: attrs.Declared()}
	if script {
		if attrs.Data() {
			return
		}
		region.Element, region.Language, region.Setup = EmbedScript, attrs.ScriptLanguage(w.script), w.vue && attrs.Setup()
	}
	w.add(region, raw)
}

func (w *regionWalk) add(r EmbeddedRegion, code *gotreesitter.Node) {
	if code == nil {
		return
	}
	r.Start, r.End = int(code.StartByte()), int(code.EndByte())
	if r.End > len(w.src) || len(bytes.TrimSpace(w.src[r.Start:r.End])) == 0 {
		return
	}
	at := code.StartPoint()
	r.Row, r.Column, r.LastRow = int(at.Row), int(at.Column), int(code.EndPoint().Row)
	if r.Language != "" {
		w.parsed++
	}
	w.out = append(w.out, r)
}

func analyzeEmbedded(ctx context.Context, host string, tree *gotreesitter.Tree, src []byte, scope FactScope, visit RegionVisitor) embeddedAnalysis {
	var out embeddedAnalysis
	parsed := 0
	for _, r := range EmbeddedRegions(host, tree) {
		if ctx.Err() != nil {
			return out
		}
		if scope == DefinitionFacts && r.Element != EmbedScript {
			continue // Only scripts declare names.
		}
		if r.Language != "" {
			if parsed == MaxEmbeddedRegions {
				return embeddedAnalysis{failure: tooManyRegions(host, len(src))}
			}
			parsed++
		}
		region := analyzeRegion(ctx, r, src, scope, visit)
		if region.failure != nil {
			return region
		}
		out.declarations = append(out.declarations, region.declarations...)
		out.units = append(out.units, region.units...)
		out.calls = append(out.calls, region.calls...)
		out.callables = append(out.callables, region.callables...)
		out.gaps = append(out.gaps, region.gaps...)
	}
	return out
}

func analyzeRegion(ctx context.Context, host EmbeddedRegion, src []byte, scope FactScope, region RegionVisitor) embeddedAnalysis {
	gap := EmbeddedGap{
		Element:   host.Element,
		Language:  host.Declared,
		Reason:    EmbedUnsupported,
		FirstLine: host.Row + 1,
		LastLine:  host.LastRow + 1,
	}
	if host.Language == "" {
		return embeddedAnalysis{gaps: []EmbeddedGap{gap}}
	}
	gap.Language = host.Language
	entry := grammars.DetectLanguageByName(host.Language)
	if entry == nil || entry.Language() == nil {
		return embeddedAnalysis{gaps: []EmbeddedGap{gap}}
	}
	baseStartByte, baseRow, baseCol := host.Start, host.Row, host.Column
	embSrc := src[host.Start:host.End]

	var child TreeFacts
	malformed := false
	err := borrowRegion(ctx, *entry, embSrc, scope, func(tree *gotreesitter.Tree, f TreeFacts) error {
		child = f
		root := tree.RootNode()
		malformed = root == nil || root.HasErrorOrMissing()
		if region != nil && f.HasTagger && !malformed {
			return region(host.Start, host.End, entry.Name, tree, f.clone())
		}
		return nil
	})
	if err != nil {
		return embeddedAnalysis{failure: parseFailure(err, entry.Name, len(embSrc))}
	}
	if !child.HasTagger {
		return embeddedAnalysis{gaps: []EmbeddedGap{gap}}
	}

	var out embeddedAnalysis
	if malformed {
		gap.Reason = EmbedMalformed
		out.gaps = append(out.gaps, gap)
	}
	if host.Element == EmbedScript {
		out.declarations = []EmbeddedDeclarations{{Language: entry.Name, Tags: host.fileTags(child.Tags)}}
	}
	for _, u := range child.Units {
		mapped := u
		mapped.FirstLine += baseRow
		mapped.LastLine += baseRow
		if mapped.NameLine > 0 {
			mapped.NameLine += baseRow
		}
		mapped.StartByte += baseStartByte
		mapped.EndByte += baseStartByte
		out.units = append(out.units, mapped)
	}
	for _, c := range child.Calls {
		mapped := c
		mapped.Line += baseRow
		if mapped.StartRow == 0 {
			mapped.StartCol += baseCol
		}
		if mapped.EndRow == 0 {
			mapped.EndCol += baseCol
		}
		mapped.StartRow += baseRow
		mapped.EndRow += baseRow
		mapped.StartByte += baseStartByte
		mapped.EndByte += baseStartByte
		out.calls = append(out.calls, mapped)
	}
	for _, f := range child.Callables {
		mapped := f
		mapped.FirstLine += baseRow
		mapped.LastLine += baseRow
		if mapped.NameLine > 0 {
			mapped.NameLine += baseRow
		}
		mapped.StartByte += baseStartByte
		mapped.EndByte += baseStartByte
		out.callables = append(out.callables, mapped)
	}
	return out
}

// A sealed cohort holds its host slot and a stable source copy. Embedded
// parses are synchronous and non-recursive (CSS/JS/TS/TSX). Borrow its
// source slice directly: at most one live child per active host and no
// independent reservation that could starve every host at saturation.
func borrowRegion(ctx context.Context, entry grammars.LangEntry, src []byte, scope FactScope, visit func(*gotreesitter.Tree, TreeFacts) error) error {
	owner, _ := ctx.Value(activeHostKey{}).(*analysisScope)
	if owner == nil {
		return BorrowFacts(ctx, entry, src, scope, visit)
	}
	child, cancel, err := owner.lease(ctx)
	if err != nil {
		return err
	}
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	return borrowDirect(child, entry, src, scope, nil, visit, owner)
}
