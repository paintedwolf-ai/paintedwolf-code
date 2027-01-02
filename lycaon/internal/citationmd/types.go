// Package citationmd parses the inline citation grammar of agent Markdown:
// typed occurrences with source spans, literal zones, and explicit issues. It
// knows syntax only. Evidence resolution belongs to its callers.
package citationmd

import (
	"regexp"
)

var (
	handleKind = regexp.MustCompile(`^[a-z_]+$`)
	// hostIdentifier is the snake_case shape the host gives its kinds and tools.
	// Prose references such as `pr#123` or `section#intro` never take it.
	hostIdentifier = regexp.MustCompile(`^[a-z][a-z0-9]*(?:_[a-z0-9]+)+$`)
)

const (
	// MaxInlineProtocolNodeBytes bounds one custom node, delimiters included.
	MaxInlineProtocolNodeBytes = 4096
	// MaxSourceBytes bounds one parsed document.
	MaxSourceBytes = 2 << 20
	// MaxOccurrences bounds the occurrences one document may record.
	MaxOccurrences = 1024
	// MaxLineNumber is the largest line a coordinate may name.
	MaxLineNumber = 1_000_000_000
	// maxIssueTokenBytes bounds the source text an issue carries.
	maxIssueTokenBytes = 256
)

// Options configures one parse or projection.
type Options struct {
	// KnownPath reports whether a bare path with no coordinate matches a path
	// observed in the current window. Nil means none matches.
	KnownPath func(name string) bool
	// KnownHandleKind reports whether a handle's kind is registered, so that
	// `[read#3]` is a citation and `[pr#123]` is prose. Nil accepts any kind the
	// handle grammar allows.
	KnownHandleKind func(kind string) bool
	// KindNamesNoFile reports whether a kind's records never name a file, so that one
	// word after such a handle is a remark. Nil means any record may name one.
	KindNamesNoFile func(kind string) bool
	// SourceRoot maps a source:// root id to the prefix its workspace paths
	// carry, such as `@label/`. Nil means one root. An unknown id leaves the
	// source URL as the path, which no observation matches.
	SourceRoot func(rootID string) (prefix string, ok bool)
	// CanonicalPath spells a citation's written path as the evidence does. Nil keeps
	// it as written.
	CanonicalPath func(string) string
	// CodeCitation reports whether the evidence supports a citation written as a
	// standalone code span. Nil, or false, leaves the span literal code.
	CodeCitation func(Citation) bool
	// ReaderAddress reports whether a web destination is somewhere for the reader to
	// go rather than a source. Nil means every web destination is a source.
	ReaderAddress func(destination string) bool
	// MaxSourceBytes and MaxOccurrences override the declared budgets.
	MaxSourceBytes int
	MaxOccurrences int
}

func (o Options) known(name string) bool { return o.KnownPath != nil && o.KnownPath(name) }

func (o Options) namesNoFile(kind string) bool {
	return o.KindNamesNoFile != nil && o.KindNamesNoFile(kind)
}

// claimsHandle reports whether the name before `#` claims the handle namespace:
// a registered kind, or any name in the host's identifier shape, so that an
// invented tag such as `[pack_board#compact]` is a citation attempt.
func (o Options) claimsHandle(kind string) bool {
	if hostIdentifier.MatchString(kind) {
		return true
	}
	return handleKind.MatchString(kind) && (o.KnownHandleKind == nil || o.KnownHandleKind(kind))
}

func (o Options) sourceBudget() int {
	if o.MaxSourceBytes > 0 {
		return o.MaxSourceBytes
	}
	return MaxSourceBytes
}

func (o Options) occurrenceBudget() int {
	if o.MaxOccurrences > 0 {
		return o.MaxOccurrences
	}
	return MaxOccurrences
}

// Span is a half-open byte range of the source.
type Span struct {
	Start int
	End   int
}

// NodeKind classifies one occurrence.
type NodeKind string

const (
	KindCitation NodeKind = "citation"
	KindWebLink  NodeKind = "web_link"
	// KindReaderAddress is a web link that cites nothing. See Options.ReaderAddress.
	KindReaderAddress NodeKind = "reader_address"
	KindWorkspaceLink NodeKind = "workspace_link"
	KindArtifact      NodeKind = "artifact"
	KindRepair        NodeKind = "repair"
)

// Citation is a typed evidence reference. EndLine is zero for a single line or
// no line; a one-line range normalizes to zero.
type Citation struct {
	Handle  string
	Path    string
	Line    int
	EndLine int
	Excerpt string
	// ArtifactRef is true when a handle citation also names a product of that
	// call, as in `[command#31 artifact:<id>]`, `[command#31 artifact <id>]`, or
	// `[command#31 artifact]`. Artifact holds the explicit full or shortened id
	// when written, and is empty for bare `artifact`.
	Artifact    string
	ArtifactRef bool
}

