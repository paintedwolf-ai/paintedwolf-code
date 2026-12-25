package repomap

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/syntaxhealth"
	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// TreeFacts owns its output. A grammar with no registered query has
// HasTagger=false, distinct from a successful query with zero matches.
// For a file with a parse error it holds the declarations that were recognized.
type TreeFacts struct {
	HasTagger   bool
	Tags        []gotreesitter.Tag
	Definitions []DefinitionSpan
	// FaultLine is the line of the first part that could not be read: text that
	// the parser skipped, a part that it missed, a declaration without a name or
	// a syntax error. Where it is not 0, there can be more declarations.
	FaultLine int
	Health    syntaxhealth.Report
}

// earliest returns the first of the lines that is one.
func earliest(lines ...int) int {
	first := 0
	for _, line := range lines {
		if line > 0 && (first == 0 || line < first) {
			first = line
		}
	}
	return first
}

// startBudget loads what all files of a language share, and starts the time for
// one of them.
func startBudget(ctx context.Context, entry grammars.LangEntry) (within context.Context, stop context.CancelFunc, err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			err = analysisPanic(entry.Name, 0, recovered)
		}
	}()
	if entry.Name == "markdown" { // read without its grammar
		return tsparse.WithBudget(ctx, nil, tsparse.Analysis)
	}
	return tsparse.WithBudget(ctx, defaultTaggerCache.slot(entry).language, tsparse.Analysis)
}

// readFacts reads one text and its facts in one budget. The caller releases the
// reading, also with an error.
func readFacts(ctx context.Context, entry grammars.LangEntry, src []byte) (syntaxhealth.Reading, TreeFacts, error) {
	ctx, stop, err := startBudget(ctx, entry)
	if err != nil {
		return syntaxhealth.Reading{}, TreeFacts{}, err
	}
	defer stop()
	read := syntaxhealth.Read(ctx, entry, src, tsparse.Analysis)
	if failure := read.Report.Failure; failure != nil {
		return read, TreeFacts{}, failure
	}
	facts, err := factsOf(ctx, entry, read)
	return read, facts, err
}

// factsOf borrows a live, exclusively held reading for the duration of the
// call. Its owner must release it. Errors never return partial facts.
func factsOf(ctx context.Context, entry grammars.LangEntry, read syntaxhealth.Reading) (facts TreeFacts, err error) {
	tree, size := read.Tree, len(read.Source)
	defer func() {
		if recovered := recover(); recovered != nil {
			facts, err = TreeFacts{}, analysisPanic(entry.Name, size, recovered)
		}
	}()
	if tree == nil || tree.RootNode() == nil || entry.Language == nil {
		return TreeFacts{}, errors.New("repomap: live tree matching the registered grammar required")
	}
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
		return TreeFacts{Health: read.Report}, nil
	}
	facts, failure := slot.extract(ctx, entry.Name, read)
	if failure != nil {
		return TreeFacts{}, failure
	}
	return facts, nil
}

func analysisPanic(name string, size int, recovered any) *tsparse.Failure {
	cause := fmt.Errorf("source analysis panic: %v", recovered)
	return &tsparse.Failure{Reason: tsparse.ReasonPanic, Language: name, SourceBytes: size, Cause: cause, Detail: cause.Error()}
}

func (s *taggerSlot) failure(name string, size int) *tsparse.Failure {
	if s.err == nil {
		return nil
	}
	return &tsparse.Failure{Reason: tsparse.ReasonQuery, Language: name, SourceBytes: size, Cause: s.err, Detail: s.err.Error()}
}

func (s *taggerSlot) extract(ctx context.Context, name string, read syntaxhealth.Reading) (TreeFacts, *tsparse.Failure) {
	// Names come from the file's own text, not from a corrected one.
	src := read.Tree.Source()
	if len(src) == len(read.Source) {
		src = read.Source
	}
	w := newTreeWalk(ctx, name, read.Tree, src)
	tags, unnamed := tagTreeWithQuery(w, s.query, read.Tree)
	facts := TreeFacts{HasTagger: true, Tags: tags, Health: read.Report, FaultLine: earliest(read.FaultLine, unnamed)}
	facts.Definitions = definitionSpans(facts.Tags, len(read.Source))
	return facts, tsparse.CancellationFailure(ctx, name, len(read.Source))
}
