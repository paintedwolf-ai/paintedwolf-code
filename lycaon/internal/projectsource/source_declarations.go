package projectsource

import (
	"cmp"
	"context"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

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
// root-confined reader and analyzes it.
func ReadSourceDeclarations(ctx context.Context, p ProjectSource, rootID, rel string) FileDeclarations {
	if err := ctx.Err(); err != nil {
		return FileDeclarations{Problem: err.Error()}
	}
	read, err := ReadProjectSource(p, SourceReadRequest{Path: rel, RootID: rootID})
	if err != nil {
		return FileDeclarations{Problem: err.Error()}
	}
	if read.OverLimit {
		return FileDeclarations{Problem: "file exceeds read limit"}
	}
	symbols, broken, err := contentDeclarations(ctx, rel, []byte(read.Content))
	if err = cmp.Or(err, ctx.Err()); err != nil {
		return FileDeclarations{Problem: err.Error()}
	}
	out := FileDeclarations{Symbols: symbols, Content: read.Content, SHA256: read.SHA256}
	if broken != nil {
		out.Problem = broken.Error()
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
// known. problems says what is wrong with each, by path.
func SkippedFilesGap(problems map[DeclarationFileKey]string) DeclarationGap {
	lines := make([]string, 0, len(problems))
	for file, problem := range problems {
		lines = append(lines, file.Path+": "+problem)
	}
	slices.Sort(lines)
	return DeclarationGap{
		Reason: DeclarationFilesSkipped, Count: len(lines), Message: strings.Join(lines[:min(len(lines), namedSkippedFiles)], "\n"),
	}
}

// DeclarationCoverage distinguishes a capped candidate set from source coverage gaps.
type DeclarationCoverage struct {
	Limited bool
	Gaps    []DeclarationGap
}

func (c DeclarationCoverage) Incomplete() bool { return c.Limited || len(c.Gaps) != 0 }
