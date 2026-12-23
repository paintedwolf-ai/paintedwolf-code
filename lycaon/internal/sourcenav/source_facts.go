package sourcenav

import (
	"bytes"
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"unicode/utf8"
)

// GeneratedStatus distinguishes an authoritative, language-defined generated
// source declaration from unknown status.
type GeneratedStatus uint8

const (
	// GeneratedUnknown indicates no authoritative generated-source declaration
	// was observed (either hand-written or a language without an exact
	// language-defined declaration).
	GeneratedUnknown GeneratedStatus = iota
	// GeneratedDeclared indicates an exact, language-defined generated-source
	// declaration was verified in actual parsed comments.
	GeneratedDeclared
)

// CompleteDeliveredLineInterval maps an exact byte span [startByte, endByte)
// inside captured to the 1-based inclusive range of complete lines delivered.
// Partial leading or trailing lines are excluded. When the span crosses a UTF-8
// rune boundary, is out of range, or contains zero complete lines, clipped is
// reported true.
func CompleteDeliveredLineInterval(captured []byte, startByte, endByte int64) (firstLine, lastLine int, clipped bool) {
	if startByte < 0 || endByte <= startByte || endByte > int64(len(captured)) {
		return 0, 0, true
	}
	start, end := int(startByte), int(endByte)
	if start > 0 && !utf8.RuneStart(captured[start]) {
		return 0, 0, true
	}
	if end < len(captured) && !utf8.RuneStart(captured[end]) {
		return 0, 0, true
	}

	startLine := 1 + bytes.Count(captured[:start], []byte{'\n'})
	span := captured[start:end]
	endLine := startLine + bytes.Count(span, []byte{'\n'})
	if span[len(span)-1] == '\n' {
		endLine--
	}

	first := startLine
	if start > 0 && captured[start-1] != '\n' {
		first++
	}
	last := endLine
	if captured[end-1] != '\n' && !endsLine(captured[end:]) {
		last--
	}
	if first < 1 || last < first {
		return 0, 0, true
	}
	return first, last, false
}

// endsLine reports whether the text after a span starts with the end of the
// span's last line.
func endsLine(rest []byte) bool {
	return len(rest) == 0 || rest[0] == '\n' || bytes.HasPrefix(rest, []byte("\r\n"))
}

// DetectGeneratedSource checks exact, language-defined generated-code
// declarations in actual parsed comments. Languages without an authoritative
// language-defined declaration return GeneratedUnknown rather than guessing
// from prose or path names.
func DetectGeneratedSource(lang string, content []byte) GeneratedStatus {
	if len(content) == 0 || !strings.EqualFold(strings.TrimSpace(lang), "go") {
		return GeneratedUnknown
	}
	fset := token.NewFileSet()
	parsed, err := parser.ParseFile(fset, "", content, parser.PackageClauseOnly|parser.ParseComments)
	if err != nil || parsed == nil {
		return GeneratedUnknown
	}
	if ast.IsGenerated(parsed) {
		return GeneratedDeclared
	}
	return GeneratedUnknown
}
