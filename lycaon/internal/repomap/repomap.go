// Package repomap builds compact structural and symbol views of a directory tree.
package repomap

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/decide"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

const (
	defaultMaxBytes         = 200000
	DefaultWalkMaxFileBytes = 256 * 1024
	DefaultWalkMaxFiles     = 4000

	// parseThreshold switches from symbols to a directory map.
	parseThreshold = 400
)

// Tag identifies a definition; Kind omits the query capture's "definition." prefix.
type Tag struct {
	Kind     string `json:"kind"`
	Name     string `json:"name"`
	File     string `json:"file"`
	Line     int    `json:"line"`
	Language string `json:"lang"`
	// Signature is the definition's source line and Doc the comment above it,
	// both bounded. They feed task ordering and never the serialized view.
	Signature string `json:"-"`
	Doc       string `json:"-"`
}

// SkipStats counts why candidate files did not contribute tags during a parse.
type SkipStats struct {
	NoGrammar    int `json:"no_grammar,omitempty"`
	NoTagger     int `json:"no_tagger,omitempty"`
	NoTags       int `json:"no_tags,omitempty"`
	Oversized    int `json:"oversized,omitempty"`
	Unreadable   int `json:"unreadable,omitempty"`
	LangFiltered int `json:"lang_filtered,omitempty"`
	ParseFailed  int `json:"parse_failed,omitempty"`
	// ParseIncomplete counts files omitted because parsing did not finish.
	ParseIncomplete int `json:"parse_incomplete,omitempty"`
}

// Diagnostics explains empty or partial repo_map results.
type Diagnostics struct {
	SkipReasons SkipStats `json:"skip_reasons,omitempty"`
	Hint        string    `json:"hint,omitempty"`
	HintCode    string    `json:"hint_code,omitempty"`
}

// Node is one row in a structural directory map.
// ZoomIn marks children collapsed behind a scoped scan.
type Node struct {
	Path     string   `json:"path"`               // repo-relative, slash-separated
	Type     string   `json:"type"`               // "dir" | "file"
	Files    int      `json:"files,omitempty"`    // dir: regular files in subtree
	Bytes    int64    `json:"bytes,omitempty"`    // subtree bytes or file size
	Langs    []string `json:"langs,omitempty"`    // languages present, by extension
	Children []*Node  `json:"children,omitempty"` // expanded child dirs/files
	ZoomIn   bool     `json:"zoom_in,omitempty"`  // subtree summarized — scope path here to drill in
}

// Snapshot is a symbol or directory-map view.
type Snapshot struct {
	ParseFailures          []tsparse.FileFailure `json:"parse_failures,omitempty"`
	ParseFailuresTruncated bool                  `json:"parse_failures_truncated,omitempty"`
	Root                   string                `json:"root"`
	Path                   string                `json:"path"` // scoped subpath; "." = whole root
	View                   string                `json:"view"` // "tags" | "map"
	Languages              []string              `json:"languages"`
	FilesScanned           int                   `json:"files_scanned"`          // files visited by the walk; shallow views count immediate entries
	SourceFiles            int                   `json:"source_files"`           // regular files in scope
	FilesParsed            int                   `json:"files_parsed,omitempty"` // files actually read + parsed (tags view)
	MaxBytes               int                   `json:"max_bytes"`

	// View == "tags".
	Tags       []Tag `json:"tags,omitempty"`
	TotalDefs  int   `json:"total_defs,omitempty"`
	Offset     int   `json:"offset,omitempty"`
	NextOffset *int  `json:"next_offset,omitempty"`
	Truncated  bool  `json:"truncated,omitempty"`

	// View == "map".
	Tree *Node `json:"tree,omitempty"`

	Diagnostics      *Diagnostics `json:"diagnostics,omitempty"`
	OrientationBrief string       `json:"orientation_brief,omitempty"`
}

