package fileoutline

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/logoutline"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/lycaon/lycaon/internal/tools/native/toolkit"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/odvcencio/gotreesitter/grammars"
)

// Symbol is one structural entry with a 1-based line number.
type Symbol struct {
	Kind string `json:"kind"`
	Name string `json:"name"`
	Line int    `json:"line"`
}

// Result is one file's structural outline and parse health.
type Result struct {
	// Kind is the outline form; readers branch on it alone.
	Kind         api.OutlineKind      `json:"kind"`
	Path         string               `json:"path"`
	TotalLines   int                  `json:"total_lines"`
	SizeBytes    int64                `json:"size_bytes"`
	Source       string               `json:"source"` // tree_sitter | markdown | regex | log | diff
	Language     string               `json:"language,omitempty"`
	Symbols      []Symbol             `json:"symbols"`
	LogDigest    *logoutline.Digest   `json:"log_digest,omitempty"`
	Parses       *bool                `json:"parses,omitempty"`
	Errors       []SyntaxDiagnostic   `json:"errors,omitempty"`
	ParseFailure *tsparse.Failure     `json:"parse_failure,omitempty"`
	Diagnostics  *repomap.Diagnostics `json:"diagnostics,omitempty"`
	// Definitions carry source spans for callers in the process, not the wire.
	Definitions []repomap.DefinitionSpan `json:"-"`
	// FaultLine is where the tree of the file first lacks text, for any grammar,
	// also one that Parses says nothing about. 0 means nowhere.
	FaultLine int `json:"unread_from_line,omitempty"`
}

// ReadInPart says that symbols can be missing, and from which line on. It is
// empty for a file that was read whole.
func (r Result) ReadInPart() string { return ReadInPart(r.FaultLine) }

// ReadInPart is Result.ReadInPart for a reader that kept only the line.
func ReadInPart(faultLine int) string {
	if faultLine == 0 {
		return ""
	}
	return fmt.Sprintf("read in part: something at line %d could not be read, so declarations from there on can be missing", faultLine)
}

var regexOutlinePatterns = []struct {
	kind string
	re   *regexp.Regexp
}{
	{"class", regexp.MustCompile(`(?m)^(?:export\s+)?(?:abstract\s+)?class\s+([A-Za-z_]\w*)`)},
	{"function", regexp.MustCompile(`(?m)^(?:export\s+)?(?:async\s+)?function\s+([A-Za-z_]\w*)`)},
	{"method", regexp.MustCompile(`(?m)^\s+(?:async\s+)?def\s+([A-Za-z_]\w*)`)},
	{"function", regexp.MustCompile(`(?m)^def\s+([A-Za-z_]\w*)`)},
	{"class", regexp.MustCompile(`(?m)^class\s+([A-Za-z_]\w*)`)},
	{"type", regexp.MustCompile(`(?m)^type\s+([A-Za-z_]\w*)`)},
	{"struct", regexp.MustCompile(`(?m)^type\s+([A-Za-z_]\w*)\s+struct`)},
	{"function", regexp.MustCompile(`(?m)^func\s+(?:\([^)]+\)\s+)?([A-Za-z_]\w*)`)},
	{"interface", regexp.MustCompile(`(?m)^(?:export\s+)?interface\s+([A-Za-z_]\w*)`)},
	{"const", regexp.MustCompile(`(?m)^(?:export\s+)?const\s+([A-Za-z_]\w*)`)},
}

// Build returns a structural outline for one project file.
func Build(ctx context.Context, projectDir, relPath string) (Result, error) {
	if ctx.Err() != nil {
		return Result{}, ctx.Err()
	}
	rel := filepath.ToSlash(strings.TrimSpace(relPath))
	if rel == "" {
		return Result{}, fmt.Errorf("fileoutline: path required")
	}
	absRoot, err := filepath.Abs(strings.TrimSpace(projectDir))
	if err != nil {
		return Result{}, err
	}
	fullPath := filepath.Join(absRoot, filepath.FromSlash(rel))
	info, err := os.Stat(fullPath)
	if err != nil {
		return Result{}, err
	}
	if info.IsDir() {
		return Result{}, fmt.Errorf("fileoutline: path is a directory: %s", rel)
	}
	data, err := os.ReadFile(fullPath)
	if err != nil {
		return Result{}, err
	}
	return BuildContent(ctx, rel, data, info.Size())
}

// BuildContent outlines already-read file bytes.
func BuildContent(ctx context.Context, relPath string, data []byte, sizeBytes int64) (Result, error) {
	if ctx.Err() != nil {
		return Result{}, ctx.Err()
	}
	rel := filepath.ToSlash(strings.TrimSpace(relPath))
	if rel == "" {
		return Result{}, fmt.Errorf("fileoutline: path required")
	}
	if sizeBytes <= 0 {
		sizeBytes = int64(len(data))
	}
	res := AnalyzeText(ctx, rel, data)
	res.Path = rel
	res.SizeBytes = sizeBytes
	return res, nil
}

// AnalyzeText returns cached structural analysis for source bytes.
func AnalyzeText(ctx context.Context, filenameHint string, src []byte) Result {
	return processAnalysisCache.analyze(ctx, filenameHint, src, func() Result {
		return analyzeText(ctx, filenameHint, src, nil)
	})
}

// TreeVisitor borrows the live tree of an outlined file and the definitions
// found in it. It must not keep or release the tree.
type TreeVisitor func(tree *gotreesitter.Tree, definitions []repomap.DefinitionSpan)

