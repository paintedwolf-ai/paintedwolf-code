package repomap

import (
	"slices"
	"sort"
	"strings"

	"github.com/odvcencio/gotreesitter"
)

// CallReference is one grammar-confirmed call-site capture from @reference.call.
type CallReference struct {
	Name      string
	Line      int // 1-based start line of the @name span
	StartByte int
	EndByte   int
	StartRow  int // 0-based
	StartCol  int
	EndRow    int
	EndCol    int
}

// StructuralUnit is one syntax-verified structural span for partial-read context.
type StructuralUnit struct {
	Kind      string // grammar node kind, definition kind, or "section" for Markdown
	Name      string // display name when present; empty for anonymous units
	NameLine  int    // 1-based start line of name when present; 0 when anonymous
	FirstLine int    // 1-based inclusive start line
	LastLine  int    // 1-based inclusive end line
	StartByte int
	EndByte   int
	Named     bool
}

// InclusiveLineSpan converts a 0-based tree-sitter range into 1-based inclusive
// first and last source lines. An exclusive end at column zero maps to the
// preceding occupied line.
func InclusiveLineSpan(startByte, endByte, startRow, endRow, endCol int) (firstLine, lastLine int) {
	firstLine = startRow + 1
	if firstLine < 1 {
		firstLine = 1
	}
	if endByte > startByte && endCol == 0 && endRow > startRow {
		lastLine = endRow
	} else {
		lastLine = endRow + 1
	}
	if lastLine < firstLine {
		lastLine = firstLine
	}
	return firstLine, lastLine
}

// callReferences extracts deduplicated @reference.call captures, excluding any
// capture whose name span coincides with a definition's own name span or lies
// inside non-executable syntax (such as Scheme quoted data or signature lists).
func callReferences(
	langName string,
	lang *gotreesitter.Language,
	tree *gotreesitter.Tree,
	src []byte,
	raw []gotreesitter.Tag,
	defs []DefinitionSpan,
) []CallReference {
	if len(raw) == 0 {
		return nil
	}
	type byteSpan struct {
		start int
		end   int
	}
	defNames := make(map[byteSpan]struct{}, len(defs))
	for _, t := range raw {
		if strings.HasPrefix(t.Kind, "definition.") {
			defNames[byteSpan{start: int(t.NameRange.StartByte), end: int(t.NameRange.EndByte)}] = struct{}{}
		}
	}
	type dedupKey struct {
		start int
		end   int
		name  string
	}
	seen := make(map[dedupKey]struct{})
	out := make([]CallReference, 0)
	for _, t := range raw {
		if t.Kind != "reference.call" {
			continue
		}
		name := strings.TrimSpace(t.Name)
		if name == "" {
			continue
		}
		nr := t.NameRange
		if nr.EndByte <= nr.StartByte {
			nr = t.Range
		}
		bs := byteSpan{start: int(nr.StartByte), end: int(nr.EndByte)}
		if _, isDef := defNames[bs]; isDef {
			continue
		}
		if tree != nil && lang != nil {
			switch langName {
			case "scheme":
				if isSchemeNonCallList(lang, tree.RootNode(), src, t.Range.StartByte, t.Range.EndByte) {
					continue
				}
			case "clojure":
				if isClojureNonCallList(lang, tree.RootNode(), src, t.Range.StartByte, t.Range.EndByte) {
					continue
				}
			case "commonlisp":
				if isCommonLispNonCallList(lang, tree.RootNode(), src, t.Range.StartByte, t.Range.EndByte) {
					continue
				}
			}
		}
		key := dedupKey{start: bs.start, end: bs.end, name: name}
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, CallReference{
			Name:      name,
			Line:      int(nr.StartPoint.Row) + 1,
			StartByte: bs.start,
			EndByte:   bs.end,
			StartRow:  int(nr.StartPoint.Row),
			StartCol:  int(nr.StartPoint.Column),
			EndRow:    int(nr.EndPoint.Row),
			EndCol:    int(nr.EndPoint.Column),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].StartByte != out[j].StartByte {
			return out[i].StartByte < out[j].StartByte
		}
		if out[i].EndByte != out[j].EndByte {
			return out[i].EndByte < out[j].EndByte
		}
		return out[i].Name < out[j].Name
	})
	return out
}

