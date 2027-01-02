package docedit

import (
	"errors"
	"fmt"
	"strings"
)

// MaxDepth bounds nesting in a document that is read for editing.
const MaxDepth = 32

// ErrDepth reports a document nested deeper than MaxDepth.
var ErrDepth = errors.New("document depth exceeded")

// Unsayable reports something the program asked for, or the source holds, that
// the edited text cannot state. Nothing may be written.
type Unsayable struct {
	Kind string
	Line int
}

func (e *Unsayable) Error() string {
	return fmt.Sprintf("the edited text cannot state a %s (line %d)", e.Kind, e.Line)
}

// Unrepresentable reports a result the format has no spelling for.
type Unrepresentable struct{ Detail string }

func (e *Unrepresentable) Error() string { return e.Detail }

type shape uint8

const (
	scalarShape shape = iota
	// flowShape is a bracketed collection with separators.
	flowShape
	// blockShape is a YAML collection laid out by lines and indentation.
	blockShape
	// opaqueShape is a collection whose parts have no ranges of their own.
	opaqueShape
)

// place is where one value stands in the text.
type place struct {
	shape shape
	kind  Kind
	// start and end bound the value with its properties. A block collection
	// starts at its first entry and ends with its last one.
	start, end int
	// body is where the value begins after its tag and anchor.
	body int
	// propsFrom and propsTo bound a block collection's tag and anchor, which
	// stand before start.
	propsFrom, propsTo int
	entries            []entry
}

// entry is one element or member of a collection.
type entry struct {
	// head is where the comment lines attached above the entry begin.
	head int
	// from is the key's or dash's first byte, mark the byte after the colon,
	// equals sign or dash, and to the end of all that belongs to the entry.
	from, mark, to int
	keyEnd         int
	// explicit is a YAML "? key" entry, which is only ever copied.
	explicit bool
	value    *place
}

// source is a text and the line endings it uses.
type source struct {
	text    string
	newline string
}

func newSource(text string) source {
	newline := "\n"
	if i := strings.IndexByte(text, '\n'); i > 0 && text[i-1] == '\r' {
		newline = "\r\n"
	}
	return source{text: text, newline: newline}
}

func (s source) line(offset int) int { return strings.Count(s.text[:offset], "\n") + 1 }

func (s source) lineStart(offset int) int {
	return strings.LastIndexByte(s.text[:offset], '\n') + 1
}

// lineEnd is the offset of the line break that ends offset's line.
func (s source) lineEnd(offset int) int {
	end := len(s.text)
	if i := strings.IndexByte(s.text[offset:], '\n'); i >= 0 {
		end = offset + i
		if end > offset && s.text[end-1] == '\r' {
			end--
		}
	}
	return end
}

// nextLine is the first offset after the line break at or after offset.
func (s source) nextLine(offset int) int {
	if i := strings.IndexByte(s.text[offset:], '\n'); i >= 0 {
		return offset + i + 1
	}
	return len(s.text)
}

// indentation is the white space offset's line starts with, and whether
// nothing else stands before offset.
func (s source) indentation(offset int) (string, bool) {
	lead := s.text[s.lineStart(offset):offset]
	blank := strings.TrimLeft(lead, " \t")
	return lead[:len(lead)-len(blank)], blank == ""
}

// attached is where the comment lines directly above offset's line begin, down
// to floor. Only lines indented like offset belong to it.
func (s source) attached(offset, floor int) int {
	lead, first := s.indentation(offset)
	if !first {
		return offset
	}
	head := offset
	for at := s.lineStart(offset); at > floor; {
		above := s.lineStart(at - 1)
		if above < floor || !strings.HasPrefix(s.text[above:at], lead+"#") {
			break
		}
		head, at = above+len(lead), above
	}
	return head
}