// LinkForm is the Markdown syntax that produced a link.
type LinkForm string

const (
	LinkInline    LinkForm = "inline"
	LinkReference LinkForm = "reference"
	LinkAutolink  LinkForm = "autolink"
)

// Link is a standard Markdown link or a bare URL that renders as one. Destination
// is the resolved destination, for a reference link the one its definition names.
type Link struct {
	Form        LinkForm
	Label       string
	LabelSpan   Span
	Destination string
}

// Repair is a parsed `[cite: c1 => value]` directive. Whether it applies is the
// caller's decision. Exactly one of Citation and URL is set.
type Repair struct {
	Target   string
	Citation *Citation
	URL      string
}

// Occurrence is one protocol reference in document order. Members of a group
// or artifact list are separate occurrences sharing Node.
type Occurrence struct {
	Index    int
	Kind     NodeKind
	Span     Span
	Node     Span
	Token    string
	Citation *Citation
	// Before and Words are remarks written on either side of the reference inside its
	// bracket. They are the author's text, outside Span, and present whatever becomes
	// of the citation.
	Before   string
	Words    string
	Link     *Link
	Artifact string
	Repair   *Repair
	// InlineCode marks a citation read from a code span. It presents as a citation
	// only when accepted; otherwise its bytes stay, as any other code does.
	InlineCode bool
}

// IssueCode names a structured grammar defect.
type IssueCode string

const (
	IssueMalformedCitation IssueCode = "malformed_citation"
	IssueInvalidRange      IssueCode = "invalid_range"
	IssueMalformedArtifact IssueCode = "malformed_artifact"
	IssueMalformedRepair   IssueCode = "malformed_repair"
	IssueUnterminatedNode  IssueCode = "unterminated_node"
	IssueNodeTooLong       IssueCode = "node_too_long"
	IssueOccurrenceBudget  IssueCode = "occurrence_budget_exceeded"
	IssueSourceBudget      IssueCode = "source_budget_exceeded"
	IssueStructureBudget   IssueCode = "structure_budget_exceeded"
)

// Issue is one explicit parse defect. Token holds a bounded prefix of the span.
type Issue struct {
	Code  IssueCode
	Kind  NodeKind
	Span  Span
	Token string
}

// ZoneKind classifies a literal zone.
type ZoneKind string

const (
	ZoneFence      ZoneKind = "fence"
	ZoneIndented   ZoneKind = "indented_code"
	ZoneHTMLBlock  ZoneKind = "html_block"
	ZoneDefinition ZoneKind = "link_definition"
	ZoneCodeSpan   ZoneKind = "code_span"
	ZoneRawHTML    ZoneKind = "raw_html"
	ZoneLink       ZoneKind = "link"
	ZoneImage      ZoneKind = "image"
	ZoneAutolink   ZoneKind = "autolink"
	// ZoneEscapedDocument is a whole source past a budget, displayed literally.
	ZoneEscapedDocument ZoneKind = "escaped_document"
)

// Zone is a source range the custom scanner never enters. Links, images and
// autolinks are zones because standard Markdown takes precedence over custom
// brackets; a link citation is reported as an occurrence, not from its label.
type Zone struct {
	Kind ZoneKind
	Span Span
}

// Image is one image node the document renders.
type Image struct {
	Span        Span
	Destination string
}

// Document is one parsed source. Spans index Source. Body is the document's
// extent: all of Source, or the inside of a whole-response Markdown fence.
type Document struct {
	Source      string
	Body        Span
	Occurrences []Occurrence
	Issues      []Issue
	// Zones are the literal zones the parse honoured, in source order.
	Zones []Zone
	// Images are the image nodes the document renders, wherever they nest. A
	// reference image's destination is its definition's.
	Images []Image
	parts  []part
	// overBudget means the source displays as one escaped literal block.
	overBudget bool
}

// partKind is how a non-text region of the source presents.
type partKind int

const (
	partLiteral partKind = iota
	partRawHTML
	partHTMLBlock
	partLink
	partNode
	partDamaged
)

// part is one ordered non-text region. first and count index Occurrences;
// count is zero for a node past the occurrence budget.
type part struct {
	kind  partKind
	span  Span
	first int
	count int
	// link is a link part's parse; broken means it raised an issue.
	link   *Link
	broken bool
	// definition is a link definition's destination.
	definition string
}

// boundedToken returns at most maxIssueTokenBytes of token without splitting a
// rune.
func boundedToken(token string) string {
	if len(token) <= maxIssueTokenBytes {
		return token
	}
	cut := maxIssueTokenBytes
	for cut > 0 && token[cut]&0xC0 == 0x80 {
		cut--
	}
	return token[:cut]
}
