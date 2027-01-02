package repomap

import (
	"bytes"
	"iter"
	"slices"
	"strings"
	"unicode"

	"github.com/lycaon/lycaon/internal/callform"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
)

// recognized decides which definitions of a file with a parse error count. One
// counts when its own name and parameters are whole. An error around it says
// nothing about it: one missing brace can put a whole file inside an error. Nor
// does an error before its name, where a grammar may not know a modifier or a
// macro. An error in its body takes away only what the error node holds.
func recognized(m gotreesitter.QueryMatch, w *treeWalk) bool {
	definition, name := definitionAndName(m)
	if definition == nil {
		return true
	}
	return !w.definition(definition).unopened && !misnamedConstructor(definition, name, w) &&
		!brokenBetween(name, definition) && !signatureBroken(definition, name, w)
}

// misnamedConstructor reports a call that recovery read as a constructor: one
// has the name of its type.
func misnamedConstructor(definition, name *gotreesitter.Node, w *treeWalk) bool {
	if definition.Type(w.lang) != "constructor_declaration" {
		return false
	}
	for node := definition.Parent(); node != nil; node = node.Parent() {
		if of := node.ChildByFieldName("name", w.lang); of != nil {
			return !fault(of) && of.Text(w.src) != name.Text(w.src)
		}
	}
	return false
}

// definitionAndName returns no definition for a match that is none. One without
// a name of its own stands for its name.
func definitionAndName(m gotreesitter.QueryMatch) (definition, name *gotreesitter.Node) {
	for _, c := range m.Captures {
		switch {
		case c.Name == "name":
			name = c.Node
		case strings.HasPrefix(c.Name, "definition."):
			definition = c.Node
		}
	}
	if name == nil {
		name = definition
	}
	return definition, name
}

// definitionFacts is what the names of one definition share. A statement can
// declare thousands of names, so it is worked out once.
type definitionFacts struct {
	bodyStart uint32
	hasBody   bool
	// unopened marks a block without parameters whose opening sign is missing.
	// Only that sign tells its labels from other text.
	unopened bool
	// toNames holds the names and every node between them and the definition.
	toNames map[*gotreesitter.Node]bool
}

func (w *treeWalk) definition(node *gotreesitter.Node) *definitionFacts {
	facts := w.definitions[node]
	if facts == nil {
		facts = &definitionFacts{toNames: map[*gotreesitter.Node]bool{}}
		facts.bodyStart, facts.hasBody = bodyStart(w, node)
		facts.unopened = !facts.hasBody && unopened(node, w)
		if w.definitions == nil {
			w.definitions = map[*gotreesitter.Node]*definitionFacts{}
		}
		w.definitions[node] = facts
	}
	return facts
}

func unopened(definition *gotreesitter.Node, w *treeWalk) bool {
	if !definition.HasErrorOrMissing() {
		return false
	}
	var absent bool
	last := definition.ChildCount() - 1
	i := -1
	for child := range w.children(definition) {
		if i++; isParameters(child, w) {
			return false
		}
		absent = absent || i < last && child.HasErrorOrMissing() && child.StartByte() == child.EndByte()
	}
	return absent
}

// addName is told every name of a tree before the first one is judged.
func (w *treeWalk) addName(definition, name *gotreesitter.Node) {
	to := w.definition(definition).toNames
	for node := name; node != nil && node != definition && !to[node]; node = node.Parent() {
		to[node] = true
	}
}

// brokenBetween reports a fault on the way from a name up to its definition.
func brokenBetween(name, definition *gotreesitter.Node) bool {
	for node := name; node != nil; node = node.Parent() {
		if fault(node) {
			return true
		}
		if node.StartByte() <= definition.StartByte() && node.EndByte() >= definition.EndByte() {
			return false
		}
	}
	return false
}

// Place says how a projection of the named syntax takes a node.
type Place uint8

const (
	// Leave is punctuation, a keyword, a comment or skipped blank text.
	Leave Place = iota
	// Take is a node of its own.
	Take
	// Open is a hidden rule of the grammar. Recovery can leave one in the tree
	// with whole statements below it, which belong to the node above.
	Open
)

