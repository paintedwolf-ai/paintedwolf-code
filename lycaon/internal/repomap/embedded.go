package repomap

import (
	"bytes"
	"context"
	"strings"

	"github.com/odvcencio/gotreesitter"
)

// MaxEmbeddedRegions bounds the child parses of one Vue file.
const MaxEmbeddedRegions = 256

// EmbeddedRegion is a script or an event handler inside a Vue file.
type EmbeddedRegion struct {
	// Language is the registered grammar. It is empty when the element
	// declares an unsupported, dynamic or conflicting one.
	Language   string
	Start, End int
	Handler    bool
	// Setup marks a script whose bindings a template can use.
	Setup bool
	// Scoped marks a handler that reads its names from a template scope or
	// the component instance, not from a script's own bindings.
	Scoped bool
}

// EmbeddedRegions lists the code of a Vue file in source order. Blank regions
// and scripts that hold data are left out. It stops after one region more than
// a reader may parse.
func EmbeddedRegions(ctx context.Context, tree *gotreesitter.Tree) []EmbeddedRegion {
	if tree == nil || tree.RootNode() == nil {
		return nil
	}
	w := regionWalk{walk: newTreeWalk(ctx, "vue", tree)}
	w.visit(tree.RootNode(), false)
	setup, handler := false, "javascript"
	for _, r := range w.out {
		if !r.Handler {
			setup = setup || r.Setup
			if r.Language != "" && handler == "javascript" {
				handler = r.Language
			}
		}
	}
	for i := range w.out {
		if r := &w.out[i]; r.Handler {
			r.Language = handler
			r.Scoped = r.Scoped || !setup
		}
	}
	return w.out
}

type regionWalk struct {
	walk *treeWalk
	out  []EmbeddedRegion
	// parsed counts the regions a reader would parse.
	parsed int
}

func (w *regionWalk) visit(node *gotreesitter.Node, scoped bool) {
	if node == nil || !node.IsNamed() || node.IsError() || node.IsMissing() || w.parsed > MaxEmbeddedRegions {
		return
	}
	switch node.Type(w.walk.lang) {
	case "script_element":
		w.script(node)
		return
	case "style_element":
		return
	case "directive_attribute":
		if text := node.Text(w.walk.src); strings.HasPrefix(text, "@") || strings.HasPrefix(text, "v-on:") {
			w.add(EmbeddedRegion{Handler: true, Language: "javascript", Scoped: scoped}, w.attributeValue(node))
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

func (w *regionWalk) script(node *gotreesitter.Node) {
	var raw *gotreesitter.Node
	var attrs ScriptAttributes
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
	if !attrs.Data() {
		w.add(EmbeddedRegion{Language: attrs.Language(), Setup: attrs.Setup()}, raw)
	}
}

func (w *regionWalk) add(r EmbeddedRegion, code *gotreesitter.Node) {
	if code == nil {
		return
	}
	r.Start, r.End = int(code.StartByte()), int(code.EndByte())
	if r.End > len(w.walk.src) || len(bytes.TrimSpace(w.walk.src[r.Start:r.End])) == 0 {
		return
	}
	if r.Language != "" {
		w.parsed++
	}
	w.out = append(w.out, r)
}
