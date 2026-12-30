package projectsource

import (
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
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/tsparse"
)

// declarationRules counts the changes to what a grammar is given to read and to
// what is taken from its matches: text decoding and classification, the
// corrections of a text, the language of a script and embedded_scripts in
// grammars.yaml, which matches count, and the name, kind and line of each.
const declarationRules = 9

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

// decodeDeclarationText turns raw file bytes into analysable UTF-8 text with
// its textfile class and size limit. Both the declaration index and live
// declaration reads call this single step.
func decodeDeclarationText(raw []byte, overLimit bool) (decoded []byte, class textfile.Class, err error) {
	if overLimit || int64(len(raw)) > declindex.MaxFileBytes {
		prefix := textfile.TrimIncompleteTail(raw)
		detection := textfile.Classify(prefix)
		if detection.Class == textfile.Binary {
			return nil, textfile.Binary, nil
		}
		if detection.Class == textfile.Unsupported {
			return nil, textfile.Unsupported, &SourceUnsupportedEncodingError{Detected: detection.Detected}
		}
		if doc, _, openErr := textfile.Open(prefix, textfile.LimitsForRaw(int64(len(prefix)))); openErr == nil {
			return []byte(doc.Text()), textfile.Supported, nil
		}
		return prefix, textfile.Supported, nil
	}
	doc, detection, openErr := textfile.Open(raw, textfile.LimitsForRaw(declindex.MaxFileBytes))
	if openErr != nil {
		if detection.Class == textfile.Binary {
			return nil, textfile.Binary, nil
		}
		if detection.Class == textfile.Unsupported {
			return nil, textfile.Unsupported, &SourceUnsupportedEncodingError{Detected: detection.Detected}
		}
		return nil, textfile.Unsupported, &SourceUnsupportedEncodingError{Detected: textfile.Unknown}
	}
	return []byte(doc.Text()), textfile.Supported, nil
}

func providesDecoded(ctx context.Context, relPath string, decoded []byte) bool {
	entry := fileoutline.DeclarationGrammar(ctx, relPath, decoded)
	if entry == nil {
		return false
	}
	if filekind.EmbedsScripts(entry.Name) {
		return true
	}
	kinds, err := repomap.DefinitionKinds(*entry)
	return err != nil || slices.ContainsFunc(kinds, func(kind string) bool {
		category, known := SymbolKindOf(kind)
		return known && category != SourceSymbolKindHeading
	})
}

type bytesDeclarationResult struct {
	supported bool
	final     bool
	symbols   []SourceSymbol
	decoded   []byte
	facts     *filefacts.File
	err       error
}

func extractDeclarationsFromBytes(ctx context.Context, relPath string, raw []byte, overLimit bool) bytesDeclarationResult {
	return extractDeclarationsAndFacts(ctx, nil, relPath, raw, overLimit)
}

func extractDeclarationsAndFacts(ctx context.Context, parser *sourceparse.Parser, relPath string, raw []byte, overLimit bool) bytesDeclarationResult {
	if err := ctx.Err(); err != nil {
		return bytesDeclarationResult{err: err}
	}
	overLimit = overLimit || int64(len(raw)) > declindex.MaxFileBytes
	decoded, class, decodeErr := decodeDeclarationText(raw, overLimit)
	if class == textfile.Binary {
		return bytesDeclarationResult{}
	}
	if !providesDecoded(ctx, relPath, decoded) {
		var facts *filefacts.File
		if parser != nil && decodeErr == nil && !overLimit {
			facts = parser.Facts(ctx, relPath, decoded)
		}
		return bytesDeclarationResult{facts: facts, err: ctx.Err()}
	}
	if overLimit {
		var facts *filefacts.File
		if parser != nil && decodeErr == nil {
			facts = parser.Facts(ctx, relPath, decoded)
		}
		return bytesDeclarationResult{
			supported: true,
			final:     true,
			facts:     facts,
			err:       fmt.Errorf("larger than %d bytes", declindex.MaxFileBytes),
		}
	}
	if decodeErr != nil {
		return bytesDeclarationResult{
			supported: true,
			final:     true,
			err:       decodeErr,
		}
	}
	var facts *filefacts.File
	var onDoc func(*repomap.Document)
	if parser != nil {
		onDoc = func(doc *repomap.Document) {
			facts = parser.FactsOf(ctx, relPath, decoded, doc)
		}
	}
	symbols, broken, err := declarationsOf(fileoutline.AnalyzeDeclarations(ctx, relPath, decoded, onDoc))
	if parser != nil && err == nil && facts == nil {
		facts = parser.Facts(ctx, relPath, decoded)
	}
	if err := ctx.Err(); err != nil {
		return bytesDeclarationResult{err: err}
	}
	if err != nil {
		var failure *tsparse.Failure
		return bytesDeclarationResult{
			supported: true,
			final:     errors.As(err, &failure) && failure.Final(),
			decoded:   decoded,
			err:       err,
		}
	}
	return bytesDeclarationResult{
		supported: true,
		final:     broken != nil,
		symbols:   symbols,
		decoded:   decoded,
		facts:     facts,
		err:       broken,
	}
}

// Provides reports whether the file's language has declarations that this
// extractor can name. A grammar whose query does not load still counts, so that
// its files are reported and not passed over.
func (e fileOutlineDeclarationExtractor) Provides(ctx context.Context, relPath string, content []byte) bool {
	decoded, class, _ := decodeDeclarationText(content, int64(len(content)) > declindex.MaxFileBytes)
	if class == textfile.Binary {
		return false
	}
	return providesDecoded(ctx, relPath, decoded)
}

func (e fileOutlineDeclarationExtractor) ExtractDeclarations(ctx context.Context, relPath string, content []byte) declindex.DeclarationExtraction {
	res := extractDeclarationsAndFacts(ctx, e.parser, relPath, content, int64(len(content)) > declindex.MaxFileBytes)
	if !res.supported {
		return declindex.DeclarationExtraction{Facts: res.facts, Err: res.err}
	}
	out := declindex.DeclarationExtraction{
		Supported:    true,
		Final:        res.final,
		Facts:        res.facts,
		Err:          res.err,
		Declarations: make([]declindex.ExtractedDeclaration, 0, len(res.symbols)),
	}
	for _, sym := range res.symbols {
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
	case analysis.ReadInPart() != "":
		broken = errors.New(analysis.ReadInPart())
	case analysis.Parses != nil && !*analysis.Parses:
		broken = syntaxError(analysis.Errors)
	case len(analysis.UnreadScripts) > 0:
		broken = fmt.Errorf("script at line %d is not read", analysis.UnreadScripts[0])
	}
	return symbols, broken, err
}

func syntaxError(errs []fileoutline.SyntaxDiagnostic) error {
	if len(errs) > 0 && errs[0].Row > 0 {
		return fmt.Errorf("syntax error at line %d", errs[0].Row)
	}
	return errors.New("syntax error")
}