// Options control a single Build call.
type Options struct {
	Root      string   // absolute project root; required
	Subpath   string   // optional subpath under Root; empty = whole root
	Depth     int      // max map expansion depth from the scoped path; 0 = auto (budget-bounded)
	Languages []string // language-name filter (lowercased); nil = all
	MaxBytes  int      // soft cap on serialized size in bytes; 0 = default
	Offset    int      // tags view: skip this many definitions before packing (pagination)
	// ParseThreshold overrides the source-file count above which a scope returns a
	// structural map instead of parsed symbols; 0 = default (parseThreshold).
	ParseThreshold int
	// ShallowRootMap returns immediate children without parsing.
	ShallowRootMap bool
	// PathIncluded reports whether relSlash (repo-relative, slash-separated) may be scanned.
	// When nil, all paths under Root except engine/VCS metadata skips are included.
	PathIncluded func(relSlash string, isDir bool) bool
	// PruneNestedVCS prunes subdirectories that contain a .git entry.
	PruneNestedVCS bool
	// OnNestedRepoPruned is called once per pruned nested VCS root during the walk.
	OnNestedRepoPruned func(abs string)
	// Task orders each packed tags page by relevance: lexical over file and
	// symbol, with Rerank's engine blended in. Paging itself stays
	// alphabetical, so a page's membership never depends on the task.
	Task   string
	Rerank decide.Reranker
}

// candidate is a regular file that has not been read or parsed.
type candidate struct {
	rel  string // repo-relative, slash-separated
	lang string
	size int64
}

// scannedFile is one parsed source file and the definitions it contributed.
type scannedFile struct {
	rel  string
	lang string
	tags []Tag
}

// taggerSlot caches one compiled, concurrency-safe tags query without
// retaining source buffers or syntax trees between calls.
type taggerSlot struct {
	language *gotreesitter.Language
	err      error
	noTagger bool
	query    *gotreesitter.Query
}

type taggerKey struct {
	name, query string
	language    *gotreesitter.Language
}

type taggerCache struct {
	// Aggregate work by cache, never by input path or file identity.
	compiled    atomic.Uint64
	released    atomic.Uint64
	transferred atomic.Uint64
	mu          sync.RWMutex
	by          map[taggerKey]*taggerSlot
}

var defaultTaggerCache = &taggerCache{}

type tagParseResult struct {
	facts    TreeFacts
	tree     *gotreesitter.Tree
	noTagger bool
	failure  *tsparse.Failure
}

func (c *taggerCache) tag(ctx context.Context, entry grammars.LangEntry, src []byte) tagParseResult {
	return c.tagWithOptions(ctx, entry, src, DefinitionFacts, false)
}

func (c *taggerCache) tagWithOptions(ctx context.Context, entry grammars.LangEntry, src []byte, scope FactScope, retainTree bool) (result tagParseResult) {
	defer func() {
		if recovered := recover(); recovered != nil {
			result = tagParseResult{failure: analysisPanic(entry.Name, len(src), recovered)}
		}
	}()
	if failure := tsparse.CancellationFailure(ctx, entry.Name, len(src)); failure != nil {
		return tagParseResult{failure: failure}
	}
	if scope > NavigationFacts {
		return tagParseResult{failure: &tsparse.Failure{Reason: "tagger_configuration", Language: entry.Name, SourceBytes: len(src), Detail: "unknown fact scope"}}
	}
	if entry.Name == "markdown" {
		parsed := markdownTags(src, scope)
		if failure := tsparse.CancellationFailure(ctx, entry.Name, len(src)); failure != nil {
			return tagParseResult{failure: failure}
		}
		return parsed
	}
	slot := c.slot(entry)
	if failure := slot.failure(entry.Name, len(src)); failure != nil {
		return tagParseResult{failure: failure}
	}
	if slot.noTagger {
		return tagParseResult{noTagger: true}
	}
	if group, _ := ctx.Value(analysisKey{}).(*analysisScope); !retainTree && group != nil {
		var facts TreeFacts
		err := group.borrow(ctx, entry, src, slot, scope, nil, func(_ *gotreesitter.Tree, f TreeFacts) error { facts = f; return nil })
		if err == nil {
			return tagParseResult{facts: facts}
		}
		if failure := tsparse.CancellationFailure(ctx, entry.Name, len(src)); failure != nil {
			return tagParseResult{failure: failure}
		}
		return tagParseResult{failure: parseFailure(err, entry.Name, len(src))}
	}
	tree, err := tsparse.Parse(ctx, slot.language, src, tsparse.Analysis)
	if err != nil {
		return tagParseResult{failure: parseFailure(err, entry.Name, len(src))}
	}
	// Until successful transfer, this frame owns the parse even on panic.
	defer func() {
		if result.tree == nil {
			tree.Release()
			c.released.Add(1)
		} else {
			c.transferred.Add(1)
		}
	}()
	facts, failure := slot.extract(ctx, entry.Name, tree, scope)
	if failure != nil {
		return tagParseResult{failure: failure}
	}
	result.facts = facts
	if retainTree {
		result.tree = tree
	}
	return result
}

