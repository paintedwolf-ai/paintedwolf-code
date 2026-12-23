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
	if a == nil || b == nil || a.unit.malformed || b.unit.malformed || a.unit.file.Lang != b.unit.file.Lang || !has("go python", a.unit.file.Lang) {
		return CommentSpan{}, false
	}
	ax, bx := a.unit.nodes[old.index], b.unit.nodes[next.index]
	if old.index == 0 {
		ax.Start, ax.End = 0, len(a.unit.text)
	}
	if next.index == 0 {
		bx.Start, bx.End = 0, len(b.unit.text)
	}
	position := func(c CommentSpan, start int) int { return cmp.Compare(c.Start, start) }
	i, _ := slices.BinarySearchFunc(a.unit.comments, ax.Start, position)
	j, _ := slices.BinarySearchFunc(b.unit.comments, bx.Start, position)
	var first CommentSpan
	for i < len(a.unit.comments) && a.unit.comments[i].Start < ax.End {
		if j >= len(b.unit.comments) {
			return CommentSpan{}, false
		}
		x, y := a.unit.comments[i], b.unit.comments[j]
		if x.End > ax.End || y.Start >= bx.End || y.End > bx.End || a.unit.text[ax.Start:x.Start] != b.unit.text[bx.Start:y.Start] {
			return CommentSpan{}, false
		}
		if a.unit.text[x.Start:x.End] != b.unit.text[y.Start:y.End] {
			if !a.unit.prose(x) || !b.unit.prose(y) {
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
	if first.Line == 0 || j < len(b.unit.comments) && b.unit.comments[j].Start < bx.End || a.unit.text[ax.Start:ax.End] != b.unit.text[bx.Start:bx.End] {
		return CommentSpan{}, false
	}
	return first, true
}

func (u *unit) prose(c CommentSpan) bool {
	raw := u.text[c.Start:c.End]
	prefix := "# "
	if u.file.Lang == "go" {
		if u.specialComments {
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
