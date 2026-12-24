package fileoutline

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/logoutline"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/lycaon/lycaon/internal/tools/native/toolkit"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/odvcencio/gotreesitter"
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
	Source       string               `json:"source"` // tree_sitter | tree_sitter+regex | markdown | regex | log | diff
	Language     string               `json:"language,omitempty"`
	Symbols      []Symbol             `json:"symbols"`
	LogDigest    *logoutline.Digest   `json:"log_digest,omitempty"`
	Parses       *bool                `json:"parses,omitempty"`
	Errors       []SyntaxDiagnostic   `json:"errors,omitempty"`
	ParseFailure *tsparse.Failure     `json:"parse_failure,omitempty"`
	Diagnostics  *repomap.Diagnostics `json:"diagnostics,omitempty"`
	// Definitions, Calls, Units, and Callables retain internal source facts for
	// navigation consumers and never appear on published wire or briefing payloads.
	Definitions []repomap.DefinitionSpan `json:"-"`
	Calls       []repomap.CallReference  `json:"-"`
	Units       []repomap.StructuralUnit `json:"-"`
	Callables   []repomap.CallableFact   `json:"-"`
}

var markupStructureKinds = map[string]bool{
	"section": true,
	"tag":     true,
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
		return analyzeText(ctx, filenameHint, src)
	})
}

// AnalyzeDeclarations projects definitions and syntax health from authorized
// bytes without collecting calls, structural units or callable signatures.
func AnalyzeDeclarations(ctx context.Context, filenameHint string, src []byte) Result {
	return processAnalysisCache.analyzeScope(ctx, filenameHint, src, repomap.DefinitionFacts, func() Result {
		return analyzeScope(ctx, filenameHint, src, repomap.DefinitionFacts)
	})
}

// DeclarationGrammar returns the grammar whose definitions AnalyzeDeclarations
// reports for these bytes. It is nil for a diff, a log, a Markdown document and
// a file of no known language. The first bytes of a larger file are enough.
func DeclarationGrammar(ctx context.Context, filenameHint string, src []byte) *grammars.LangEntry {
	found, diff := detect(ctx, filepath.Base(strings.TrimSpace(filenameHint)), src)
	if diff || found.Grammar == nil || found.Grammar.Name == "markdown" {
		return nil
	}
	return found.Grammar
}

func detect(ctx context.Context, base string, src []byte) (found filekind.DetectResult, diff bool) {
	if ext := strings.ToLower(filepath.Ext(base)); ext == ".diff" || ext == ".patch" {
		return filekind.DetectResult{}, true
	}
	found = filekind.Detect(ctx, filekind.DetectReq{Filename: base, HeadSample: src, Mode: filekind.DepthDeep})
	return found, found.Grammar != nil && found.Grammar.Name == "diff"
}

func analyzeText(ctx context.Context, filenameHint string, src []byte) Result {
	return analyzeScope(ctx, filenameHint, src, repomap.NavigationFacts)
}

func analyzeScope(ctx context.Context, filenameHint string, src []byte, scope repomap.FactScope) Result {
	text := string(src)
	res := Result{
		Kind:       api.OutlineKindSymbols,
		TotalLines: toolkit.CountLines(text),
		SizeBytes:  int64(len(src)),
		Symbols:    []Symbol{},
	}
	base := filepath.Base(strings.TrimSpace(filenameHint))
	detectRes, diff := detect(ctx, base, src)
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
	entry := detectRes.Grammar
	if entry == nil || entry.Name == "markdown" || len(src) > repomap.DefaultWalkMaxFileBytes {
		// Preserve Goldmark headings, unknown input and the distinct oversized
		// direct-document fallback. Only this ownership-transfer path releases a tree.
		tags, tree := repomap.TagsFromBytesWithGrammar(ctx, hint, src, detectRes.Grammar, scope)
		if tree != nil {
			defer tree.Release()
		}
		// Direct document analysis exceeds the repository-map size cap.
		if tags.Skip.Oversized != 0 && detectRes.Grammar != nil {
			var err error
			tags.Definitions, tags.Language, _, tree, err = repomap.DefinitionSpansWithTree(ctx, detectRes.Grammar.Name, hint, src)
			if tree != nil {
				defer tree.Release()
			}
			if errors.Is(err, repomap.ErrDefinitionIncomplete) {
				tags.Skip.ParseIncomplete++
			} else if err != nil {
				tags.Skip.ParseFailed++
			}
			errors.As(err, &tags.Failure)
		}
		fillFromTags(ctx, &res, text, src, tags, tree)
	} else {
		projection := res
		err := repomap.BorrowFacts(ctx, *entry, src, scope, func(tree *gotreesitter.Tree, facts repomap.TreeFacts) error {
			fillFromTags(ctx, &projection, text, src, facts.FileTags(hint, entry.Name, src), tree)
			return nil
		})
		if err == nil {
			res = projection
		} else {
			failure := tsparse.CancellationFailure(ctx, entry.Name, len(src))
			if failure == nil && !errors.As(err, &failure) {
				failure = &tsparse.Failure{Reason: "analysis", Language: entry.Name, SourceBytes: len(src), Cause: err, Detail: err.Error()}
			}
			skip := repomap.SkipStats{ParseFailed: 1}
			if failure.Incomplete() {
				skip = repomap.SkipStats{ParseIncomplete: 1}
			}
			fillFromTags(ctx, &res, text, src, repomap.FileTagOutcome{Language: entry.Name, Failure: failure, Skip: skip}, nil)
		}
	}
	if scope == repomap.DefinitionFacts {
		res.Calls, res.Units, res.Callables = nil, nil, nil
	}
	if isConfigLanguage(res.Language, base) {
		enrichConfigOutline(&res, text)
	}
	return res
}

