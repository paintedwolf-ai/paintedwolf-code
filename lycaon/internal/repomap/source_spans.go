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
		if langName == "scheme" && tree != nil && lang != nil && isSchemeNonCallList(lang, tree.RootNode(), src, t.Range.StartByte, t.Range.EndByte) {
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

// isSchemeNonCallList reports whether the Scheme list spanning [startByte, endByte)
// sits inside quoted data or a declaration/binding header rather than an
// executable call position.
func isSchemeNonCallList(lang *gotreesitter.Language, root *gotreesitter.Node, src []byte, startByte, endByte uint32) bool {
	node := findNodeByByteSpan(root, startByte, endByte)
	if node == nil {
		return false
	}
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
			head := schemeListHeadSymbol(lang, curr, src)
			if head == "quote" {
				return true
			}
			// Check whether prev is the signature/parameter/bindings list (2nd named child).
			if curr.NamedChildCount() >= 2 && curr.NamedChild(1) == prev {
				switch head {
				case "define", "define-syntax", "lambda", "let", "let*", "letrec":
					return true
				}
			}
			// A binding pair (name expr) directly inside (let ((name expr) ...) body...) is not a call.
			if gp := curr.Parent(); gp != nil && gp.Type(lang) == "list" && gp.NamedChildCount() >= 2 && gp.NamedChild(1) == curr {
				gpHead := schemeListHeadSymbol(lang, gp, src)
				if gpHead == "let" || gpHead == "let*" || gpHead == "letrec" {
					if prev == node {
						return true
					}
				}
			}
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
