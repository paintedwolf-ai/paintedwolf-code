package jq

import (
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/tools/native/docedit"
	"github.com/lycaon/lycaon/internal/tools/safecmd"
	"github.com/mikefarah/yq/v4/pkg/yqlib"
)

// Document is a parsed JSON, YAML or TOML text that is edited in place.
type Document struct {
	path   string
	format string
	doc    *docedit.Document
	// unquoted keeps the values of the document out of errors.
	unquoted bool
}

// OpenDocument resolves the format and parses text. path names the file in
// rejections.
func OpenDocument(path, explicitFormat, text string) (*Document, error) {
	normalized := strings.ToLower(strings.TrimSpace(explicitFormat))
	if normalized == "yml" {
		normalized = "yaml"
	}
	format, err := DetectFormat(path, normalized)
	if err != nil {
		return nil, err
	}
	d := &Document{path: path, format: format}
	if format != "auto" {
		if d.doc, err = openAs(format, text); err != nil {
			return nil, d.rejectParse(err)
		}
		return d, nil
	}
	for _, name := range formatsByPriority() {
		if name == "auto" {
			continue
		}
		d.doc, err = openAs(name, text)
		var unsayable *docedit.Unsayable
		if err == nil || errors.As(err, &unsayable) || errors.Is(err, docedit.ErrDepth) {
			d.format = name
			break
		}
	}
	if d.format == "auto" {
		err = errors.New("could not parse document in any supported format")
	}
	if err != nil {
		return nil, d.rejectParse(err)
	}
	return d, nil
}

func openAs(format, text string) (*docedit.Document, error) {
	return documentFormats[format].open(text)
}

// openYAML reads a YAML text with yq's reader; its places follow.
func openYAML(text string) (*docedit.Document, error) {
	nodes, err := decodeYAML(text)
	if err != nil {
		return nil, err
	}
	values := make([]*docedit.Value, len(nodes))
	for i, node := range nodes {
		if values[i], err = CandidateValue(node); err != nil {
			return nil, err
		}
	}
	return docedit.OpenYAML(text, values)
}

// decodeYAML reads every document; an empty text is one document that holds
// null.
func decodeYAML(text string) ([]*yqlib.CandidateNode, error) {
	nodes, err := readYAMLNodes(text)
	if err == nil && len(nodes) == 0 {
		nodes = append(nodes, &yqlib.CandidateNode{Kind: yqlib.ScalarNode, Tag: "!!null"})
	}
	return nodes, err
}

func readYAMLNodes(text string) ([]*yqlib.CandidateNode, error) {
	silenceYqlib()
	found, err := yqlib.ReadDocuments(strings.NewReader(text), yqlib.NewYamlDecoder(yqlib.ConfiguredYamlPreferences))
	if err != nil || found == nil {
		return nil, err
	}
	var nodes []*yqlib.CandidateNode
	for el := found.Front(); el != nil; el = el.Next() {
		if node, ok := el.Value.(*yqlib.CandidateNode); ok && node != nil {
			nodes = append(nodes, node)
		}
	}
	return nodes, nil
}

// Candidates are the documents as yq nodes. Their values, taken before a
// program runs over them, are what its results are compared with.
func (d *Document) Candidates(text string) ([]*yqlib.CandidateNode, []*docedit.Value, error) {
	nodes, err := d.ForeignCandidates(text)
	if err != nil {
		return nil, nil, err
	}
	values := make([]*docedit.Value, len(nodes))
	for i, node := range nodes {
		markOrigins(node)
		if values[i], err = CandidateValue(node); err != nil {
			return nil, nil, d.Reject(err)
		}
	}
	return nodes, values, nil
}

// ForeignCandidates are the documents as yq nodes that say nothing of their
// place, for a program that edits another text.
func (d *Document) ForeignCandidates(text string) ([]*yqlib.CandidateNode, error) {
	var nodes []*yqlib.CandidateNode
	if d.format == "yaml" {
		decoded, err := decodeYAML(text)
		if err != nil {
			return nil, d.Reject(err)
		}
		nodes = decoded
	} else {
		for _, v := range d.doc.Values() {
			nodes = append(nodes, candidate(v))
		}
	}
	for i, node := range nodes {
		node.SetDocument(uint(i))
	}
	return nodes, nil
}

