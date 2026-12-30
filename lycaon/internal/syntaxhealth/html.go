package syntaxhealth

import (
	"bytes"
	"context"
)

// correctedHTML rewrites two things that a page may hold and the grammar does
// not read: a processing instruction, at which it would end the page, and an &
// that stands for itself. Comments, scripts and styles stay as they are.
func correctedHTML(ctx context.Context, src []byte) []byte {
	out := bytes.Clone(src)
	inTag := false
	for i := 0; i < len(out) && ctx.Err() == nil; i++ {
		rest := out[i:]
		switch {
		case out[i] == '>':
			inTag = false
		case out[i] == '&' && !inTag && !startsReference(rest):
			out[i] = 'x'
		case out[i] != '<' || len(rest) < 2:
		case rest[1] == '?' || bytes.HasPrefix(rest, []byte("<!--")) || rawHTML(rest) != nil:
			end := closedHTML(rest)
			if end == 0 {
				return out
			}
			if rest[1] == '?' {
				blankPreservingNewlines(rest[:end])
			}
			i += end - 1
			inTag = inTag && rest[1] == '?'
		default:
			inTag = rest[1] == '/' || isCSSIdentStart(rest[1])
		}
	}
	return out
}

// startsReference reports whether the & that starts text is the start of a
// character reference. Any other stands for itself.
func startsReference(text []byte) bool {
	if len(text) > 2 && text[1] == '#' {
		if text[2] == 'x' || text[2] == 'X' {
			return len(text) > 3 && isHexDigit(text[3])
		}
		return '0' <= text[2] && text[2] <= '9'
	}
	return len(text) > 1 && ('a' <= text[1]|0x20 && text[1]|0x20 <= 'z')
}

func isHexDigit(b byte) bool {
	return '0' <= b && b <= '9' || 'a' <= b|0x20 && b|0x20 <= 'f'
}

// closedHTML is the length of the instruction, comment or raw element at the
// start of text, or 0 when nothing closes it, and then it holds all the rest.
func closedHTML(text []byte) int {
	closing := []byte("-->")
	if raw := rawHTML(text); raw != nil {
		return max(0, indexFold(text, append([]byte("</"), raw...)))
	}
	if text[1] == '?' {
		closing = []byte(">")
		// Code can have a > before its end.
		if bytes.HasPrefix(text, []byte("<?=")) || bytes.HasPrefix(text, []byte("<?php")) || len(text) > 2 && htmlSpace(text[2]) {
			closing = []byte("?>")
		}
	}
	at := bytes.Index(text, closing)
	if at < 0 {
		return 0
	}
	return at + len(closing)
}

// rawHTML names the element that starts text, if its content is not markup.
func rawHTML(text []byte) []byte {
	for _, name := range [][]byte{[]byte("script"), []byte("style")} {
		end := 1 + len(name)
		if len(text) > end && bytes.EqualFold(text[1:end], name) && (htmlSpace(text[end]) || text[end] == '>' || text[end] == '/') {
			return name
		}
	}
	return nil
}

func indexFold(text, part []byte) int {
	for at := 0; at+len(part) <= len(text); at++ {
		if text[at] == part[0] && bytes.EqualFold(text[at:at+len(part)], part) {
			return at
		}
	}
	return -1
}

func htmlSpace(b byte) bool {
	switch b {
	case ' ', '\t', '\n', '\f', '\r':
		return true
	}
	return false
}
