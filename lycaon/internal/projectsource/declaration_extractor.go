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
	return fmt.Sprintf("%d/%d/%s/%s", declarationRules, declindex.MaxFileBytes, tsparse.ParserRevision, gtsqueries.Digest())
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
	symbols, gap, err := contentDeclarations(ctx, relPath, content)
	if err := ctx.Err(); err != nil {
		return declindex.DeclarationExtraction{Err: err}
	}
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
	out.SyntaxError, out.Err = gap.settled, gap.err
	return out
}

// declarationGap is why a file that was analyzed can have more declarations than
// were found. A settled gap stays until the file changes.
type declarationGap struct {
	err     error
	settled bool
}

// contentDeclarations lists the declarations of one file.
func contentDeclarations(ctx context.Context, relPath string, content []byte) ([]SourceSymbol, declarationGap, error) {
	analysis := fileoutline.AnalyzeText(ctx, relPath, content)
	symbols, err := sourceSymbolsFromAnalysis(analysis)
	if err != nil {
		return nil, declarationGap{}, err
	}
	if analysis.Parses != nil && !*analysis.Parses {
		return symbols, declarationGap{syntaxError(analysis.Errors), true}, nil
	}
	// A script outside the outline can declare what this file seems to lack.
	for _, region := range analysis.EmbeddedGaps {
		if region.Element == repomap.EmbedScript {
			err := fmt.Errorf("script not read at line %d: %s", region.FirstLine, region.Reason)
			return symbols, declarationGap{err, region.Reason != repomap.EmbedUnfinished}, nil
		}
	}
	return symbols, declarationGap{}, nil
}

func syntaxError(diagnostics []fileoutline.SyntaxDiagnostic) error {
	if len(diagnostics) == 0 {
		return errors.New("syntax error")
	}
	first := diagnostics[0]
	return fmt.Errorf("%s at line %d", cmp.Or(first.Kind, "syntax error"), first.Row)
}
