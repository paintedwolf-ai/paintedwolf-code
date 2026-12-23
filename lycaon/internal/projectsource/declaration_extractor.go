package projectsource

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/fileoutline"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sourcecatalog/declindex"
)

// DeclarationParserVersion identifies the current fileoutline + projectsource
// declaration projection schema. Bumping this invalidates and rebuilds persisted
// declaration rows cleanly.
const DeclarationParserVersion = "fileoutline-v2"

type fileOutlineDeclarationExtractor struct {
	version string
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
	return fileOutlineDeclarationExtractor{version: version}
}

func (e fileOutlineDeclarationExtractor) ParserVersion() string {
	return e.version
}

// ConcurrentSafe reports that fileOutlineDeclarationExtractor holds no mutable
// state and is safe for concurrent ExtractDeclarations calls across goroutines.
func (e fileOutlineDeclarationExtractor) ConcurrentSafe() bool {
	return true
}

func (e fileOutlineDeclarationExtractor) ExtractDeclarations(ctx context.Context, relPath string, content []byte) declindex.DeclarationExtraction {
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
	// Parse errors with partial declarations must never certify completeness.
	if analysis.Parses != nil && !*analysis.Parses {
		msg := "syntax error"
		if len(analysis.Errors) > 0 {
			diag := analysis.Errors[0]
			if diag.Kind != "" {
				msg = fmt.Sprintf("%s at line %d", diag.Kind, diag.Row+1)
			} else {
				msg = fmt.Sprintf("syntax error at line %d", diag.Row+1)
			}
		}
		return declindex.DeclarationExtraction{
			Supported: true,
			Partial:   true,
			Err:       fmt.Errorf("parse error in %s: %s", relPath, msg),
			Settled:   true,
		}
	}
	// A script outside the outline can declare what this file seems to lack.
	for _, gap := range analysis.EmbeddedGaps {
		if gap.Element == repomap.EmbedScript {
			return declindex.DeclarationExtraction{
				Supported: true,
				Partial:   true,
				Err:       fmt.Errorf("script not read in %s line %d: %s", relPath, gap.FirstLine, gap.Reason),
				Settled:   true,
			}
		}
	}
	symbols, err := sourceSymbolsFromAnalysis(analysis)
	if err != nil {
		return declindex.DeclarationExtraction{
			Supported: true,
			Partial:   true,
			Err:       err,
			Settled:   true,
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
	return declindex.DeclarationExtraction{
		Supported:    true,
		Declarations: decls,
	}
}
