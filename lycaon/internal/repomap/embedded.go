package repomap

import (
	"bytes"
	"context"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/odvcencio/gotreesitter"
)

// MaxEmbeddedRegions bounds the child parses of one file.
const MaxEmbeddedRegions = 256

// EmbeddedRegion is a script inside a page or component.
type EmbeddedRegion struct {
	// Language is the registered grammar. It is empty when the element
	// declares an unsupported, dynamic or conflicting one.
	Language   string
	Start, End int
	// Row and Column are where it starts, counted from zero.
	Row, Column int
}

// embeddedRegions lists the scripts in a file of the host language in source
// order. The support catalog says which languages hold scripts. Blank scripts
// and those that hold data are left out. It stops after one region more than a
// reader may parse.
func embeddedRegions(ctx context.Context, host string, tree *gotreesitter.Tree) []EmbeddedRegion {
	if !filekind.EmbedsScripts(host) {
		return nil
	}
	w := regionWalk{walk: newTreeWalk(ctx, host, tree, tree.Source()), undeclared: "javascript"}
	if host == "astro" { // Astro compiles every script as TypeScript.
		w.undeclared = "typescript"
	}
	w.visit(tree.RootNode())
	return w.out
}

type regionWalk struct {
	walk *treeWalk
	// undeclared is the language of a script that names none.
	undeclared string
	out        []EmbeddedRegion
}

func (w *regionWalk) visit(node *gotreesitter.Node) {
	if !node.IsNamed() || node.IsMissing() || len(w.out) > MaxEmbeddedRegions {
		return
	}
	switch node.Type(w.walk.lang) {
	case "script_element":
		w.script(node)
	case "frontmatter_js_block":
		w.add(w.undeclared, node)
	default:
		for child := range w.walk.named(node) {
			w.visit(child)
		}
	}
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
	if raw != nil && !attrs.Data() {
		w.add(attrs.Language(w.undeclared), raw)
	}
}

func (w *regionWalk) add(language string, code *gotreesitter.Node) {
	start, end, at := int(code.StartByte()), int(code.EndByte()), code.StartPoint()
	if len(bytes.TrimSpace(w.walk.src[start:end])) == 0 {
		return
	}
	w.out = append(w.out, EmbeddedRegion{Language: language, Start: start, End: end, Row: int(at.Row), Column: int(at.Column)})
}
