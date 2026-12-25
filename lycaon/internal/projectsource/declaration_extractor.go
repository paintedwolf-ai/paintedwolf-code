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
	"github.com/lycaon/lycaon/internal/sourcegraph/filefacts"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/sourceparse"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
)

// declarationRules counts the changes to the code that turns query matches into
// declarations: which matches count, and the name, kind and line of each.
const declarationRules = 5

// declarationVersion names everything that decides a stored declaration or fact,
// so a build that would answer differently does not read the rows of another one.
var declarationVersion = sync.OnceValue(func() string {
	return fmt.Sprintf("%d/%s/%d/%s/%s", declarationRules, graph.FactsVersion, declindex.MaxFileBytes, tsparse.ParserRevision, gtsqueries.Digest())
})

type fileOutlineDeclarationExtractor struct {
	version string
	parser  *sourceparse.Parser
}

// DefaultDeclarationExtractor returns the production DeclarationExtractor backed
// by fileoutline.AnalyzeText and projectsource's symbol kind projection.
func DefaultDeclarationExtractor() declindex.DeclarationExtractor {
	return fileOutlineDeclarationExtractor{version: declarationVersion(), parser: sourceparse.New()}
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
	// A language without declarations, or a file past the limit, has facts too.
	if len(content) > graph.MaxFileBytes || !e.Provides(ctx, relPath, content) {
		facts := e.parser.Facts(ctx, relPath, content)
		return declindex.DeclarationExtraction{Facts: facts, Err: ctx.Err()}
	}
	var facts *filefacts.File
	symbols, broken, err := declarationsOf(fileoutline.AnalyzeDeclarations(ctx, relPath, content, func(tree *gotreesitter.Tree, definitions []repomap.DefinitionSpan) {
		facts = e.parser.FactsOf(ctx, relPath, content, tree, definitions)
	}))
	if err == nil && facts == nil {
		facts = e.parser.Facts(ctx, relPath, content)
	}
	if err := ctx.Err(); err != nil {
		return declindex.DeclarationExtraction{Err: err}
	}
	if err != nil {
		var failure *tsparse.Failure
		return declindex.DeclarationExtraction{Supported: true, Final: errors.As(err, &failure) && failure.Final(), Err: err}
	}
	out := declindex.DeclarationExtraction{Supported: true, Facts: facts, Declarations: make([]declindex.ExtractedDeclaration, 0, len(symbols))}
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
	out.Final, out.Err = broken != nil, broken
	return out
}

// contentDeclarations lists the declarations of one file, or none when it does
// not say what it is. broken says that a part of it could not be read, so that
// more of them can be missing.
func contentDeclarations(ctx context.Context, relPath string, content []byte) (symbols []SourceSymbol, broken, err error) {
	if !fileoutline.StatesFormat(ctx, relPath, content) {
		return nil, nil, nil
	}
	return declarationsOf(fileoutline.AnalyzeText(ctx, relPath, content))
}

func declarationsOf(analysis fileoutline.Result) (symbols []SourceSymbol, broken, err error) {
	symbols, err = sourceSymbolsFromAnalysis(analysis)
	switch {
	case err != nil:
	case analysis.Parses != nil && !*analysis.Parses:
		broken = syntaxError(analysis.Errors)
	case analysis.FaultLine > 0 && !symbolsStandIn(analysis):
		broken = fmt.Errorf("a part at line %d could not be read", analysis.FaultLine)
	}
	return symbols, broken, err
}

func syntaxError(diagnostics []fileoutline.SyntaxDiagnostic) error {
	if len(diagnostics) == 0 {
		return errors.New("syntax error")
	}
	first := diagnostics[0]
	return fmt.Errorf("%s at line %d", cmp.Or(first.Kind, "syntax error"), first.Row)
}
