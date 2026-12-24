package projectsource

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/fileoutline"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/repomap/gtsqueries"
	"github.com/lycaon/lycaon/internal/sourcecatalog/declindex"
	"github.com/lycaon/lycaon/internal/tsparse"
)

// declarationRules counts the changes to the code that turns query matches into
// declarations: which matches count, and the name, kind and line of each.
const declarationRules = 3

// declarationVersion names everything that decides a stored declaration, so a
// build that would answer differently does not read the rows of another one.
var declarationVersion = sync.OnceValue(func() string {
	return fmt.Sprintf("%d/%s/%s", declarationRules, tsparse.ParserRevision, gtsqueries.Digest())
})

type fileOutlineDeclarationExtractor struct {
	version string
}

// DefaultDeclarationExtractor returns the production DeclarationExtractor backed
// by fileoutline.AnalyzeText and projectsource's symbol kind projection.
func DefaultDeclarationExtractor() declindex.DeclarationExtractor {
	return NewDeclarationExtractor(declarationVersion())
}

// NewDeclarationExtractor returns a DeclarationExtractor stamped with version.
func NewDeclarationExtractor(version string) declindex.DeclarationExtractor {
	return fileOutlineDeclarationExtractor{version: version}
}

func (e fileOutlineDeclarationExtractor) ParserVersion() string {
	return e.version
}

// Provides reports whether the file's language has declarations that this
// extractor can name. A grammar whose query does not load still counts, so that
// its files are reported and not passed over.
func (e fileOutlineDeclarationExtractor) Provides(ctx context.Context, relPath string, content []byte) bool {
	entry := fileoutline.DeclarationGrammar(ctx, relPath, content)
	if entry == nil {
		return false
	}
	if filekind.EmbedsScripts(entry.Name) {
		return true
	}
	kinds, err := repomap.DefinitionKinds(*entry)
	return err != nil || slices.ContainsFunc(kinds, func(kind string) bool {
		category, known := sourceSymbolKind(kind)
		return known && category != SourceSymbolKindHeading
	})
}

func (e fileOutlineDeclarationExtractor) ExtractDeclarations(ctx context.Context, relPath string, content []byte) declindex.DeclarationExtraction {
	if err := ctx.Err(); err != nil {
		return declindex.DeclarationExtraction{Err: err}
	}
	if !e.Provides(ctx, relPath, content) {
		return declindex.DeclarationExtraction{Err: ctx.Err()}
	}
	analysis := fileoutline.AnalyzeText(ctx, relPath, content)
	if err := ctx.Err(); err != nil {
		return declindex.DeclarationExtraction{Err: err}
	}
	symbols, err := sourceSymbolsFromAnalysis(analysis)
	if err != nil {
		return declindex.DeclarationExtraction{Supported: true, Err: err}
	}
	out := declindex.DeclarationExtraction{Supported: true, Declarations: make([]declindex.ExtractedDeclaration, 0, len(symbols))}
	for _, sym := range symbols {
		if sym.Kind == SourceSymbolKindHeading || sym.Line < 1 {
			continue
		}
		out.Declarations = append(out.Declarations, declindex.ExtractedDeclaration{
			Name:    sym.Name,
			Kind:    string(sym.Kind),
			Line:    sym.Line,
			Ordinal: len(out.Declarations),
		})
	}
	if analysis.Parses != nil && !*analysis.Parses {
		out.SyntaxError, out.Err = true, syntaxError(analysis.Errors)
	}
	// A script outside the outline can declare what this file seems to lack.
	for _, gap := range analysis.EmbeddedGaps {
		if gap.Element == repomap.EmbedScript && out.Err == nil {
			// A script whose parse stopped early is read again by a later scan.
			out.SyntaxError = gap.Reason != repomap.EmbedUnfinished
			out.Err = fmt.Errorf("script not read in %s line %d: %s", relPath, gap.FirstLine, gap.Reason)
		}
	}
	return out
}

func syntaxError(diagnostics []fileoutline.SyntaxDiagnostic) error {
	if len(diagnostics) == 0 {
		return errors.New("syntax error")
	}
	first := diagnostics[0]
	return fmt.Errorf("%s at line %d", cmp.Or(first.Kind, "syntax error"), first.Row)
}