// DefinitionKinds returns the kinds of definition that entry's query can
// report, none for a grammar without a query.
func DefinitionKinds(entry grammars.LangEntry) ([]string, error) {
	slot := defaultTaggerCache.slot(entry)
	if slot.err != nil {
		return nil, slot.err
	}
	if slot.noTagger {
		return nil, nil
	}
	var kinds []string
	for _, capture := range slot.query.CaptureNames() {
		if kind, ok := strings.CutPrefix(capture, "definition."); ok {
			kinds = append(kinds, kind)
		}
	}
	return kinds, nil
}

func (c *taggerCache) slot(entry grammars.LangEntry) *taggerSlot {
	key := taggerKey{entry.Name, entry.TagsQuery, entry.Language()}
	c.mu.RLock()
	if c.by != nil {
		if s, ok := c.by[key]; ok {
			c.mu.RUnlock()
			return s
		}
	}
	c.mu.RUnlock()

	c.mu.Lock()
	defer c.mu.Unlock()
	if c.by == nil {
		c.by = make(map[taggerKey]*taggerSlot)
	}
	if s, ok := c.by[key]; ok {
		return s
	}
	q := grammars.ResolveTagsQuery(entry)
	if strings.TrimSpace(q) == "" {
		s := &taggerSlot{language: key.language, noTagger: true}
		c.by[key] = s
		return s
	}
	compiled, err := gotreesitter.NewQuery(q, key.language)
	c.compiled.Add(1)
	if err != nil {
		s := &taggerSlot{language: key.language, err: err}
		c.by[key] = s
		return s
	}
	s := &taggerSlot{language: key.language, query: compiled}
	c.by[key] = s
	return s
}

