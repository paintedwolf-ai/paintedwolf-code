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

// TreeFacts owns its output. A grammar with no registered query has
// HasTagger=false, distinct from a successful query with zero matches.
type TreeFacts struct {
	HasTagger   bool
	Tags        []gotreesitter.Tag
	Definitions []DefinitionSpan
	Calls       []CallReference
	Units       []StructuralUnit
	Callables   []CallableFact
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
		return facts.navigation(ctx, name, tree)
	}
	return facts, tsparse.CancellationFailure(ctx, name, len(src))
}

func (facts TreeFacts) navigation(ctx context.Context, name string, tree *gotreesitter.Tree) (TreeFacts, *tsparse.Failure) {
	src := tree.Source()
	if ctx.Err() == nil {
		lang := tree.Language()
		facts.Calls = callReferences(name, lang, tree, src, facts.Tags, facts.Definitions)
		var embedded embeddedAnalysis
		facts.Units, embedded = extractStructuralUnits(ctx, name, lang, tree, src, facts.Definitions)
		if embedded.exhausted {
			return TreeFacts{}, &tsparse.Failure{Reason: string(gotreesitter.ParseStopIterationLimit), Language: name, SourceBytes: len(src), Detail: "embedded analysis limit"}
		}
		if ctx.Err() == nil {
			facts.Callables = extractCallableFacts(name, lang, tree, src, facts.Definitions)
			facts.Calls = append(facts.Calls, embedded.calls...)
			facts.Callables = append(facts.Callables, embedded.callables...)
		}
	}
	return facts, tsparse.CancellationFailure(ctx, name, len(src))
}
