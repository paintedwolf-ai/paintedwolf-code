package commandsurface

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"

	"mvdan.cc/sh/v3/expand"
	"mvdan.cc/sh/v3/syntax"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// ParseOptions identifies one submitted or captured source unit. Sourced units
// have their own byte ceiling; loading one never reparses its parent program.
type ParseOptions struct {
	SourceName    string
	Sourced       bool
	Version       int
	CatalogDigest string
}

// SyntaxDiagnostic is a typed admission refusal. Diagnostic text is never an
// authority decision or a proof of an exact source correction.
type SyntaxDiagnostic struct {
	Code       policycode.Code
	Span       toolcontract.SourceSpan
	Expected   string
	Limit      string
	Unit       string
	Maximum    int64
	Observed   int64
	Parser     *toolcontract.ParserDiagnostic
	SourceName string
	Sourced    bool
}

func (d *SyntaxDiagnostic) Error() string {
	return fmt.Sprintf("%s at %d:%d: %s", d.Code, d.Span.Line, d.Span.Column, d.Expected)
}

// ParsedProgram retains a memory-accounted validated tree.
type ParsedProgram struct {
	plan         ProgramSnapshot
	stateBytes   int64
	releaseState func()
	mu           sync.RWMutex
	closed       bool
}

var programLanguage = sync.OnceValues(toolcontract.LanguageV1)

// SyntaxUnitByteLimit reports the compiled pre-allocation input ceiling.
func SyntaxUnitByteLimit(sourced bool) int64 {
	catalog, err := programLanguage()
	if err != nil {
		return 0
	}
	id := "program_bytes"
	if sourced {
		id = "source_bytes"
	}
	return languageLimit(catalog, id)
}

