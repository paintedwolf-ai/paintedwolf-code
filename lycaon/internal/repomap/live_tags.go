package repomap

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/tsparse"
	"github.com/odvcencio/gotreesitter"
	"github.com/odvcencio/gotreesitter/grammars"
)

// LiveTags uses the repository tagger cache on an already parsed tree. The
// caller owns tree lifetime. The zero value is ready for simultaneous use.
type LiveTags struct{ cache taggerCache }

func (t *LiveTags) Extract(entry grammars.LangEntry, tree *gotreesitter.Tree) ([]gotreesitter.Tag, bool, error) {
	slot := t.cache.slot(entry)
	if slot.err != nil || slot.tg == nil {
		return nil, false, slot.err
	}
	slot.mu.Lock()
	defer slot.mu.Unlock()
	return slot.tg.TagTree(tree), true, nil
}

func (*LiveTags) Definitions(tags []gotreesitter.Tag) []DefinitionSpan { return definitionSpans(tags) }

type liveTagsKey struct{}
type TagSource func(context.Context, grammars.LangEntry, []byte) ([]gotreesitter.Tag, bool, error)

// WithTagSource binds a host-controlled live projection to one analysis scope.
func WithTagSource(ctx context.Context, s TagSource) context.Context {
	return context.WithValue(ctx, liveTagsKey{}, s)
}

func sharedTags(ctx context.Context, e grammars.LangEntry, src []byte) (tagParseResult, bool) {
	source, _ := ctx.Value(liveTagsKey{}).(TagSource)
	if source == nil {
		return tagParseResult{}, false
	}
	tags, ok, err := source(ctx, e, src)
	if err == nil {
		return tagParseResult{tags: tags}, ok
	}
	var failure *tsparse.Failure
	if !errors.As(err, &failure) {
		failure = &tsparse.Failure{Cause: err, Language: e.Name, SourceBytes: len(src), Reason: "analysis"}
	}
	return tagParseResult{failure: failure}, true
}
