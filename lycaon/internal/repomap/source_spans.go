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
	sites := newCallTree(langName, lang, tree, src)
	seen := make(map[dedupKey]struct{})
	out := make([]CallReference, 0)
	sites := newCallTree(w, root)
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
		if !sites.isCall(t.Range) {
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