// CandidateValues reads text into the values yq results are compared with.
func (d *Document) CandidateValues(text string) ([]*docedit.Value, error) {
	again, err := openAs(d.format, text)
	if err != nil {
		return nil, err
	}
	return again.Values(), nil
}

// WithoutQuotes makes an error of a program state the types of values and not
// the values, whose cut text no screen would recognize.
func (d *Document) WithoutQuotes() { d.unquoted = true }

// SpellWith sets how an edit spells the texts that have to stay recognizable
// in the file; nil leaves every text to the format.
func (d *Document) SpellWith(quote docedit.Quoter) { d.doc.Quote = quote }

// Respelled is the text of a printed document with every recognizable text in
// the quoter's spelling.
func (d *Document) Respelled() (string, error) {
	text, err := d.doc.Respelled(d.CandidateValues)
	if err != nil {
		return "", d.Reject(err)
	}
	return text, nil
}

// Format returns the resolved source format ("json", "yaml", or "toml").
func (d *Document) Format() string { return d.format }

// DocumentCount returns the number of documents parsed from the source.
func (d *Document) DocumentCount() int { return len(d.doc.Values()) }

// Values returns the document values in source order.
func (d *Document) Values() []*docedit.Value { return d.doc.Values() }

// Reprintable refuses a document that a printer of plain values would strip.
func (d *Document) Reprintable() error {
	if err := d.doc.Unprinted(); err != nil {
		return d.Reject(err)
	}
	return nil
}

// PlainPrintable refuses a document that would lose its comments, too, when
// plain values are printed in its own format.
func (d *Document) PlainPrintable() error {
	if err := d.doc.Commented(); err != nil {
		return d.Reject(err)
	}
	return d.Reprintable()
}

// Edit changes the text where results differ from was; see docedit.
func (d *Document) Edit(query string, was []*docedit.Value, results []docedit.Result, read docedit.Reader) (string, error) {
	inputs := make([]int, len(results))
	for i, r := range results {
		inputs[i] = r.Input
	}
	if err := d.admitResults(query, inputs); err != nil {
		return "", err
	}
	text, err := d.doc.Edit(was, results, read)
	if err != nil {
		return "", d.Reject(err)
	}
	return text, nil
}

// admitResults refuses a program that returned nothing, or several documents
// for the only one. inputs says which document each result came from.
func (d *Document) admitResults(query string, inputs []int) error {
	if len(inputs) == 0 {
		return safecmd.Reject(policycode.JqEditEmpty, map[string]any{"path": d.path, "query": query})
	}
	continued := 0
	for _, input := range inputs {
		if input == 0 {
			continued++
		}
	}
	if d.DocumentCount() == 1 && (continued > 1 || d.format == "json" && len(inputs) > 1) {
		return safecmd.Reject(policycode.JqEditResultCount, map[string]any{"path": d.path, "count": len(inputs)})
	}
	return nil
}

func (d *Document) rejectParse(err error) error {
	var unsayable *docedit.Unsayable
	if errors.As(err, &unsayable) || errors.Is(err, docedit.ErrDepth) {
		return d.Reject(err)
	}
	return safecmd.Reject(policycode.JqParse, map[string]any{"path": d.path, "format": d.format, "detail": err.Error()})
}

// Reject is the refusal of a value or text this document cannot take.
func (d *Document) Reject(err error) error {
	if errors.Is(err, docedit.ErrDepth) {
		return safecmd.Reject(policycode.JqDocumentDepth, map[string]any{"path": d.path, "max_depth": docedit.MaxDepth})
	}
	var unsayable *docedit.Unsayable
	if errors.As(err, &unsayable) {
		data := map[string]any{"path": d.path, "format": d.format, "kind": unsayable.Kind}
		if unsayable.Line > 0 {
			data["line"] = unsayable.Line
		}
		return safecmd.Reject(policycode.JqEditLossy, data)
	}
	return safecmd.Reject(policycode.JqEditEncode, map[string]any{"path": d.path, "format": d.format, "detail": err.Error()})
}
