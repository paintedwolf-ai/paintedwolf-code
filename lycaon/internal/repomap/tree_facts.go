package repomap

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// TreeFacts owns its output. A grammar with no registered query has
// HasTagger=false, distinct from a successful query with zero matches.
// For a file with a parse error it holds the declarations that were recognized;
// syntaxhealth says whether there can be more.
type TreeFacts struct {
	HasTagger   bool
	Tags        []gotreesitter.Tag
	Definitions []DefinitionSpan
}

// AnalyzeTree borrows a live, exclusively held tree for the duration of the
// call. Its owner must release it. Errors never return partial facts.
func AnalyzeTree(ctx context.Context, entry grammars.LangEntry, tree *gotreesitter.Tree) (facts TreeFacts, err error) {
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
	facts, failure := slot.extract(ctx, entry.Name, tree)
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

func (s *taggerSlot) extract(ctx context.Context, name string, tree *gotreesitter.Tree) (TreeFacts, *tsparse.Failure) {
	facts := TreeFacts{HasTagger: true, Tags: tagTreeWithQuery(newTreeWalk(ctx, name, tree), s.query, tree)}
	facts.Definitions = definitionSpans(facts.Tags)
	return facts, tsparse.CancellationFailure(ctx, name, len(tree.Source()))
}