// Build returns the most detailed view that fits the scope.
func Build(ctx context.Context, opts Options) (*Snapshot, error) {
	root := strings.TrimSpace(opts.Root)
	if root == "" {
		return nil, errors.New("repomap: root required")
	}
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("repomap: abs root: %w", err)
	}
	scopeRel := "."
	walkRoot := absRoot
	if sub := strings.TrimSpace(opts.Subpath); sub != "" {
		scopeRel = filepath.ToSlash(sub)
		walkRoot = filepath.Join(absRoot, sub)
	}
	st, err := os.Stat(walkRoot)
	if err != nil {
		return nil, fmt.Errorf("repomap: stat root: %w", err)
	}

	maxBytes := opts.MaxBytes
	if maxBytes <= 0 {
		maxBytes = defaultMaxBytes
	}
	langFilter := map[string]bool{}
	for _, n := range opts.Languages {
		n = strings.TrimSpace(strings.ToLower(n))
		if n != "" {
			langFilter[n] = true
		}
	}

	snap := &Snapshot{Root: absRoot, Path: scopeRel, MaxBytes: maxBytes, Languages: []string{}}

	if opts.ShallowRootMap && st.IsDir() {
		return buildShallowRootMap(ctx, snap, walkRoot, scopeRel, opts)
	}

	// A file-scoped path is already a leaf — read and parse just that file.
	if !st.IsDir() {
		files, skip, failures, err := parseCandidates(ctx, absRoot, []candidate{{rel: scopeRel, size: st.Size()}}, langFilter)
		if err != nil {
			return nil, err
		}
		snap.ParseFailures = failures
		snap.ParseFailuresTruncated = skip.ParseIncomplete+skip.ParseFailed > len(failures)
		snap.FilesScanned, snap.SourceFiles, snap.FilesParsed = 1, 1, len(files)
		return tagsSnapshot(ctx, snap, files, opts, maxBytes, skip), nil
	}

	state := &buildWalkState{
		ctx: ctx, opts: opts, absRoot: absRoot, walkRoot: walkRoot, langFilter: langFilter,
	}
	if err := state.structuralScan(); err != nil {
		return nil, err
	}
	return finishBuild(ctx, snap, opts, state.candidates, state.scanned, langFilter)
}

func finishBuild(
	ctx context.Context,
	snap *Snapshot,
	opts Options,
	candidates []candidate,
	scanned int,
	langFilter map[string]bool,
) (*Snapshot, error) {
	snap.FilesScanned = scanned
	snap.SourceFiles = len(candidates)
	snap.Languages = candidateLangs(candidates)

	if len(candidates) == 0 {
		snap.View = "tags"
		snap.Tags = []Tag{}
		snap.Diagnostics = emptyDiagnostics(ctx, snap)
		return snap, nil
	}

	threshold := parseThreshold
	if opts.ParseThreshold > 0 {
		threshold = opts.ParseThreshold
	}
	if scanned <= threshold && len(candidates) <= threshold {
		files, skip, failures, err := parseCandidates(ctx, snap.Root, candidates, langFilter)
		if err != nil {
			return nil, err
		}
		snap.ParseFailures = failures
		snap.ParseFailuresTruncated = skip.ParseIncomplete+skip.ParseFailed > len(failures)
		var all []Tag
		for _, f := range files {
			all = append(all, f.tags...)
		}
		sortTags(all)
		// Preserve every file when symbols cannot represent the full scope.
		if opts.Offset == 0 && (skip != (SkipStats{}) || tagsOverflowBudget(all, snap.MaxBytes)) {
			snap.FilesParsed = len(files)
			snap.TotalDefs = len(all)
			assembleMapView(snap, candidates, snap.Path, opts.Depth, snap.MaxBytes)
			snap.Diagnostics = mapDiagnostics(snap, skip)
			return snap, nil
		}
		snap.FilesParsed = len(files)
		return tagsSnapshot(ctx, snap, []scannedFile{{tags: all}}, opts, snap.MaxBytes, skip), nil
	}

	assembleMapView(snap, candidates, snap.Path, opts.Depth, snap.MaxBytes)
	snap.Diagnostics = mapDiagnostics(snap, SkipStats{})
	return snap, nil
}

func readFileUnderRoot(root *os.Root, absRoot, path string) ([]byte, error) {
	rel, err := filepath.Rel(absRoot, path)
	if err != nil {
		return nil, err
	}
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return nil, fmt.Errorf("repomap: path escapes root")
	}
	return root.ReadFile(rel)
}

func parseFailure(err error, name string, size int) *tsparse.Failure {
	var failure *tsparse.Failure
	if errors.As(err, &failure) {
		// Every waiter owns its diagnostics, including shared parse failures.
		owned := *failure
		owned.Language, owned.SourceBytes = name, size
		return &owned
	}
	return &tsparse.Failure{Reason: "parser_error", Language: name, SourceBytes: size, Cause: err, Detail: err.Error()}
}
