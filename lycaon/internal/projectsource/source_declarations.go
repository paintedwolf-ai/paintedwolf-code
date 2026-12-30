package projectsource

import (
	"context"
	"fmt"
	"path"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/sourcecatalog/declindex"
)

// DeclarationSearchHitCap bounds the lines one discovery pass returns.
const DeclarationSearchHitCap = 200

// DeclarationMatch selects how discovery matches a pattern in file content.
type DeclarationMatch int

const (
	// DeclarationMatchWholeWord matches the pattern as a whole word, ignoring case.
	DeclarationMatchWholeWord DeclarationMatch = iota
	// DeclarationMatchSubstring matches the pattern anywhere in a line, ignoring case.
	DeclarationMatchSubstring
	// DeclarationMatchRegexp matches the pattern as a case-sensitive regular expression.
	DeclarationMatchRegexp
)

func (m DeclarationMatch) String() string {
	switch m {
	case DeclarationMatchWholeWord:
		return "whole_word"
	case DeclarationMatchSubstring:
		return "substring"
	case DeclarationMatchRegexp:
		return "regexp"
	default:
		return "unknown"
	}
}

// DeclarationSearchRoot is one root discovery scans.
type DeclarationSearchRoot struct {
	ID   string
	Path string
}

// DeclarationSearchQuery is one content-discovery pass over project roots.
type DeclarationSearchQuery struct {
	// Continue requests file nominations from a caller-managed bounded frontier.
	Continue  bool
	ProjectID string
	Roots     []DeclarationSearchRoot
	Pattern   string
	Match     DeclarationMatch
	// ExcludeDirs carries catalog-provided dependency and build directories.
	ExcludeDirs []string
	HitCap      int
	// Wall bounds the scan when positive.
	Wall time.Duration
}

// DeclarationSearchHit is one matching content line.
type DeclarationSearchHit struct {
	RootID  string
	Path    string
	Snippet string
}

// DeclarationSearch finds content that may hold declarations and preserves
// independent candidate limits and structured source coverage gaps.
type DeclarationSearch func(ctx context.Context, query DeclarationSearchQuery) (hits []DeclarationSearchHit, coverage DeclarationCoverage, err error)

// DeclarationFile is one file discovery nominated for AST confirmation.
type DeclarationFile struct {
	RootID string
	Path   string
	// Snippets are the file's matching lines in discovery order.
	Snippets []string
}

type DeclarationFileKey struct{ RootID, Path string }

// DeclarationFilesFromHits groups hits by file, keeping first-hit order.
func DeclarationFilesFromHits(hits []DeclarationSearchHit) []DeclarationFile {
	files := make([]DeclarationFile, 0, 32)
	index := map[DeclarationFileKey]int{}
	for _, hit := range hits {
		rel := filepathToSlash(hit.Path)
		if rel == "" {
			continue
		}
		key := DeclarationFileKey{RootID: hit.RootID, Path: rel}
		at, seen := index[key]
		if !seen {
			at = len(files)
			index[key] = at
			files = append(files, DeclarationFile{RootID: hit.RootID, Path: rel})
		}
		files[at].Snippets = append(files[at].Snippets, hit.Snippet)
	}
	return files
}

// declarationParseWorkers bounds concurrent per-file parsing.
func declarationParseWorkers(files int) int {
	n := min(runtime.NumCPU(), 8)
	return max(1, min(n, files))
}

// parseDeclarations outlines files concurrently; pick projects each file's
// declarations, and results keep file order. incomplete reports files whose
// declarations are not all known.
func parseDeclarations[T any](
	ctx context.Context,
	p ProjectSource,
	files []DeclarationFile,
	pick func(file DeclarationFile, symbols []SourceSymbol, content string) []T,
) (perFile [][]T, incomplete bool) {
	perFile = make([][]T, len(files))
	var wg sync.WaitGroup
	var sawIncomplete atomic.Bool
	sem := make(chan struct{}, declarationParseWorkers(len(files)))
	for i, file := range files {
		if ctx.Err() != nil {
			sawIncomplete.Store(true)
			break
		}
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			found := ReadSourceDeclarations(ctx, p, file.RootID, file.Path)
			if found.Problem != "" {
				sawIncomplete.Store(true)
			}
			perFile[i] = pick(file, found.Symbols, found.Content)
		}()
	}
	wg.Wait()
	return perFile, sawIncomplete.Load()
}

// FileDeclarations are the declarations of one file at one exact read.
type FileDeclarations struct {
	Symbols []SourceSymbol
	Content string
	SHA256  string
	// Problem says why declarations can be missing: a part of the file could not
	// be read, or none of it. It is empty when all of them are known.
	Problem string
}