// PlaceOf decides it. Recovery marks what it skipped as extra, like a comment,
// and whole calls can stand in it.
func PlaceOf(node *gotreesitter.Node, lang *gotreesitter.Language) Place {
	switch {
	case node == nil:
		return Leave
	case node.IsError():
		return Take
	case node.IsExtra() && (node.ChildCount() == 0 || tsparse.NodeTextKind(node.Type(lang)) == tsparse.TextComment):
		return Leave
	case node.IsNamed():
		return Take
	case node.ChildCount() > 0:
		return Open
	}
	return Leave
}

// DamageOf finds what recovery did to a node.
func DamageOf(node *gotreesitter.Node, lang *gotreesitter.Language, src []byte) callform.Damage {
	w := treeWalk{name: lang.Name, lang: lang, src: src, ended: func() bool { return false }}
	return w.damage(node)
}

func (w *treeWalk) damage(node *gotreesitter.Node) callform.Damage {
	var damage callform.Damage
	if fault(node) {
		damage = callform.Lost
	}
	if !node.HasErrorOrMissing() {
		return damage
	}
	last := node.ChildCount() - 1
	i := -1
	for child := range w.children(node) {
		if i++; child.IsError() || child.IsMissing() && (child.IsNamed() || i < last) {
			damage |= callform.Split
			break
		}
	}
	name := node.ChildByFieldName("name", w.lang)
	if name == nil {
		name = node
	}
	if signatureBroken(node, name, w) {
		damage |= callform.Header
	}
	return damage
}

func fault(node *gotreesitter.Node) bool { return node.IsError() || node.IsMissing() }

// signatureBroken looks from the name to the last parameter list before the
// body. A skipped word directly behind them, or behind a name without them,
// makes the text something else than the grammar found. Before a known body it
// can only be a macro. Skipped punctuation takes nothing away.
func signatureBroken(definition, name *gotreesitter.Node, w *treeWalk) bool {
	end := definition.EndByte()
	facts := w.definition(definition)
	if facts.hasBody {
		end = facts.bodyStart
	}
	var header []*gotreesitter.Node
	last := -1
	collect := func(nodes iter.Seq[*gotreesitter.Node]) (more bool) {
		for next := range nodes {
			if next.StartByte() >= end {
				break
			}
			if facts.toNames[next] {
				// The next name of the statement has its own header.
				return false
			}
			if isParameters(next, w) {
				last = len(header)
			}
			header = append(header, next)
		}
		return true
	}
	if name == definition {
		collect(w.children(definition))
	}
	for node := name; node != nil && node != definition; node = node.Parent() {
		if !collect(w.after(node)) {
			break
		}
	}
	if last >= 0 && endsEarly(header[last+1:], w) {
		return true
	}
	behind := last + 1
	for last >= 0 && behind < len(header) && header[behind].Type(w.lang) == ")" {
		behind++
	}
	follows := last >= 0 && !facts.hasBody || last < 0 && name != definition
	if follows && behind < len(header) && header[behind].IsError() && holdsWord(header[behind], w) {
		return true
	}
	return slices.ContainsFunc(header[:last+1], func(node *gotreesitter.Node) bool {
		return unreadable(node) || isParameters(node, w) && listBroken(node, w)
	})
}

// endsEarly reports skipped text that ends a statement or opens a block before
// the header is over, as before the colon of a Jsonnet field.
func endsEarly(header []*gotreesitter.Node, w *treeWalk) bool {
	at := slices.IndexFunc(header, func(node *gotreesitter.Node) bool {
		return node.IsError() && bytes.ContainsAny(w.src[node.StartByte():node.EndByte()], ";{")
	})
	return at >= 0 && slices.ContainsFunc(header[at:], func(node *gotreesitter.Node) bool {
		return !node.IsNamed() && !node.IsError() && node.Type(w.lang) != ")"
	})
}

func holdsWord(node *gotreesitter.Node, w *treeWalk) bool {
	return bytes.ContainsFunc(w.src[node.StartByte():node.EndByte()], isWordRune)
}

func isWordRune(r rune) bool {
	return r == '_' || unicode.IsLetter(r) || unicode.IsDigit(r)
}

