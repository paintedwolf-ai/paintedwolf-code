package citationmd

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
)

// Token is the citation's canonical body, without brackets. A lone path with no
// coordinate is quoted, because an unquoted one is a citation only when observed;
// a handle's path stays bare, because a quoted string after a handle is an excerpt.
func (c Citation) Token() string {
	var b strings.Builder
	b.WriteString(c.Handle)
	if c.Path != "" {
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		if validBarePath(c.Path) && (c.Line > 0 || c.Handle != "") {
			b.WriteString(c.Path)
		} else {
			b.WriteString(quoted(c.Path))
		}
	}
	if c.Line > 0 {
		b.WriteString(":" + strconv.Itoa(c.Line))
		if c.EndLine > c.Line {
			b.WriteString("-" + strconv.Itoa(c.EndLine))
		}
	}
	if c.ArtifactRef {
		if b.Len() > 0 {
			b.WriteByte(' ')
		}
		b.WriteString("artifact")
		if c.Artifact != "" {
			b.WriteByte(':')
			b.WriteString(c.Artifact)
		}
	}
	if c.Excerpt != "" {
		b.WriteString(" " + quoted(c.Excerpt))
	}
	return b.String()
}

func quoted(s string) string {
	raw, err := json.Marshal(s)
	if err != nil {
		return `""`
	}
	return string(raw)
}

// Narrative is the document's text with every protocol node removed and each
// labelled link reduced to what its label says, whitespace collapsed. A label that
// only repeats its reference says nothing, so every spelling of one citation leaves
// the same text. A repair must leave it unchanged; empty means the document states
// nothing.
func Narrative(doc Document) string {
	rendered := Render(doc, func(o Occurrence) Rendition {
		if o.Kind == KindReaderAddress {
			return Rendition{Text: addressText(*o.Link)}
		}
		if o.Link != nil && o.Link.Form != LinkAutolink && !repeatsReference(o) {
			return Rendition{Text: PlainLabel(*o.Link)}
		}
		return Rendition{}
	})
	return strings.Join(strings.Fields(rendered), " ")
}

// addressText is what a reader address says: where it leads, and its label if that
// says more.
func addressText(link Link) string {
	destination := PlainLabel(Link{Form: LinkAutolink, Label: link.Destination})
	if link.Form == LinkAutolink {
		return destination
	}
	return PlainLabel(link) + " " + destination
}

// SameNarrative reports whether next says what retained says. An address retained
// links may stand in next as code: that takes the link away and changes no word.
func SameNarrative(retained, next Document) bool {
	linked := map[string]NodeKind{}
	for _, o := range retained.Occurrences {
		if o.Kind == KindWebLink || o.Kind == KindReaderAddress {
			linked[o.Link.Destination] = o.Kind
		}
	}
	return Narrative(codeAsLinks(retained, linked)) == Narrative(codeAsLinks(next, linked))
}

// codeAsLinks reads each code span that is exactly a linked address as that link.
func codeAsLinks(doc Document, linked map[string]NodeKind) Document {
	occurrences, parts := slices.Clone(doc.Occurrences), slices.Clone(doc.parts)
	for i, p := range parts {
		if p.kind != partLiteral {
			continue
		}
		address, ok := standaloneCodeBody(doc.Source, p.span)
		if !ok {
			continue
		}
		destination := bareLinkDestination(address)
		kind, ok := linked[destination]
		if !ok {
			continue
		}
		link := &Link{Form: LinkAutolink, Label: address, LabelSpan: p.span, Destination: destination}
		parts[i] = part{kind: partLink, span: p.span, first: len(occurrences), count: 1, link: link}
		occurrences = append(occurrences, Occurrence{Index: len(occurrences), Kind: kind, Span: p.span, Node: p.span, Token: address, Link: link})
	}
	doc.Occurrences, doc.parts = occurrences, parts
	return doc
}

// RetargetLink is a link occurrence's source with a new destination and its label
// kept.
func RetargetLink(doc Document, o Occurrence, destination string) string {
	if o.Link == nil || o.Link.Form == LinkAutolink {
		return "<" + destination + ">"
	}
	span := o.Link.LabelSpan
	if strings.ContainsAny(destination, " ()\t") {
		destination = "<" + destination + ">"
	}
	return "[" + doc.Source[span.Start:span.End] + "](" + destination + ")"
}

// RetargetWorkspaceLink is a workspace link's source pointing at a new path and
// coordinates, its label kept.
func RetargetWorkspaceLink(doc Document, o Occurrence, c Citation) string {
	if repeatsReference(o) {
		return "[" + c.Token() + "]"
	}
	fragment := ""
	if c.Line > 0 {
		fragment = "#L" + strconv.Itoa(c.Line)
		if c.EndLine > c.Line {
			fragment += "-L" + strconv.Itoa(c.EndLine)
		}
	}
	return RetargetLink(doc, o, fileDestination(c.Path, fragment))
}

// LabelWithCitation is a workspace link's label as text, followed by a citation: a
// handle names no destination for the link to keep.
func LabelWithCitation(doc Document, o Occurrence, c Citation) string {
	if repeatsReference(o) {
		return "[" + c.Token() + "]"
	}
	span := o.Link.LabelSpan
	return doc.Source[span.Start:span.End] + " [" + c.Token() + "]"
}

// coordinateLabel returns the path of a label that is only a coordinate, as in
// `[a.go:9](a.go#L9)`. Such a label repeats the reference rather than saying anything,
// so it must not outlive the coordinate as text the reader takes for a checked line.
func coordinateLabel(o Occurrence) (string, bool) {
	path, start, _, ok := splitCoordinate(labelPath(*o.Link))
	named := o.Citation != nil && path == o.Citation.Path
	return path, ok && start != "" && (named || validBarePath(path))
}

// repeatsReference reports a workspace link whose label is its coordinate or its
// path, as in `[a.go](a.go)`.
func repeatsReference(o Occurrence) bool {
	if o.Kind != KindWorkspaceLink || o.Link == nil || o.Citation == nil {
		return false
	}
	if _, ok := coordinateLabel(o); ok {
		return true
	}
	return labelPath(*o.Link) == o.Citation.Path
}

// labelPath is a label's text read as a path: code marks off and Markdown escapes
// undone.
func labelPath(link Link) string {
	return labelEscape.ReplaceAllString(strings.Trim(link.Label, "`"), "$1")
}

// RejectedLabel is what a link the evidence did not support presents: its label, with
// a coordinate nothing verified taken off.
func RejectedLabel(o Occurrence) string {
	if path, ok := coordinateLabel(o); ok {
		return PlainLabel(Link{Form: o.Link.Form, Label: escapeLabel(path)})
	}
	return PlainLabel(*o.Link)
}

// linkGoesNowhere reports a scheme the frontend cannot follow. Web and source links
// are occurrences, file: opens a project path, and mailto: and tel: open their
// applications. A click on any other scheme does nothing, so the label is all it has.
func linkGoesNowhere(destination string) bool {
	scheme := anyScheme.FindString(destination)
	switch strings.ToLower(scheme) {
	case "", "file:", "mailto:", "tel:", "http:", "https:", "source:":
		return false
	}
	return true
}

// ZoneText is a zone's source text.
func (d Document) ZoneText(z Zone) string { return d.Source[z.Span.Start:z.Span.End] }