func findNodeByByteSpan(root *gotreesitter.Node, startByte, endByte uint32) *gotreesitter.Node {
	if root == nil || endByte <= startByte {
		return nil
	}
	curr := root.NamedDescendantForByteRange(startByte, endByte)
	for curr != nil {
		if curr.StartByte() == startByte && curr.EndByte() == endByte {
			return curr
		}
		curr = curr.Parent()
	}
	return nil
}

type quoteStep int

const (
	quoteNone quoteStep = iota
	quotePlain
	quoteQuasi
	quoteUnquote
)

// isQuotedData reports whether node is data and not code, from the quoting
// around it. Reading from the outside, a plain quote where code runs makes all
// it holds data. A quasiquote opens a level that an unquote closes, and inside
// one a plain quote is part of the template.
func isQuotedData(node *gotreesitter.Node, stepOf func(*gotreesitter.Node) quoteStep) bool {
	var steps []quoteStep
	for curr := node.Parent(); curr != nil; curr = curr.Parent() {
		if step := stepOf(curr); step != quoteNone {
			steps = append(steps, step)
		}
	}
	level := 0
	for i := len(steps) - 1; i >= 0; i-- {
		switch steps[i] {
		case quotePlain:
			if level == 0 {
				return true
			}
		case quoteQuasi:
			level++
		case quoteUnquote:
			level = max(level-1, 0)
		}
	}
	return level > 0
}

func quoteStepOfHead(head string) quoteStep {
	switch strings.ToLower(head) {
	case "quote":
		return quotePlain
	case "quasiquote":
		return quoteQuasi
	case "unquote", "unquote-splicing":
		return quoteUnquote
	}
	return quoteNone
}

func litQuoteStep(lang *gotreesitter.Language, src []byte) func(*gotreesitter.Node) quoteStep {
	return func(node *gotreesitter.Node) quoteStep {
		switch node.Type(lang) {
		case "quoting_lit":
			return quotePlain
		case "syn_quoting_lit":
			return quoteQuasi
		case "unquoting_lit", "unquote_splicing_lit":
			return quoteUnquote
		case "list_lit":
			if strings.EqualFold(symLitHead(lang, node, src), "quote") {
				return quotePlain
			}
		}
		return quoteNone
	}
}

// isSchemeNonCallList reports whether the Scheme list spanning [startByte, endByte)
// sits inside quoted data or is itself a declaration/binding header rather than
// an executable call. Executable initializers inside let/let*/letrec bindings
// and calls inside unquote/unquote-splicing are retained.
func isSchemeNonCallList(lang *gotreesitter.Language, root *gotreesitter.Node, src []byte, startByte, endByte uint32) bool {
	node := findNodeByByteSpan(root, startByte, endByte)
	if node == nil {
		return false
	}
	if isQuotedData(node, func(curr *gotreesitter.Node) quoteStep {
		switch curr.Type(lang) {
		case "quote":
			return quotePlain
		case "quasiquote":
			return quoteQuasi
		case "unquote", "unquote_splicing":
			return quoteUnquote
		case "list":
			return quoteStepOfHead(schemeListHeadSymbol(lang, curr, src))
		}
		return quoteNone
	}) {
		return true
	}
	// Only the header, parameter or bindings list and the binding pair itself
	// are declarations, never an initializer nested inside a pair.
	parent := node.Parent()
	if parent == nil || parent.Type(lang) != "list" {
		return false
	}
	if isSchemeHeaderOrBindingsList(lang, parent, schemeListHeadSymbol(lang, parent, src), node) {
		return true
	}
	gp := parent.Parent()
	return gp != nil && gp.Type(lang) == "list" && isSchemeLetBindingsList(lang, gp, schemeListHeadSymbol(lang, gp, src), parent)
}

