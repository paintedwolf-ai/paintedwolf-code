// Package repomap walks scoped source files and extracts syntax facts.
package repomap

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"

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
	NoGrammar   int `json:"no_grammar,omitempty"`
	NoTagger    int `json:"no_tagger,omitempty"`
	NoTags      int `json:"no_tags,omitempty"`
	Oversized   int `json:"oversized,omitempty"`
	ParseFailed int `json:"parse_failed,omitempty"`
	// ParseIncomplete counts files omitted because parsing did not finish.
	ParseIncomplete int `json:"parse_incomplete,omitempty"`
}

// Diagnostics preserves file outline hints and observed analysis omissions.
type Diagnostics struct {
	SkipReasons SkipStats `json:"skip_reasons,omitempty"`
	Hint        string    `json:"hint,omitempty"`
	HintCode    string    `json:"hint_code,omitempty"`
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
