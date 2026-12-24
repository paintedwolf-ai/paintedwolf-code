package repomap

import (
	"bytes"
	"cmp"
	"context"
	"strings"

	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// MaxEmbeddedRegions bounds the child parses of one host file.
const MaxEmbeddedRegions = 256

// EmbeddedRegion is a stretch of another language inside an HTML or Vue file.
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

// EmbeddedRegions lists the scripts, styles and Vue event handlers of a host
// file in source order. Blank regions and scripts that hold data are left
// out. Readers choose from this list, so they agree on where code is. It
// stops after one region more than a reader may parse.
func EmbeddedRegions(ctx context.Context, host string, tree *gotreesitter.Tree) []EmbeddedRegion {
	if host != "html" && host != "vue" || tree == nil || tree.RootNode() == nil {
		return nil
	}
	return embeddedRegions(newTreeWalk(ctx, host, tree), tree)
}

func embeddedRegions(t *treeWalk, tree *gotreesitter.Tree) []EmbeddedRegion {
	w := regionWalk{walk: t, vue: t.name == "vue"}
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
	walk *treeWalk
	vue  bool
	out  []EmbeddedRegion
	// parsed counts the regions a reader would parse.
	parsed int
}

func (w *regionWalk) visit(node *gotreesitter.Node, scoped bool) {
	if node == nil || !node.IsNamed() || node.IsError() || node.IsMissing() || w.parsed > MaxEmbeddedRegions {
		return
	}
	switch kind := node.Type(w.walk.lang); kind {
	case "script_element", "style_element":
		w.element(node, kind == "script_element")
		return
	case "directive_attribute":
		if text := node.Text(w.walk.src); w.vue && (strings.HasPrefix(text, "@") || strings.HasPrefix(text, "v-on:")) {
			w.add(EmbeddedRegion{Element: EmbedHandler, Language: "javascript", Scoped: scoped}, w.attributeValue(node))
		}
		return
	default:
	}
	scoped = scoped || w.opensScope(node)
	for child := range w.walk.named(node) {
		w.visit(child, scoped)
	}
}

// opensScope reports an element whose tag binds names for its subtree.
func (w *regionWalk) opensScope(element *gotreesitter.Node) bool {
	for tag := range w.walk.named(element) {
		if kind := tag.Type(w.walk.lang); kind != "start_tag" && kind != "self_closing_tag" {
			continue
		}
		for attr := range w.walk.named(tag) {
			if attr.Type(w.walk.lang) != "directive_attribute" {
				continue
			}
			text := attr.Text(w.walk.src)
			if strings.HasPrefix(text, "v-slot") || strings.HasPrefix(text, "v-for") || strings.HasPrefix(text, "#") {
				return true
			}
		}
	}
	return false
}

func (w *regionWalk) attributeValue(node *gotreesitter.Node) *gotreesitter.Node {
	for child := range w.walk.named(node) {
		switch child.Type(w.walk.lang) {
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
	for child := range w.walk.named(node) {
		switch child.Type(w.walk.lang) {
		case "start_tag":
			for attr := range w.walk.named(child) {
				if kind := attr.Type(w.walk.lang); kind == "attribute" || kind == "directive_attribute" {
					attrs.Add(attr.Text(w.walk.src))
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
		region.Element, region.Language, region.Setup = EmbedScript, attrs.ScriptLanguage(), w.vue && attrs.Setup()
	}
	w.add(region, raw)
}

func (w *regionWalk) add(r EmbeddedRegion, code *gotreesitter.Node) {
	if code == nil {
		return
	}
	r.Start, r.End = int(code.StartByte()), int(code.EndByte())
	if r.End > len(w.walk.src) || len(bytes.TrimSpace(w.walk.src[r.Start:r.End])) == 0 {
		return
	}
	at := code.StartPoint()
	r.Row, r.Column, r.LastRow = int(at.Row), int(at.Column), int(code.EndPoint().Row)
	if r.Language != "" {
		w.parsed++
	}
	w.out = append(w.out, r)
}

func analyzeEmbedded(ctx context.Context, host string, tree *gotreesitter.Tree, src []byte) embeddedAnalysis {
	var out embeddedAnalysis
	parsed := 0
	for _, r := range EmbeddedRegions(ctx, host, tree) {
		if ctx.Err() != nil {
			return out
		}
		if r.Language != "" {
			if parsed == MaxEmbeddedRegions {
				out.gaps = append(out.gaps, r.gap(EmbedLimit))
				return out
			}
			parsed++
		}
		region := analyzeRegion(ctx, r, src)
		out.units = append(out.units, region.units...)
		out.calls = append(out.calls, region.calls...)
		out.callables = append(out.callables, region.callables...)
		out.gaps = append(out.gaps, region.gaps...)
		out.truncated = out.truncated || region.truncated
	}
	return out
}

func (r EmbeddedRegion) gap(reason EmbedGapReason) EmbeddedGap {
	return EmbeddedGap{
		Element:   r.Element,
		Language:  cmp.Or(r.Language, r.Declared),
		Reason:    reason,
		FirstLine: r.Row + 1,
		LastLine:  r.LastRow + 1,
	}
}

func analyzeRegion(ctx context.Context, host EmbeddedRegion, src []byte) embeddedAnalysis {
	entry := grammars.DetectLanguageByName(host.Language)
	if host.Language == "" || entry == nil || entry.Language() == nil {
		return embeddedAnalysis{gaps: []EmbeddedGap{host.gap(EmbedUnsupported)}}
	}
	baseStartByte, baseRow, baseCol := host.Start, host.Row, host.Column
	embSrc := src[host.Start:host.End]

	var child TreeFacts
	malformed := false
	err := borrowRegion(ctx, *entry, embSrc, func(tree *gotreesitter.Tree, f TreeFacts) error {
		child = f
		root := tree.RootNode()
		malformed = root == nil || root.HasErrorOrMissing()
		return nil
	})
	if err != nil {
		return embeddedAnalysis{gaps: []EmbeddedGap{host.gap(EmbedUnfinished)}}
	}
	if !child.HasTagger {
		return embeddedAnalysis{gaps: []EmbeddedGap{host.gap(EmbedUnsupported)}}
	}

	out := embeddedAnalysis{truncated: child.UnitsTruncated}
	if malformed {
		out.gaps = append(out.gaps, host.gap(EmbedMalformed))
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
func borrowRegion(ctx context.Context, entry grammars.LangEntry, src []byte, visit func(*gotreesitter.Tree, TreeFacts) error) error {
	owner, _ := ctx.Value(activeHostKey{}).(*analysisScope)
	if owner == nil {
		return BorrowFacts(ctx, entry, src, NavigationFacts, visit)
	}
	child, cancel, err := owner.lease(ctx)
	if err != nil {
		return err
	}
	defer cancel()
	stop := context.AfterFunc(ctx, cancel)
	defer stop()
	return borrowDirect(child, entry, src, NavigationFacts, visit, owner)
}