// AnalyzeDeclarations is AnalyzeText for a reader of whole projects. It uses
// no cache and lends the file's one parse to visit. A file without a tree has
// no visit.
func AnalyzeDeclarations(ctx context.Context, filenameHint string, src []byte, visit TreeVisitor) Result {
	return analyzeText(ctx, filenameHint, src, visit)
}

// StatesFormat reports whether the name or first line of a file says what it
// is. A walk over a project outlines only such files. AnalyzeText goes further
// for a single file and parses it as every language that it could be.
func StatesFormat(ctx context.Context, filenameHint string, src []byte) bool {
	found, diff := detect(ctx, filepath.Base(strings.TrimSpace(filenameHint)), src, filekind.DepthShallow)
	return diff || found.Grammar != nil
}

// DeclarationGrammar returns the grammar whose definitions a file is listed
// with. It is nil for a diff, a Markdown document and a file that does not say
// what it is. The first bytes of a larger file are enough.
func DeclarationGrammar(ctx context.Context, filenameHint string, src []byte) *grammars.LangEntry {
	found, diff := detect(ctx, filepath.Base(strings.TrimSpace(filenameHint)), src, filekind.DepthShallow)
	if diff || found.Grammar == nil || found.Grammar.Name == "markdown" {
		return nil
	}
	return found.Grammar
}

func detect(ctx context.Context, base string, src []byte, depth filekind.DepthMode) (found filekind.DetectResult, diff bool) {
	if ext := strings.ToLower(filepath.Ext(base)); ext == ".diff" || ext == ".patch" {
		return filekind.DetectResult{}, true
	}
	found = filekind.Detect(ctx, filekind.DetectReq{Filename: base, HeadSample: src, Mode: depth})
	return found, found.Grammar != nil && found.Grammar.Name == "diff"
}

func analyzeText(ctx context.Context, filenameHint string, src []byte, visit TreeVisitor) Result {
	text := string(src)
	res := Result{
		Kind:       api.OutlineKindSymbols,
		TotalLines: toolkit.CountLines(text),
		SizeBytes:  int64(len(src)),
		Symbols:    []Symbol{},
	}
	base := filepath.Base(strings.TrimSpace(filenameHint))
	detectRes, diff := detect(ctx, base, src, filekind.DepthDeep)
	if diff {
		outlineDiff(&res, text)
		return res
	}
	if detectRes.Log != logoutline.FormatNone {
		if digest, err := logoutline.BuildDigest(detectRes.Log, src); err == nil {
			res.Kind = api.OutlineKindLogDigest
			res.Source = "log"
			res.LogDigest = digest
			return res
		}
	}
	hint := base
	if hint == "" {
		hint = strings.TrimSpace(filenameHint)
	}
	fillFromTags(&res, text, repomap.DocumentTags(ctx, hint, src, detectRes.Grammar))
	if isConfigLanguage(res.Language, base) {
		enrichConfigOutline(&res, text)
	}
	return res
}

// fillFromTags projects parse health and symbols.
func fillFromTags(res *Result, text string, outcome repomap.FileTagOutcome) {
	res.Language = outcome.Language
	res.ParseFailure = outcome.Failure
	res.FaultLine = outcome.FaultLine
	res.Definitions = append([]repomap.DefinitionSpan(nil), outcome.Definitions...)
	if outcome.Language == "markdown" {
		res.Source = "markdown"
		for _, definition := range outcome.Definitions {
			res.Symbols = append(res.Symbols, Symbol{Kind: definition.Kind, Name: definition.Name, Line: definition.StartRow + 1})
		}
		res.Diagnostics = outlineDiagnostics(res.Source, outcome.Skip)
		return
	}
	// A language without support says nothing of its syntax.
	if status := outcome.Health.Status; status == syntaxhealth.StatusClean || status == syntaxhealth.StatusBroken {
		ok := status == syntaxhealth.StatusClean
		res.Parses = &ok
		res.Errors = outlineSyntaxDiagnostics(outcome.Health.Diagnostics)
	}
	// Text that looks like a declaration stands in for a grammar that found
	// none. A page with its scripts has answered.
	if len(outcome.Tags) > 0 || filekind.EmbedsScripts(outcome.Language) && outcome.Failure == nil && outcome.Skip.Oversized == 0 {
		res.Source = "tree_sitter"
		for _, tag := range outcome.Tags {
			res.Symbols = append(res.Symbols, Symbol{Kind: tag.Kind, Name: tag.Name, Line: tag.Line})
		}
		return
	}
	res.Source = "regex"
	res.Symbols = regexSymbols(text)
	res.Diagnostics = outlineDiagnostics(res.Source, outcome.Skip)
}

func sortSymbols(symbols []Symbol) {
	slices.SortFunc(symbols, func(a, b Symbol) int {
		return cmp.Or(cmp.Compare(a.Line, b.Line), cmp.Compare(a.Name, b.Name))
	})
}

func regexSymbols(text string) []Symbol {
	lines := strings.Split(text, "\n")
	seen := map[string]struct{}{}
	var out []Symbol
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") || strings.HasPrefix(trimmed, "//") {
			continue
		}
		for _, pat := range regexOutlinePatterns {
			m := pat.re.FindStringSubmatch(line)
			if len(m) < 2 {
				continue
			}
			name := strings.TrimSpace(m[1])
			if name == "" {
				continue
			}
			key := pat.kind + ":" + name + ":" + fmt.Sprint(i+1)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, Symbol{Kind: pat.kind, Name: name, Line: i + 1})
		}
	}
	sortSymbols(out)
	return out
}
