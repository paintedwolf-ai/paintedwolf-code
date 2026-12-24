package jq

import (
	"fmt"
	"io"

	"github.com/mikefarah/yq/v4/pkg/yqlib"
)

// maximumDocumentValues bounds how many values a document may hold. A parsed
// value takes a few hundred bytes however short its text is, so a bound on the
// text alone allows many times that in memory.
const maximumDocumentValues = 1_000_000

// maximumResolvedBytes bounds the text a document has once its aliases are
// replaced by what they name.
const maximumResolvedBytes = 64 << 20

var (
	errDocumentValues   = fmt.Errorf("the document holds more than %d values", maximumDocumentValues)
	errDocumentResolved = fmt.Errorf("the document's aliases resolve to more than %d values or %d bytes", maximumDocumentValues, maximumResolvedBytes)
)

// DocumentBound reads a structured document and refuses it once its
// delimiters allow for more values than a document may hold, before a parser
// has built them.
type DocumentBound struct {
	source io.Reader
	// flow reports a YAML or JSON document, in which a colon or dash separates
	// values only next to a space or a quote.
	flow           bool
	before, last   byte
	values, refuse int64
}

// NewDocumentBound bounds source, whose format is a yq input format name.
func NewDocumentBound(source io.Reader, format string) *DocumentBound {
	b := &DocumentBound{source: source, refuse: maximumDocumentValues}
	switch format {
	case "yaml", "yml", "y", "json", "j", "kyaml", "ky":
		b.flow = true
	}
	return b
}

// Next starts another document of the same stream; the one before is gone.
func (b *DocumentBound) Next() { b.values = 0 }

// Continue reads another source into the same count.
func (b *DocumentBound) Continue(source io.Reader) { b.source, b.before, b.last = source, 0, 0 }

func (b *DocumentBound) Read(p []byte) (int, error) {
	n, err := b.source.Read(p)
	for _, c := range p[:n] {
		if b.separates(c) {
			b.values += 2 // a key and its value
		}
		b.before, b.last = b.last, c
	}
	if b.values > b.refuse {
		return 0, errDocumentValues
	}
	return n, err
}

func (b *DocumentBound) separates(c byte) bool {
	space := c == ' ' || c == '\t' || c == '\n' || c == '\r'
	switch {
	case c == ',' || c == '[' || c == '{':
		return true
	case !b.flow:
		return c == ':' || c == '=' || c == '.' || c == '<' || c == '\t' || c == '\n'
	case b.last == ':':
		return space || b.before == '"' || b.before == '\''
	default:
		return space && (b.last == '-' || b.last == '?')
	}
}

// resolution adds up a document as it reads with its aliases replaced.
type resolution struct{ values, bytes int64 }

func (r *resolution) add(n *yqlib.CandidateNode, depth int) error {
	if n == nil {
		return nil
	}
	if depth > maxDocumentDepth {
		return errDocumentDepthExceeded
	}
	r.values++
	r.bytes += int64(len(n.Value))
	if r.values > maximumDocumentValues || r.bytes > maximumResolvedBytes {
		return errDocumentResolved
	}
	if n.Kind == yqlib.AliasNode {
		return r.add(n.Alias, depth)
	}
	for _, child := range n.Content {
		if err := r.add(child, depth+1); err != nil {
			return err
		}
	}
	return nil
}
