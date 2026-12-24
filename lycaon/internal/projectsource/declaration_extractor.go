package projectsource

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/fileoutline"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sourcecatalog/declindex"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourceparse"
)

// DeclarationParserVersion identifies the outline, its projection to
// declarations and the stored facts of a file. A new version rebuilds the rows.
const DeclarationParserVersion = "fileoutline-v3+facts-" + graph.FactsVersion

type fileOutlineDeclarationExtractor struct {
	version string
	parser  *sourceparse.Parser
}

// DefaultDeclarationExtractor returns the production DeclarationExtractor backed
// by fileoutline.AnalyzeText and projectsource's symbol kind projection.
func DefaultDeclarationExtractor() declindex.DeclarationExtractor {
	return NewDeclarationExtractor(DeclarationParserVersion)
}

// NewDeclarationExtractor returns a DeclarationExtractor stamped with version.
func NewDeclarationExtractor(version string) declindex.DeclarationExtractor {
	if strings.TrimSpace(version) == "" {
		version = DeclarationParserVersion
	}
	return fileOutlineDeclarationExtractor{version: version, parser: sourceparse.New()}
}

func (e fileOutlineDeclarationExtractor) ParserVersion() string {
	return e.version
}

func (e fileOutlineDeclarationExtractor) ExtractDeclarations(ctx context.Context, relPath string, content []byte) declindex.DeclarationExtraction {
	// Trying grammars on a file that states none is for a file read by name.
	head := content[:min(len(content), filekind.HeadBytes)]
	if filekind.Detect(ctx, filekind.DetectReq{Filename: relPath, HeadSample: head}).Grammar == nil {
		return declindex.DeclarationExtraction{Err: ctx.Err()}
	}
	// The outline and the facts share one parse. What is stored outlives the
	// question that asked, so the parse is not part of the question's scope.
	ctx = e.parser.FreshScope(ctx)
	out := e.declarations(ctx, relPath, content)
	if out.Err == nil || out.SyntaxError || len(content) > graph.MaxFileBytes {
		out.Facts = e.parser.Facts(ctx, relPath, content)
	}
	return out
}

func (e fileOutlineDeclarationExtractor) declarations(ctx context.Context, relPath string, content []byte) declindex.DeclarationExtraction {
	if err := ctx.Err(); err != nil {
		return declindex.DeclarationExtraction{Err: err}
	}
	analysis := fileoutline.AnalyzeText(ctx, relPath, content)
	if err := ctx.Err(); err != nil {
		return declindex.DeclarationExtraction{Err: err}
	}
	// Files without a detected source language, or non-declaration document
	// formats (markdown headings, diffs, logs), fall outside the declaration inventory.
	if analysis.Language == "" || analysis.Language == "markdown" || analysis.Source == "markdown" || analysis.Source == "diff" || analysis.Source == "log" {
		return declindex.DeclarationExtraction{Supported: false}
	}
	if err := analysis.DefinitionError(); err != nil {
		return declindex.DeclarationExtraction{
			Supported: true,
			Partial:   true,
			Err:       err,
		}
	}
	symbols, err := sourceSymbolsFromAnalysis(analysis)
	if err != nil {
		return declindex.DeclarationExtraction{
			Supported: true,
			Partial:   true,
			Err:       err,
		}
	}
	decls := make([]declindex.ExtractedDeclaration, 0, len(symbols))
	ordinal := 0
	for _, sym := range symbols {
		if sym.Kind == SourceSymbolKindHeading {
			continue
		}
		name := strings.TrimSpace(sym.Name)
		if name == "" || sym.Line < 1 {
			continue
		}
		decls = append(decls, declindex.ExtractedDeclaration{
			Name:    name,
			Kind:    string(sym.Kind),
			Line:    sym.Line,
			Ordinal: ordinal,
		})
		ordinal++
	}
	out := declindex.DeclarationExtraction{Supported: true, Declarations: decls}
	if analysis.Parses != nil && !*analysis.Parses {
		// These are the recognized declarations; there can be more.
		out.Partial, out.SyntaxError = true, true
		out.Err = fmt.Errorf("parse error in %s: %s", relPath, firstSyntaxError(analysis.Errors))
	}
	// A script outside the outline can declare what this file seems to lack.
	for _, gap := range analysis.EmbeddedGaps {
		if gap.Element == repomap.EmbedScript && out.Err == nil {
			out.Partial, out.SyntaxError = true, true
			out.Err = fmt.Errorf("script not read in %s line %d: %s", relPath, gap.FirstLine, gap.Reason)
		}
	}
	return out
}

func firstSyntaxError(found []fileoutline.SyntaxDiagnostic) string {
	if len(found) == 0 {
		return "syntax error"
	}
	kind := found[0].Kind
	if kind == "" {
		kind = "syntax error"
	}
	return fmt.Sprintf("%s at line %d", kind, found[0].Row+1)
}
