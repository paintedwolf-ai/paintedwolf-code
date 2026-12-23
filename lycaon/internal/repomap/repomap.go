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

// taggerSlot holds one grammar's compiled tags query. A compiled query is never
// written again, so any number of parses read it at once.
type taggerSlot struct {
	once  sync.Once
	err   error
	query *gotreesitter.Query
}

type taggerCache struct {
	mu sync.Mutex
	by map[string]*taggerSlot
}

// bundledTaggers compiles each supported grammar's query once for the process.
var bundledTaggers taggerCache

type tagParseResult struct {
	tags           []gotreesitter.Tag
	calls          []CallReference
	units          []StructuralUnit
	unitsTruncated bool
	callables      []CallableFact
	embedded       *tsparse.Failure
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
	if slot.err != nil {
		return tagParseResult{failure: &tsparse.Failure{Reason: "tagger_configuration", Language: entry.Name, SourceBytes: len(src), Cause: slot.err, Detail: slot.err.Error()}}
	}
	if slot.query == nil {
		return tagParseResult{noTagger: true}
	}
	lang := entry.Language()
	var (
		calls          []CallReference
		units          []StructuralUnit
		unitsTruncated bool
		callables      []CallableFact
		embedded       embeddedAnalysis
	)
	raw, err := tagWithRecover(slot.query, func() (*gotreesitter.Tree, error) {
		return tsparse.Parse(ctx, lang, src, tsparse.Analysis)
	}, func(tree *gotreesitter.Tree, rawTags []gotreesitter.Tag) {
		defs := definitionSpans(rawTags)
		calls = callReferences(entry.Name, lang, tree, src, rawTags, defs)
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
	return tagParseResult{tags: raw, calls: calls, units: units, unitsTruncated: unitsTruncated, callables: callables, embedded: embedded.failure}
}

func (c *taggerCache) slot(entry grammars.LangEntry) *taggerSlot {
	c.mu.Lock()
	if c.by == nil {
		c.by = make(map[string]*taggerSlot)
	}
	s := c.by[entry.Name]
	if s == nil {
		s = &taggerSlot{}
		c.by[entry.Name] = s
	}
	c.mu.Unlock()
	s.once.Do(func() {
		if q := grammars.ResolveTagsQuery(entry); strings.TrimSpace(q) != "" {
			// A panic must not leave a slot that reads as an untagged grammar.
			s.err = errTaggerUnfinished
			s.query, s.err = gotreesitter.NewQuery(q, entry.Language())
		}
	})
	return s
}

var errTaggerUnfinished = errors.New("tags query did not finish compiling")
