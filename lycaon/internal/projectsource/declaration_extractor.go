package projectsource

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/fileoutline"
	"github.com/lycaon/lycaon/internal/sourcecatalog/declindex"
)

type fileOutlineDeclarationExtractor struct{}

// DefaultDeclarationExtractor returns the production DeclarationExtractor backed
// by fileoutline.AnalyzeText and projectsource's symbol kind projection.
func DefaultDeclarationExtractor() declindex.DeclarationExtractor {
	return fileOutlineDeclarationExtractor{}
}

func (e fileOutlineDeclarationExtractor) ParserVersion() string {
	return fileoutline.AnalysisVersion()
}

// ConcurrentSafe reports that fileOutlineDeclarationExtractor holds no mutable
// state and is safe for concurrent ExtractDeclarations calls across goroutines.
func (e fileOutlineDeclarationExtractor) ConcurrentSafe() bool {
	return true
}

// Provides reports whether relPath has a supported source language whose
// declarations this extractor can name.
func (e fileOutlineDeclarationExtractor) Provides(ctx context.Context, relPath string, content []byte) bool {
	base := filepath.Base(strings.TrimSpace(relPath))
	if ext := strings.ToLower(filepath.Ext(base)); ext == ".diff" || ext == ".patch" {
		return false
	}
	sample := content
	if len(sample) > 4096 {
		sample = sample[:4096]
	}
	detected := filekind.Detect(ctx, filekind.DetectReq{
		Filename:   base,
		HeadSample: sample,
		Mode:       filekind.DepthDeep,
	})
	if detected.Grammar == nil {
		return false
	}
	switch detected.Grammar.Name {
	case "markdown", "diff":
		return false
	default:
		return true
	}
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
	return declindex.DeclarationExtraction{
		Supported:    true,
		Declarations: decls,
	}
}