// ReadSourceDeclarations reads one root-relative source file through the
// root-confined reader and analyzes it using the same byte-to-text step as the
// declaration index.
func ReadSourceDeclarations(ctx context.Context, p ProjectSource, rootID, rel string) FileDeclarations {
	if err := ctx.Err(); err != nil {
		return FileDeclarations{Problem: err.Error()}
	}
	obs, err := ObserveProjectSourceBounded(p, SourceReadRequest{Path: rel, RootID: rootID}, declindex.MaxFileBytes)
	if err != nil {
		return FileDeclarations{Problem: err.Error()}
	}
	if obs.image {
		return FileDeclarations{}
	}
	raw := obs.Revision.Bytes
	if obs.OverLimit {
		raw = obs.sniff
	}
	res := extractDeclarationsFromBytes(ctx, rel, raw, obs.OverLimit)
	if err := ctx.Err(); err != nil {
		return FileDeclarations{Problem: err.Error()}
	}
	out := FileDeclarations{
		Symbols: res.symbols,
		Content: string(res.decoded),
		SHA256:  obs.Revision.SHA256,
	}
	if res.err != nil {
		out.Problem = res.err.Error()
	}
	return out
}

type DeclarationGapReason string

const (
	DeclarationPending           DeclarationGapReason = "symbol_pending"
	DeclarationTimeBudget        DeclarationGapReason = "time_budget"
	DeclarationSymbolBudget      DeclarationGapReason = "symbol_budget"
	DeclarationFilesSkipped      DeclarationGapReason = "files_skipped"
	DeclarationCatalogWarming    DeclarationGapReason = "catalog_warming"
	DeclarationCatalogIncomplete DeclarationGapReason = "catalog_incomplete"
	DeclarationCatalogRefreshing DeclarationGapReason = "catalog_refreshing"
	DeclarationIndexWarming      DeclarationGapReason = "index_warming"
	DeclarationWatchUnproven     DeclarationGapReason = "watch_unproven"
)

// declarationGapRetryable declares, for every gap reason, whether a later
// pass can close the gap: a time budget that ran out, or a catalog or index
// still warming. The other reasons are reported as coverage gaps.
var declarationGapRetryable = map[DeclarationGapReason]bool{
	DeclarationPending:           false,
	DeclarationTimeBudget:        true,
	DeclarationSymbolBudget:      false,
	DeclarationFilesSkipped:      false,
	DeclarationCatalogWarming:    true,
	DeclarationCatalogIncomplete: true,
	DeclarationCatalogRefreshing: true,
	DeclarationIndexWarming:      true,
}

// Retryable reports whether a later pass may close the gap. An undeclared
// reason is not retried.
func (r DeclarationGapReason) Retryable() bool {
	return declarationGapRetryable[r]
}

// DeclarationGap preserves a discovery failure without interpreting diagnostic prose.
// Reason is the search subsystem's coverage code; Count and Limit keep its units.
type DeclarationGap struct {
	Reason  DeclarationGapReason
	Count   int
	Limit   int
	Message string
}

// namedSkippedFiles bounds how many files one gap names. Its count covers all.
const namedSkippedFiles = 20

// SkippedFilesGap is the gap that files leave whose declarations are not all
// known. problems says what is wrong with each, by root and path. When several
// folders appear, each line names its folder; when more than namedSkippedFiles
// are skipped, the tail reports how many more were omitted.
func SkippedFilesGap(problems map[DeclarationFileKey]string) DeclarationGap {
	roots := map[string]struct{}{}
	for file := range problems {
		if file.RootID != "" {
			roots[file.RootID] = struct{}{}
		}
	}
	multiRoot := len(roots) > 1
	lines := make([]string, 0, len(problems))
	for file, problem := range problems {
		label := file.Path
		if multiRoot && file.RootID != "" {
			label = file.RootID + "/" + file.Path
		}
		lines = append(lines, label+": "+problem)
	}
	slices.Sort(lines)
	shown := lines
	if len(lines) > namedSkippedFiles {
		shown = append(slices.Clone(lines[:namedSkippedFiles]), fmt.Sprintf("... and %d more", len(lines)-namedSkippedFiles))
	}
	return DeclarationGap{
		Reason: DeclarationFilesSkipped, Count: len(lines), Message: strings.Join(shown, "\n"),
	}
}

// DeclarationCoverage distinguishes a capped candidate set from source coverage gaps.
type DeclarationCoverage struct {
	Limited bool
	Gaps    []DeclarationGap
}

func (c DeclarationCoverage) Incomplete() bool { return c.Limited || len(c.Gaps) != 0 }

func filepathToSlash(p string) string {
	s := strings.ReplaceAll(strings.TrimSpace(p), "\\", "/")
	s = strings.TrimPrefix(s, "/")
	s = path.Clean("/" + s)
	s = strings.TrimPrefix(s, "/")
	if s == "." {
		return ""
	}
	return s
}

// DeclarationLine extracts the trimmed source line at a declaration.
func DeclarationLine(content string, line int) string {
	if line < 1 || content == "" {
		return ""
	}
	start := 0
	cur := 1
	for i := 0; i < len(content); i++ {
		if content[i] == '\n' {
			if cur == line {
				return strings.TrimSpace(content[start:i])
			}
			cur++
			start = i + 1
		}
	}
	if cur == line {
		return strings.TrimSpace(content[start:])
	}
	return ""
}
