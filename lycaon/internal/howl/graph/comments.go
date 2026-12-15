package graph

import (
	"cmp"
	"slices"
	"strings"
)

// Only classify substitutions inside existing line comments. Preserve
// whitespace, punctuation, literal text and the exact statement boundaries.
func commentEdit(old, next binding) (CommentSpan, bool) {
	a, b := old.doc, next.doc
	if a == nil || b == nil || a.malformed || b.malformed || a.file.Lang != b.file.Lang || !has("go python", a.file.Lang) {
		return CommentSpan{}, false
	}
	ax, bx := a.nodes[old.index], b.nodes[next.index]
	if old.index == 0 {
		ax.Start, ax.End = 0, len(a.text)
	}
	if next.index == 0 {
		bx.Start, bx.End = 0, len(b.text)
	}
	position := func(c CommentSpan, start int) int { return cmp.Compare(c.Start, start) }
	i, _ := slices.BinarySearchFunc(a.comments, ax.Start, position)
	j, _ := slices.BinarySearchFunc(b.comments, bx.Start, position)
	var first CommentSpan
	for i < len(a.comments) && a.comments[i].Start < ax.End {
		if j >= len(b.comments) {
			return CommentSpan{}, false
		}
		x, y := a.comments[i], b.comments[j]
		if x.End > ax.End || y.Start >= bx.End || y.End > bx.End || a.text[ax.Start:x.Start] != b.text[bx.Start:y.Start] {
			return CommentSpan{}, false
		}
		if a.text[x.Start:x.End] != b.text[y.Start:y.End] {
			if !a.prose(x) || !b.prose(y) {
				return CommentSpan{}, false
			}
			if first.Line == 0 {
				first = y
			}
		}
		ax.Start, bx.Start = x.End, y.End
		i++
		j++
	}
	if first.Line == 0 || j < len(b.comments) && b.comments[j].Start < bx.End || a.text[ax.Start:ax.End] != b.text[bx.Start:bx.End] {
		return CommentSpan{}, false
	}
	return first, true
}

func (d *document) prose(c CommentSpan) bool {
	raw := d.text[c.Start:c.End]
	prefix := "# "
	if d.file.Lang == "go" {
		if d.specialComments {
			return false
		}
		prefix = "// "
	}
	if !strings.HasPrefix(raw, prefix) || len(raw) > 512 {
		return false
	}
	body := raw[len(prefix):]
	for _, r := range body {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r == ' ' || r == '.' || r == ',') {
			return false
		}
	}
	words := strings.Fields(strings.ToLower(body))
	if len(words) < 2 {
		return false
	}
	for _, word := range words {
		if has("go line build cgo export generated embed nolint lint pragma pylint noqa type coding encoding doctest fmt isort ruff pyright mypy coverage nosec output ignore skip warning", strings.Trim(word, ".,")) {
			return false
		}
	}
	return true
}