func parseProgram(ctx context.Context, source []byte, options ParseOptions, memory ProgramMemoryAdmission, pool *syntax.AllocationBudget) (program *ParsedProgram, resultErr error) {
	defer func() {
		var diagnostic *SyntaxDiagnostic
		if errors.As(resultErr, &diagnostic) {
			diagnostic.Sourced = options.Sourced
			diagnostic.captureContext(source)
			if len(options.SourceName) <= 512 {
				diagnostic.SourceName = strings.Clone(options.SourceName)
			}
		}
	}()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	catalog, catalogErr := programLanguage()
	if catalogErr != nil {
		return nil, fmt.Errorf("load compiled command catalog: %w", catalogErr)
	}
	maximum := languageLimit(catalog, "program_bytes")
	if options.Sourced {
		maximum = languageLimit(catalog, "source_bytes")
	}
	if int64(len(source)) > maximum {
		return nil, &SyntaxDiagnostic{Code: policycode.CommandLimitExceeded, Span: unitStart(), Expected: "a bounded syntax unit", Limit: map[bool]string{true: "source_bytes", false: "program_bytes"}[options.Sourced], Unit: "bytes", Maximum: maximum, Observed: int64(len(source))}
	}
	if options.Version != 0 && options.Version != toolcontract.LanguageVersion {
		return nil, &SyntaxDiagnostic{Code: policycode.CommandSyntaxUnsupported, Span: unitStart(), Expected: "language version 1"}
	}
	if diagnostic := programEncodingDiagnostic(source, options.Sourced); diagnostic != nil {
		return nil, diagnostic
	}

	if options.CatalogDigest != "" && options.CatalogDigest != toolcontract.LanguageCatalogDigest() {
		return nil, &SyntaxDiagnostic{Code: policycode.CommandSyntaxUnsupported, Span: unitStart(), Expected: "the frozen compiled language/catalog identity"}
	}
	// A source label is a path operand or an inline label. Reuse the declared
	// per-argument byte ceiling; never retain a caller's large substring backing.
	labelMaximum := languageLimit(catalog, "argument_bytes")
	if int64(len(options.SourceName)) > labelMaximum {
		return nil, &SyntaxDiagnostic{Code: policycode.CommandLimitExceeded, Span: unitStart(), Expected: "a bounded source-unit label", Limit: "argument_bytes", Unit: "bytes", Maximum: labelMaximum, Observed: int64(len(options.SourceName))}
	}
	if err := pool.ReserveHeap(int64(len(options.SourceName)), syntax.Pos{}); err != nil {
		return nil, parserDiagnostic(err, len(source))
	}
	sourceName := strings.Clone(options.SourceName)
	file, err := syntax.NewParser(syntax.Variant(syntax.LangBash), syntax.WithBudget(syntax.Budget{Pool: pool})).Parse(contextSource{ctx: ctx, reader: bytes.NewReader(source)}, sourceName)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, parserDiagnostic(err, len(source))
	}
	sourceHash := sha256.Sum256(source)
	nodePrefix := ""
	if options.Sourced {
		name := sourceName
		if name == "" {
			name = "sourced"
		}
		nodePrefix = fmt.Sprintf("%s:%x:", name, sourceHash[:4])
	}
	c := programCompiler{catalog: catalog, source: source, pool: pool, nodePrefix: nodePrefix}
	c.validate(file)
	if c.err != nil {
		return nil, c.err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// This envelope bounds the selected host representations, including boxed
	// union values, old/new slice backing storage, node IDs and cloned strings.
	// Split brace nodes are lowered alongside the parsed tree.
	hostBytes := (c.nodeCount+c.braces.nodes)*2048 + int64(len(source))*8 + int64(len(sourceName)) + (c.maximumDepth+1)*4096 + (64 << 10)
	releaseState, err := memory.ReserveProgramState(ctx, hostBytes)
	if err != nil {
		return nil, err
	}
	if releaseState == nil {
		return nil, fmt.Errorf("program state admission returned no release")
	}
	retained := false
	defer func() {
		if !retained {
			releaseState()
		}
	}()
	if !c.reserveHeap(hostBytes, file) {
		return nil, c.err
	}
	statements := c.statements(file.Stmts)
	if c.err != nil {
		return nil, c.err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	digest := toolcontract.LanguageCatalogDigest()
	retained = true
	return &ParsedProgram{stateBytes: hostBytes, releaseState: releaseState, plan: ProgramSnapshot{Version: toolcontract.LanguageVersion, CatalogDigest: digest, SourceDigest: hex.EncodeToString(sourceHash[:]), SourceName: sourceName, Statements: statements}}, nil
}

func languageLimit(c toolcontract.LanguageCatalog, id string) int64 {
	for _, limit := range c.Language.Limits {
		if limit.ID == id {
			return limit.Maximum
		}
	}
	panic("missing compiled command language limit: " + id)
}
func languageLimitUnit(c toolcontract.LanguageCatalog, id string) string {
	for _, limit := range c.Language.Limits {
		if limit.ID == id {
			return limit.Unit
		}
	}
	panic("missing compiled command language limit: " + id)
}
func unitStart() toolcontract.SourceSpan { return toolcontract.SourceSpan{Line: 1, Column: 1} }

func parserPosition(pos syntax.Pos, length int) toolcontract.SourceSpan {
	if !pos.IsValid() {
		return unitStart()
	}
	start := min(int(pos.Offset()), length)
	return toolcontract.SourceSpan{StartByte: start, EndByte: min(start+1, length), Line: int(pos.Line()), Column: int(pos.Col())}
}

// trapUnit is a parsed handler; its nodes index the handler's own text.
type trapUnit struct {
	file   *syntax.File
	source []byte
}

type programCompiler struct {
	catalog           toolcontract.LanguageCatalog
	source            []byte
	nodePrefix        string
	sequence          int
	literalContext    map[*syntax.Word]bool
	braces            braceContexts
	arithmeticIndexes map[*syntax.ParamExp]bool
	staticProof       map[*syntax.Word]bool
	traps             map[*syntax.CallExpr]trapUnit
	trapSpans         map[*syntax.CallExpr]nestedText
	spanOverride      *toolcontract.SourceSpan
	braceWord         *braceWord
	// origin is where a nested text parsed on its own begins in source.
	origin       *toolcontract.SourceSpan
	nodeCount    int64
	maximumDepth int64
	pool         *syntax.AllocationBudget
	err          error
}

func (c *programCompiler) location(n syntax.Node) SyntaxLocation {
	c.sequence++
	return SyntaxLocation{ID: NodeID(fmt.Sprintf("%sn%d", c.nodePrefix, c.sequence)), Span: c.span(n)}
}
func (c *programCompiler) span(n syntax.Node) toolcontract.SourceSpan {
	if c.spanOverride != nil {
		return *c.spanOverride
	}
	span := nodeSpan(n)
	if c.origin != nil {
		if span.Line == 1 {
			span.Column += c.origin.Column - 1
		}
		span.Line += c.origin.Line - 1
		span.StartByte += c.origin.StartByte
		span.EndByte += c.origin.StartByte
	}
	return span
}

// nestedText is a text inside a word that is parsed on its own. Its nodes have
// their own place in the source when the source holds the text as it is;
// otherwise all of them have the word's.
type nestedText struct {
	word  toolcontract.SourceSpan
	exact bool
}

func (c *programCompiler) nested(word *syntax.Word, text string) nestedText {
	span := c.span(word)
	inner := span.StartByte + 1
	return nestedText{word: span, exact: c.spanOverride == nil && len(text) > 0 && inner+len(text)+1 == span.EndByte &&
		span.EndByte <= len(c.source) && string(c.source[inner:inner+len(text)]) == text}
}

func (c *programCompiler) inNested(text nestedText, visit func()) {
	override, origin := c.spanOverride, c.origin
	defer func() { c.spanOverride, c.origin = override, origin }()
	if text.exact {
		start := text.word
		start.StartByte++
		start.Column++
		c.origin = &start
	} else {
		c.spanOverride = &text.word
	}
	visit()
}

func nodeSpan(n syntax.Node) toolcontract.SourceSpan {
	if w, ok := n.(*syntax.Word); ok && len(w.Parts) == 0 {
		return unitStart()
	}
	return toolcontract.SourceSpan{StartByte: int(n.Pos().Offset()), EndByte: int(n.End().Offset()), Line: int(n.Pos().Line()), Column: int(n.Pos().Col())}
}
func (c *programCompiler) unsupported(n syntax.Node, expected string) {
	c.unsupportedAs(n, "unsupported_form", expected)
}

func (c *programCompiler) unsupportedAs(n syntax.Node, kind, expected string) {
	if c.err == nil {
		c.err = &SyntaxDiagnostic{Code: policycode.CommandSyntaxUnsupported, Span: c.span(n), Expected: expected, Parser: &toolcontract.ParserDiagnostic{Kind: kind, Message: expected}}
	}
}
func (c *programCompiler) limit(n syntax.Node, id string, observed int64) {
	maximum := languageLimit(c.catalog, id)
	if c.err == nil && observed > maximum {
		c.err = &SyntaxDiagnostic{Code: policycode.CommandLimitExceeded, Span: c.span(n), Expected: "bounded " + id, Limit: id, Unit: languageLimitUnit(c.catalog, id), Maximum: maximum, Observed: observed}
	}
}
func (c *programCompiler) nativeName(name string) bool {
	for _, command := range c.catalog.Commands {
		if command.Name == name {
			return true
		}
		for _, alias := range command.Aliases {
			if alias == name {
				return true
			}
		}
	}
	return false
}
func (c *programCompiler) literal(w *syntax.Word) (string, bool) {
	if w == nil {
		return "", true
	}
	value, known, err := expand.StaticLiteral(w, c.pool)
	if err != nil {
		c.err = parserDiagnostic(err, len(c.source))
		return "", false
	}
	if known && !c.staticProof[w] {
		// Reserve a conservative map-entry/growth envelope before inserting proof.
		if !c.reserveHeap(256, w) {
			return "", false
		}
		if c.staticProof == nil {
			c.staticProof = make(map[*syntax.Word]bool)
		}
		c.staticProof[w] = true
	}
	return value, known
}

func (c *programCompiler) reserveHeap(bytes int64, node syntax.Node) bool {
	if c.err != nil {
		return false
	}
	pos := syntax.Pos{}
	if node != nil {
		pos = node.Pos()
	}
	if err := c.pool.ReserveHeap(bytes, pos); err != nil {
		c.err = parserDiagnostic(err, len(c.source))
		return false
	}
	return true
}