// isParameters excludes the columns of an SQL table, which are its content.
// Jsonnet calls its list params.
func isParameters(node *gotreesitter.Node, w *treeWalk) bool {
	kind := node.Type(w.lang)
	return kind == "params" || kind != "table_parameters" && strings.Contains(kind, "parameter")
}

// unreadable reports skipped text or a missing token. A missing named node is an
// optional part that the grammar expected, as in an empty parameter list.
func unreadable(node *gotreesitter.Node) bool {
	return node.IsError() || node.IsMissing() && !node.IsNamed()
}

// listBroken reports a parameter list whose extent is in doubt. A skipped sign
// inside one parameter leaves the list closed, such as the & of a C++ reference
// in a header that is read as C.
func listBroken(list *gotreesitter.Node, w *treeWalk) bool {
	if !list.HasErrorOrMissing() {
		return false
	}
	for child := range w.children(list) {
		if unreadable(child) || parameterBroken(child, w) {
			return true
		}
	}
	return false
}

func parameterBroken(node *gotreesitter.Node, w *treeWalk) bool {
	if !node.HasErrorOrMissing() {
		return false
	}
	for child := range w.children(node) {
		if child.IsError() && !holdsWord(child, w) {
			continue
		}
		if unreadable(child) || parameterBroken(child, w) {
			return true
		}
	}
	return false
}

// bodyStart finds where the only body of a definition starts.
func bodyStart(w *treeWalk, node *gotreesitter.Node) (uint32, bool) {
	lang := w.lang
	// 1. The standard tree-sitter field name.
	if body := node.ChildByFieldName("body", lang); body != nil {
		return body.StartByte(), true
	}

	// 2. Language-specific grammar shapes.
	named := slices.Collect(w.named(node))
	switch w.name {
	case "r":
		// binary_operator lhs: identifier, rhs: function_definition
		if rhs := node.ChildByFieldName("rhs", lang); rhs != nil {
			if body := rhs.ChildByFieldName("body", lang); body != nil {
				return body.StartByte(), true
			}
		}
	case "ocaml":
		// value_definition -> let_binding -> body
		for _, c := range named {
			if c.Type(lang) == "let_binding" {
				if body := c.ChildByFieldName("body", lang); body != nil {
					return body.StartByte(), true
				}
			}
		}
	case "elixir":
		// (call target: (identifier "def") (arguments ...) (do_block ...))
		for _, c := range named {
			if c.Type(lang) == "do_block" {
				return c.StartByte(), true
			}
		}
	case "clojure", "commonlisp":
		// (defn name [args] body...) and (defun (defun_header ...) body...)
		header := map[string]string{"clojure": "vec_lit", "commonlisp": "defun_header"}[w.name]
		at := slices.IndexFunc(named, func(c *gotreesitter.Node) bool { return c.Type(lang) == header })
		if at >= 0 && at+1 < len(named) {
			return named[at+1].StartByte(), true
		}
	case "scheme":
		// (define (name args...) body...)
		if len(named) >= 3 && named[1].Type(lang) == "list" {
			return named[2].StartByte(), true
		}
	case "jsonnet":
		// (bind (id) (params) <body_expr>) and (field (fieldname) (params) <body_expr>)
		params := false
		for _, child := range named {
			// Comments and what recovery skipped are extra.
			if params && !child.IsExtra() {
				return child.StartByte(), true
			}
			params = params || child.Type(lang) == "params"
		}
	case "julia":
		// Short-form assignment definitions bind the body as the final child.
		if node.Type(lang) == "assignment" && len(named) >= 2 {
			return named[len(named)-1].StartByte(), true
		}
	}

	// 3. Unambiguous single body child by well-known node kind.
	var matched *gotreesitter.Node
	for _, c := range named {
		switch c.Type(lang) {
		case "block", "compound_statement", "statement_block", "function_body", "method_body",
			"body", "body_statement", "script_block", "closure", "do_block", "arrow_expression_clause":
			if matched != nil {
				// More than one candidate: the body is unknown.
				return 0, false
			}
			matched = c
		}
	}
	if matched != nil {
		return matched.StartByte(), true
	}
	return 0, false
}