func isSchemeHeaderOrBindingsList(lang *gotreesitter.Language, parent *gotreesitter.Node, head string, child *gotreesitter.Node) bool {
	if parent.NamedChildCount() >= 2 && parent.NamedChild(1) == child {
		switch head {
		case "define", "define-syntax", "lambda", "let", "let*", "letrec":
			return true
		}
	}
	return isSchemeLetBindingsList(lang, parent, head, child)
}

func isSchemeLetBindingsList(lang *gotreesitter.Language, letNode *gotreesitter.Node, head string, candidate *gotreesitter.Node) bool {
	switch head {
	case "let*", "letrec":
		return letNode.NamedChildCount() >= 2 && letNode.NamedChild(1) == candidate
	case "let":
		if letNode.NamedChildCount() >= 2 && letNode.NamedChild(1) == candidate {
			return true
		}
		// Named let: (let loop ((x init) ...) body...)
		if letNode.NamedChildCount() >= 3 && letNode.NamedChild(1).Type(lang) == "symbol" && letNode.NamedChild(2) == candidate {
			return true
		}
	}
	return false
}

func schemeListHeadSymbol(lang *gotreesitter.Language, listNode *gotreesitter.Node, src []byte) string {
	if listNode == nil || listNode.NamedChildCount() == 0 {
		return ""
	}
	first := listNode.NamedChild(0)
	if first == nil || first.Type(lang) != "symbol" {
		return ""
	}
	return strings.TrimSpace(first.Text(src))
}

// isClojureNonCallList reports whether a Clojure list_lit sits inside quoted
// data (e.g. '(foo 1), `(foo 1), (quote (foo 1))) rather than an executable
// invocation. Calls inside unquote/unquote-splicing are retained.
func isClojureNonCallList(lang *gotreesitter.Language, root *gotreesitter.Node, src []byte, startByte, endByte uint32) bool {
	node := findNodeByByteSpan(root, startByte, endByte)
	if node == nil {
		return false
	}
	return isQuotedData(node, litQuoteStep(lang, src))
}

// isCommonLispNonCallList reports whether a Common Lisp list_lit sits inside
// quoted data, a defun parameter list, or a let/let* binding list/pair rather
// than an executable invocation. Executable initializers inside let bindings
// and calls inside unquote are retained.
func isCommonLispNonCallList(lang *gotreesitter.Language, root *gotreesitter.Node, src []byte, startByte, endByte uint32) bool {
	node := findNodeByByteSpan(root, startByte, endByte)
	if node == nil {
		return false
	}
	if isQuotedData(node, litQuoteStep(lang, src)) {
		return true
	}
	for curr := node.Parent(); curr != nil; curr = curr.Parent() {
		if curr.Type(lang) == "defun_header" {
			return true
		}
	}
	bindsIn := func(list, child *gotreesitter.Node, heads ...string) bool {
		return list != nil && list.Type(lang) == "list_lit" && slices.Contains(heads, strings.ToLower(symLitHead(lang, list, src))) &&
			list.NamedChildCount() >= 2 && list.NamedChild(1) == child
	}
	parent := node.Parent()
	if parent == nil || parent.Type(lang) != "list_lit" {
		return false
	}
	return bindsIn(parent, node, "let", "let*", "lambda") || bindsIn(parent.Parent(), parent, "let", "let*")
}

func symLitHead(lang *gotreesitter.Language, listNode *gotreesitter.Node, src []byte) string {
	if listNode == nil || listNode.NamedChildCount() == 0 {
		return ""
	}
	first := listNode.NamedChild(0)
	if first == nil || first.Type(lang) != "sym_lit" {
		return ""
	}
	return strings.TrimSpace(first.Text(src))
}
