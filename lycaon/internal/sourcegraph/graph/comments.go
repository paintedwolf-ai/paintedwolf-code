package graph

import (
	"cmp"
	"go/build/constraint"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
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
			if !(commentReader{a.unit}).documentationComment(x) || !(commentReader{b.unit}).documentationComment(y) {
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

// commentReader tells what the comments of a file are for: documentation, or
// an instruction to a tool that an edit has to leave alone.
type commentReader struct{ *unit }

func (u commentReader) documentationComment(c CommentSpan) bool {
	switch u.file.Lang {
	case "go":
		return u.goDocumentationComment(c)
	case "python":
		return u.pythonDocumentationComment(c)
	default:
		return false
	}
}

func (u commentReader) goDocumentationComment(c CommentSpan) bool {
	raw := strings.TrimSuffix(u.text[c.Start:c.End], "\r")
	if !strings.HasPrefix(raw, "//") {
		return false
	}
	// Go build constraints (//go:build and legacy // +build with space or tab).
	if (constraint.IsGoBuild(raw) || constraint.IsPlusBuild(raw)) && u.beforeFirstNode(c) {
		return false
	}
	// Go compiler and tool directives (//go:embed, //line, //export, //nolint)
	// and unknown compact forms have no space after //.
	if len(raw) > 2 && raw[2] != ' ' && raw[2] != '\t' {
		return false
	}
	body := strings.TrimSpace(raw[2:])
	if isStructuredDirectiveToken(body) {
		return false
	}
	if c.Column == 1 && u.beforeFirstNode(c) && isGoGeneratedDirective(raw) {
		return false
	}
	if isGoExampleOutput(body) {
		return false
	}
	if u.attachedToCgoImport(c) || u.inGoExampleFunc(c) {
		return false
	}
	return true
}

// isStructuredDirectiveToken matches compact tool:directive tokens (an ASCII
// identifier immediately followed by ':' and a non-whitespace character, e.g.
// "custom:directive" or "nolint:all") without rejecting ordinary prose like
// "Note: explain the value." where whitespace follows the colon.
func isStructuredDirectiveToken(body string) bool {
	if body == "" {
		return false
	}
	colon := strings.IndexByte(body, ':')
	if colon <= 0 || colon+1 >= len(body) {
		return false
	}
	if body[colon+1] == ' ' || body[colon+1] == '\t' {
		return false
	}
	first := body[0]
	if !(first >= 'a' && first <= 'z' || first >= 'A' && first <= 'Z') {
		return false
	}
	for i := 1; i < colon; i++ {
		b := body[i]
		if !(b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_' || b == '-' || b == '.') {
			return false
		}
	}
	return true
}

func isGoExampleOutput(body string) bool {
	lower := strings.ToLower(body)
	return strings.HasPrefix(lower, "output:") || strings.HasPrefix(lower, "unordered output:")
}

func (u commentReader) attachedToCgoImport(target CommentSpan) bool {
	for i := range u.nodes {
		if u.nodes[i].Kind != "import_spec" {
			continue
		}
		if u.name(u.field(i, "path")) != "C" {
			continue
		}
		anchor := u.nodes[i].Start
		if decl := u.ancestor(i, "import_declaration"); decl > 0 {
			anchor = u.nodes[decl].Start
		}
		if u.commentAttachedBefore(target, anchor) {
			return true
		}
	}
	return false
}

// commentAttachedBefore reports whether target lies in the contiguous comment
// group immediately preceding anchor with no intervening blank line or syntax.
func (u commentReader) commentAttachedBefore(target CommentSpan, anchor int) bool {
	if target.End > anchor {
		return false
	}
	pos, _ := slices.BinarySearchFunc(u.comments, anchor, func(c CommentSpan, start int) int {
		return cmp.Compare(c.Start, start)
	})
	nextStart := anchor
	for k := pos - 1; k >= 0; k-- {
		c := u.comments[k]
		if !singleLineGap(u.text[c.End:nextStart]) {
			return false
		}
		if c.Start == target.Start && c.End == target.End {
			return true
		}
		nextStart = c.Start
	}
	return false
}

func singleLineGap(gap string) bool {
	newlines := 0
	for i := 0; i < len(gap); i++ {
		switch gap[i] {
		case ' ', '\t', '\r':
		case '\n':
			newlines++
			if newlines > 1 {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func (u commentReader) inGoExampleFunc(c CommentSpan) bool {
	for i := u.first[0]; i != 0; i = u.next[i] {
		n := u.nodes[i]
		if n.Kind != "function_declaration" || c.Start < n.Start || c.End > n.End {
			continue
		}
		name := u.raw(u.declarationName(i))
		if isGoExampleName(name) {
			return true
		}
	}
	return false
}

func isGoExampleName(name string) bool {
	if name == "Example" {
		return true
	}
	rest, ok := strings.CutPrefix(name, "Example")
	if !ok || rest == "" {
		return false
	}
	r, _ := utf8.DecodeRuneInString(rest)
	return !unicode.IsLower(r)
}

func (u commentReader) pythonDocumentationComment(c CommentSpan) bool {
	raw := strings.TrimSuffix(u.text[c.Start:c.End], "\r")
	if !strings.HasPrefix(raw, "#") {
		return false
	}
	if c.Line == 1 && c.Column == 1 && strings.HasPrefix(raw, "#!") {
		return false
	}
	if c.Line <= 2 && isPythonEncodingComment(raw) {
		return false
	}
	if c.Column == 1 && u.beforeFirstNode(c) && isPythonGeneratedDirective(raw) {
		return false
	}
	// Compact non-space directive forms (e.g. #noqa, #pragma:..., #type:ignore)
	// stay conservative; repeated # comment bars remain prose.
	if len(raw) > 1 && raw[1] != ' ' && raw[1] != '\t' && raw[1] != '#' {
		return false
	}
	body := strings.TrimSpace(strings.TrimLeft(raw, "#"))
	if isStructuredDirectiveToken(body) {
		return false
	}
	return !isPythonSemanticComment(body)
}

func isPythonSemanticComment(body string) bool {
	if strings.HasPrefix(body, ">>>") {
		return true
	}
	lower := strings.ToLower(body)
	for _, prefix := range []string{
		"type:", "pragma:", "pylint:", "mypy:", "pyright:", "ruff:",
		"fmt:", "isort:", "doctest:", "coverage:", "@generated",
	} {
		if strings.HasPrefix(lower, prefix) {
			return true
		}
	}
	for _, token := range []string{"noqa", "nosec"} {
		if lower == token || strings.HasPrefix(lower, token+":") || strings.HasPrefix(lower, token+" ") {
			return true
		}
	}
	return false
}

// isPythonEncodingComment matches PEP 263: coding[:=][ \t]*[-_.a-zA-Z0-9]+
func isPythonEncodingComment(raw string) bool {
	for idx := 0; idx < len(raw); {
		pos := strings.Index(raw[idx:], "coding")
		if pos < 0 {
			return false
		}
		j := idx + pos + len("coding")
		if j < len(raw) && (raw[j] == ':' || raw[j] == '=') {
			j++
			for j < len(raw) && (raw[j] == ' ' || raw[j] == '\t') {
				j++
			}
			if j < len(raw) && isPEP263Char(raw[j]) {
				return true
			}
		}
		idx += pos + len("coding")
	}
	return false
}

func isPEP263Char(b byte) bool {
	return b == '-' || b == '_' || b == '.' || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

func (u commentReader) hasGeneratorDirective() bool {
	if u.malformed {
		return false
	}
	for _, c := range u.comments {
		if !u.beforeFirstNode(c) {
			break
		}
		if c.Column != 1 {
			continue
		}
		raw := u.text[c.Start:c.End]
		switch u.file.Lang {
		case "go":
			if isGoGeneratedDirective(raw) {
				return true
			}
		case "python":
			if isPythonGeneratedDirective(raw) {
				return true
			}
		}
	}
	return false
}

func (u commentReader) beforeFirstNode(c CommentSpan) bool {
	if first := u.first[0]; first > 0 {
		return c.End <= u.nodes[first].Start
	}
	return true
}

func isGoGeneratedDirective(raw string) bool {
	raw = strings.TrimSuffix(raw, "\r")
	rest, ok := strings.CutPrefix(raw, "// Code generated ")
	if !ok {
		return false
	}
	return rest == "DO NOT EDIT." || strings.HasSuffix(rest, " DO NOT EDIT.")
}

func isPythonGeneratedDirective(raw string) bool {
	raw = strings.TrimSuffix(raw, "\r")
	body, ok := strings.CutPrefix(raw, "#")
	if !ok {
		return false
	}
	body = strings.TrimSpace(body)
	return body == "@generated" || strings.HasPrefix(body, "@generated ") || strings.HasPrefix(body, "@generated:")
}
