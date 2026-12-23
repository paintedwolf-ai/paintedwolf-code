// Package repomap walks scoped source files and extracts syntax facts.
package repomap

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// DefaultWalkMaxFileBytes is the largest file a source walk reads.
const DefaultWalkMaxFileBytes = 256 * 1024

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

// taggerSlot serializes one grammar tagger.
type taggerSlot struct {
	err error
	tg  *gotreesitter.Tagger
	mu  sync.Mutex
}

type taggerCache struct {
	mu sync.Mutex
	by map[string]*taggerSlot
}

type tagParseResult struct {
	tags           []gotreesitter.Tag
	calls          []CallReference
	units          []StructuralUnit
	unitsTruncated bool
	callables      []CallableFact
	noTagger       bool
	failure        *tsparse.Failure
}

func (c *taggerCache) tag(ctx context.Context, entry grammars.LangEntry, src []byte) (result tagParseResult) {
	defer func() {
		if recovered := recover(); recovered != nil {
			cause := fmt.Errorf("source analysis panic: %v", recovered)
			result = tagParseResult{failure: &tsparse.Failure{Reason: "panic", Language: entry.Name, SourceBytes: len(src), Cause: cause, Detail: cause.Error()}}
		}
	}()
	if entry.Name == "markdown" {
		return markdownTags(src)
	}
	slot := c.slot(entry)
	if slot != nil && slot.err != nil {
		return tagParseResult{failure: &tsparse.Failure{Reason: "tagger_configuration", Language: entry.Name, SourceBytes: len(src), Cause: slot.err, Detail: slot.err.Error()}}
	}
	if slot == nil || slot.tg == nil {
		return tagParseResult{noTagger: true}
	}
	slot.mu.Lock()
	defer slot.mu.Unlock()
	lang := entry.Language()
	var (
		calls          []CallReference
		units          []StructuralUnit
		unitsTruncated bool
		callables      []CallableFact
	)
	raw, err := tagWithRecover(slot.tg, func() (*gotreesitter.Tree, error) {
		return tsparse.Parse(ctx, lang, src, tsparse.Analysis)
	}, func(tree *gotreesitter.Tree, rawTags []gotreesitter.Tag) {
		defs := definitionSpans(rawTags)
		calls = callReferences(entry.Name, lang, tree, src, rawTags, defs)
		var embedded embeddedAnalysis
		units, unitsTruncated, embedded = extractStructuralUnits(ctx, entry.Name, lang, tree, src, defs)
		callables = extractCallableFacts(entry.Name, lang, tree, src, defs)
		if len(embedded.calls) > 0 {
			calls = append(calls, embedded.calls...)
		}
		if len(embedded.callables) > 0 {
			callables = append(callables, embedded.callables...)
		}
	})
	if err != nil {
		var failure *tsparse.Failure
		errors.As(err, &failure)
		if failure == nil {
			failure = &tsparse.Failure{Reason: "parser_error", Cause: err, Detail: err.Error()}
		}
		failure.Language, failure.SourceBytes = entry.Name, len(src)
		if failure.Cause != nil {
			failure.Detail = failure.Cause.Error()
		}
		return tagParseResult{failure: failure}
	}
	return tagParseResult{tags: raw, calls: calls, units: units, unitsTruncated: unitsTruncated, callables: callables}
}

func (c *taggerCache) slot(entry grammars.LangEntry) *taggerSlot {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.by == nil {
		c.by = make(map[string]*taggerSlot)
	}
	if s, ok := c.by[entry.Name]; ok {
		return s
	}
	q := grammars.ResolveTagsQuery(entry)
	if strings.TrimSpace(q) == "" {
		c.by[entry.Name] = &taggerSlot{}
		return c.by[entry.Name]
	}
	t, err := gotreesitter.NewTagger(entry.Language(), q)
	if err != nil {
		c.by[entry.Name] = &taggerSlot{err: err}
		return c.by[entry.Name]
	}
	c.by[entry.Name] = &taggerSlot{tg: t}
	return c.by[entry.Name]
}
