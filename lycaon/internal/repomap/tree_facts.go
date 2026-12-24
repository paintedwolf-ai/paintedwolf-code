package repomap

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// FactScope selects projections before any navigation walk or embedded parse.
type FactScope uint8

const (
	DefinitionFacts FactScope = iota
	NavigationFacts
)

// EmbedGapReason is why part of an embedded region has no facts.
type EmbedGapReason string

const (
	EmbedUnsupported EmbedGapReason = "unsupported_embedded_language"
	EmbedMalformed   EmbedGapReason = "malformed_embedded_source"
)

// EmbedElement is what holds embedded source.
type EmbedElement string

const (
	EmbedScript  EmbedElement = "script"
	EmbedStyle   EmbedElement = "style"
	EmbedHandler EmbedElement = "event_handler"
)

// EmbeddedGap is an embedded region whose facts are absent or partial.
// The facts of its host and siblings are complete without it.
type EmbeddedGap struct {
	Element   EmbedElement   `json:"element"`
	Language  string         `json:"language,omitempty"` // as declared when unsupported
	Reason    EmbedGapReason `json:"reason"`
	FirstLine int            `json:"first_line"`
	LastLine  int            `json:"last_line"`
}

// TreeFacts owns its output. A grammar with no registered query has
// HasTagger=false, distinct from a successful query with zero matches.
// For a file with a parse error it holds the declarations that were recognized;
// syntaxhealth says whether there can be more.
type TreeFacts struct {
	HasTagger   bool
	Tags        []gotreesitter.Tag
	Definitions []DefinitionSpan
	Calls       []CallReference
	Units       []StructuralUnit
	Callables   []CallableFact
	// Embedded holds the declarations of the scripts in a page or component.
	// Definitions are the host's own.
	Embedded []EmbeddedDeclarations
	Gaps     []EmbeddedGap
}

// AnalyzeTree borrows a live, exclusively held tree for the duration of the
// call. Its owner must release it. No host parse is performed. NavigationFacts
// may parse embedded scripts and styles. Errors never return partial facts.
func AnalyzeTree(ctx context.Context, entry grammars.LangEntry, tree *gotreesitter.Tree, scope FactScope) (facts TreeFacts, err error) {
	size := 0
	defer func() {
		if recovered := recover(); recovered != nil {
			facts, err = TreeFacts{}, analysisPanic(entry.Name, size, recovered)
		}
	}()
	if tree == nil || tree.RootNode() == nil || entry.Language == nil {
		return TreeFacts{}, errors.New("repomap: live tree matching the registered grammar required")
	}
	size = len(tree.Source())
	if failure := tsparse.CancellationFailure(ctx, entry.Name, size); failure != nil {
		return TreeFacts{}, failure
	}
	if scope != DefinitionFacts && scope != NavigationFacts {
		return TreeFacts{}, errors.New("repomap: unknown fact scope")
	}
	slot := defaultTaggerCache.slot(entry)
	if tree.Language() != slot.language {
		return TreeFacts{}, errors.New("repomap: incompatible grammar")
	}
	if failure := slot.failure(entry.Name, size); failure != nil {
		return TreeFacts{}, failure
	}
	if slot.noTagger {
		return TreeFacts{}, nil
	}
	facts, failure := slot.extract(ctx, entry.Name, tree, scope)
	if failure != nil {
		return TreeFacts{}, failure
	}
	return facts, nil
}

func analysisPanic(name string, size int, recovered any) *tsparse.Failure {
	cause := fmt.Errorf("source analysis panic: %v", recovered)
	return &tsparse.Failure{Reason: "panic", Language: name, SourceBytes: size, Cause: cause, Detail: cause.Error()}
}

func (s *taggerSlot) failure(name string, size int) *tsparse.Failure {
	if s.err == nil {
		return nil
	}
	return &tsparse.Failure{Reason: "tagger_configuration", Language: name, SourceBytes: size, Cause: s.err, Detail: s.err.Error()}
}

func (s *taggerSlot) extract(ctx context.Context, name string, tree *gotreesitter.Tree, scope FactScope) (TreeFacts, *tsparse.Failure) {
	src := tree.Source()
	facts := TreeFacts{HasTagger: true, Tags: tagTreeWithQuery(s.query, tree)}
	facts.Definitions = definitionSpans(facts.Tags)
	if scope == NavigationFacts {
		return facts.navigation(ctx, name, tree, nil)
	}
	return facts, tsparse.CancellationFailure(ctx, name, len(src))
}

func (facts TreeFacts) navigation(ctx context.Context, name string, tree *gotreesitter.Tree, region RegionVisitor) (TreeFacts, *tsparse.Failure) {
	src := tree.Source()
	if ctx.Err() == nil {
		lang := tree.Language()
		facts.Calls = callReferences(name, lang, tree, src, facts.Tags, facts.Definitions)
		var embedded embeddedAnalysis
		facts.Units, embedded = extractStructuralUnits(ctx, name, lang, tree, src, facts.Definitions, region)
		if embedded.failure != nil {
			return TreeFacts{}, embedded.failure
		}
		if ctx.Err() == nil {
			facts.Callables = extractCallableFacts(name, lang, tree, src, facts.Definitions)
			facts.Calls = append(facts.Calls, embedded.calls...)
			facts.Callables = append(facts.Callables, embedded.callables...)
			facts.Embedded = embedded.declarations
			facts.Gaps = embedded.gaps
		}
	}
	return facts, tsparse.CancellationFailure(ctx, name, len(src))
}
