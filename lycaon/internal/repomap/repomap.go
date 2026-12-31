// Package repomap walks source files and reads the definitions in them.
package repomap

import (
	"context"
	"errors"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

const (
	DefaultWalkMaxFileBytes = 256 * 1024
	DefaultWalkMaxFiles     = 4000
)

// Tag identifies a definition; Kind omits the query capture's "definition." prefix.
type Tag struct {
	Kind     string `json:"kind"`
	Name     string `json:"name"`
	File     string `json:"file"`
	Line     int    `json:"line"`
	Language string `json:"lang"`
}

// SkipStats counts why candidate files did not contribute tags during a parse.
type SkipStats struct {
	NoGrammar    int `json:"no_grammar,omitempty"`
	NoTagger     int `json:"no_tagger,omitempty"`
	NoTags       int `json:"no_tags,omitempty"`
	Oversized    int `json:"oversized,omitempty"`
	ParseFailed  int `json:"parse_failed,omitempty"`
	// ParseIncomplete counts files omitted because parsing did not finish.
	ParseIncomplete int `json:"parse_incomplete,omitempty"`
}

// Diagnostics explains an empty or partial outline.
type Diagnostics struct {
	SkipReasons SkipStats `json:"skip_reasons,omitempty"`
	Hint        string    `json:"hint,omitempty"`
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
	mu sync.RWMutex
	by map[taggerKey]*taggerSlot
}

var defaultTaggerCache = &taggerCache{}

type tagParseResult struct {
	facts TreeFacts
	// regions are the scripts of a page. The facts are without them.
	regions  []EmbeddedRegion
	tree     *gotreesitter.Tree
	noTagger bool
	failure  *tsparse.Failure
}

func (c *taggerCache) tag(ctx context.Context, entry grammars.LangEntry, src []byte) tagParseResult {
	return c.tagWithOptions(ctx, entry, src, false)
}

func (c *taggerCache) tagWithOptions(ctx context.Context, entry grammars.LangEntry, src []byte, keepTree bool) (result tagParseResult) {
	defer func() {
		if recovered := recover(); recovered != nil {
			result = tagParseResult{failure: analysisPanic(entry.Name, len(src), recovered)}
		}
	}()
	if failure := tsparse.CancellationFailure(ctx, entry.Name, len(src)); failure != nil {
		return tagParseResult{failure: failure}
	}
	if entry.Name == "markdown" {
		parsed := markdownTags(ctx, src)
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
	if !keepTree {
		var (
			facts   TreeFacts
			regions []EmbeddedRegion
		)
		err := BorrowFacts(ctx, entry, src, func(tree *gotreesitter.Tree, f TreeFacts) error {
			facts = f
			regions = EmbeddedRegions(ctx, entry.Name, tree, src)
			return nil
		})
		if err != nil {
			return tagParseResult{failure: parseFailure(err, entry.Name, len(src))}
		}
		if failure := tsparse.CancellationFailure(ctx, entry.Name, len(src)); failure != nil {
			return tagParseResult{failure: failure}
		}
		return tagParseResult{facts: facts, regions: regions}
	}
	read, facts, err := readFacts(ctx, entry, src)
	if err != nil {
		read.Release()
		return tagParseResult{failure: parseFailure(err, entry.Name, len(src))}
	}
	if failure := tsparse.CancellationFailure(ctx, entry.Name, len(src)); failure != nil {
		read.Release()
		return tagParseResult{failure: failure}
	}
	regions := EmbeddedRegions(ctx, entry.Name, read.Tree, src)
	return tagParseResult{facts: facts, regions: regions, tree: read.Tree}
}

// PrepareGrammar loads a language grammar and compiles its tags query once per
// process without parsing any source bytes.
func PrepareGrammar(entry grammars.LangEntry) {
	if entry.Language == nil {
		return
	}
	_ = defaultTaggerCache.slot(entry)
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
	if err != nil {
		s := &taggerSlot{language: key.language, err: err}
		c.by[key] = s
		return s
	}
	s := &taggerSlot{language: key.language, query: compiled}
	c.by[key] = s
	return s
}

func parseFailure(err error, name string, size int) *tsparse.Failure {
	var failure *tsparse.Failure
	if errors.As(err, &failure) {
		// Every waiter owns its diagnostics, including shared parse failures.
		owned := *failure
		owned.Language, owned.SourceBytes = name, size
		return &owned
	}
	return &tsparse.Failure{Reason: tsparse.ReasonParserError, Language: name, SourceBytes: size, Cause: err, Detail: err.Error()}
}