// fillFromTags projects parse health and symbols.
func fillFromTags(ctx context.Context, res *Result, text string, src []byte, outcome repomap.FileTagOutcome, tree *gotreesitter.Tree) {
	res.Language = outcome.Language
	res.ParseFailure = outcome.Failure
	res.Definitions = append([]repomap.DefinitionSpan(nil), outcome.Definitions...)
	res.Calls = append([]repomap.CallReference(nil), outcome.Calls...)
	res.Units = append([]repomap.StructuralUnit(nil), outcome.Units...)
	res.Callables = append([]repomap.CallableFact(nil), outcome.Callables...)
	if outcome.Language == "markdown" {
		res.Source = "markdown"
		for _, definition := range outcome.Definitions {
			res.Symbols = append(res.Symbols, Symbol{Kind: definition.Kind, Name: definition.Name, Line: definition.StartRow + 1})
		}
		res.Diagnostics = outlineDiagnostics(res.Source, outcome.Skip)
		return
	}
	// Empty language means parse health is unknown.
	if outcome.Language != "" && outcome.Failure == nil {
		report := syntaxhealth.AnalyzeWithTree(ctx, outcome.Language, "", src, tsparse.Analysis, tree)
		if report.Failure != nil {
			res.ParseFailure = report.Failure
		}
		if report.Status == syntaxhealth.StatusClean || report.Status == syntaxhealth.StatusBroken {
			ok := report.Status == syntaxhealth.StatusClean
			res.Parses = &ok
			res.Errors = outlineSyntaxDiagnostics(report.Diagnostics)
		}
	}
	if len(outcome.Tags) > 0 {
		res.Source = "tree_sitter"
		for _, tag := range outcome.Tags {
			res.Symbols = append(res.Symbols, Symbol{
				Kind: tag.Kind,
				Name: tag.Name,
				Line: tag.Line,
			})
		}
		if filekind.EmbedsScripts(outcome.Language) && markupOnly(res.Symbols) {
			res.Symbols = mergeSymbols(res.Symbols, regexSymbols(text))
			res.Source = "tree_sitter+regex"
		}
		return
	}
	res.Source = "regex"
	res.Symbols = regexSymbols(text)
	res.Diagnostics = outlineDiagnostics(res.Source, outcome.Skip)
}

// markupOnly reports whether every symbol is document structure.
func markupOnly(symbols []Symbol) bool {
	for _, s := range symbols {
		if !markupStructureKinds[s.Kind] {
			return false
		}
	}
	return true
}

// mergeSymbols keeps primary symbols on line collisions and sorts the result.
func mergeSymbols(primary, extra []Symbol) []Symbol {
	taken := make(map[int]struct{}, len(primary))
	for _, s := range primary {
		taken[s.Line] = struct{}{}
	}
	out := append([]Symbol(nil), primary...)
	for _, s := range extra {
		if _, ok := taken[s.Line]; ok {
			continue
		}
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Line != out[j].Line {
			return out[i].Line < out[j].Line
		}
		return out[i].Name < out[j].Name
	})
	return out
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
	sort.Slice(out, func(i, j int) bool {
		if out[i].Line != out[j].Line {
			return out[i].Line < out[j].Line
		}
		return out[i].Name < out[j].Name
	})
	return out
}
