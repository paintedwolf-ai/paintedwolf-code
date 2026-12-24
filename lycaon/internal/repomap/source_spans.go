package repomap

import (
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
	w *treeWalk,
	root *gotreesitter.Node,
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
	var lists map[nodeSpan]*gotreesitter.Node
	if w.name == "scheme" {
		lists = w.bySpan(root)
	}
	for _, t := range raw {
		if w.ended() {
			return nil
		}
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
		if list := lists[nodeSpan{t.Range.StartByte, t.Range.EndByte}]; list != nil && isSchemeNonCallList(w, list) {
			continue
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

// isSchemeNonCallList reports whether a Scheme list sits inside quoted data or is itself a declaration/binding header rather than
// an executable call. Executable initializers inside let/let*/letrec bindings
// and calls inside unquote/unquote-splicing are retained.
func isSchemeNonCallList(w *treeWalk, node *gotreesitter.Node) bool {
	lang := w.lang
	unquoted := false
	for prev, curr := node, node.Parent(); curr != nil; prev, curr = curr, curr.Parent() {
		kind := curr.Type(lang)
		switch kind {
		case "quote":
			return true
		case "unquote", "unquote_splicing":
			unquoted = true
		case "quasiquote":
			if !unquoted {
				return true
			}
			unquoted = false
		case "list":
			head := schemeListHeadSymbol(w, curr)
			if head == "quote" {
				return true
			}
			// Only filter the header/parameter/bindings list or binding pair
			// itself (prev == node), never executable initializer expressions
			// nested inside a binding pair.
			if prev == node {
				if isSchemeHeaderOrBindingsList(w, curr, head, node) {
					return true
				}
				if gp := curr.Parent(); gp != nil && gp.Type(lang) == "list" {
					gpHead := schemeListHeadSymbol(w, gp)
					if isSchemeLetBindingsList(w, gp, gpHead, curr) {
						return true
					}
				}
			}
		}
	}
	return false
}

func isSchemeHeaderOrBindingsList(w *treeWalk, parent *gotreesitter.Node, head string, child *gotreesitter.Node) bool {
	if first := w.firstNamed(parent, 2); len(first) == 2 && first[1] == child {
		switch head {
		case "define", "define-syntax", "lambda", "let", "let*", "letrec":
			return true
		}
	}
	return isSchemeLetBindingsList(w, parent, head, child)
}

func isSchemeLetBindingsList(w *treeWalk, letNode *gotreesitter.Node, head string, candidate *gotreesitter.Node) bool {
	first := w.firstNamed(letNode, 3)
	if len(first) < 2 {
		return false
	}
	switch head {
	case "let*", "letrec":
		return first[1] == candidate
	case "let":
		// Named let: (let loop ((x init) ...) body...)
		return first[1] == candidate || len(first) == 3 && first[1].Type(w.lang) == "symbol" && first[2] == candidate
	}
	return false
}

func schemeListHeadSymbol(w *treeWalk, listNode *gotreesitter.Node) string {
	first := w.firstNamed(listNode, 1)
	if len(first) == 0 || first[0].Type(w.lang) != "symbol" {
		return ""
	}
	return strings.TrimSpace(first[0].Text(w.src))
}
