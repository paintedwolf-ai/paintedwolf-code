package sourceparse

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/sourcegraph/filefacts"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/tsparse"
	ts "github.com/odvcencio/gotreesitter"
)

// Language recognizes a file's language as an outline does.
func Language(ctx context.Context, name string, head []byte) string {
	return filekind.Language(ctx, filekind.DetectReq{Filename: name, HeadSample: head, Mode: filekind.DepthDeep})
}

// Facts is what a file says by itself. It is nil when neither the file's name
// nor its first line states a supported language, and when reading stopped
// before it ended.
func (p *Parser) Facts(ctx context.Context, name string, src []byte) *filefacts.File {
	return p.facts(ctx, name, src, nil)
}

// FactsOf is Facts of a file whose tree the caller holds.
func (p *Parser) FactsOf(ctx context.Context, name string, src []byte, tree *ts.Tree, definitions []repomap.DefinitionSpan) *filefacts.File {
	return p.facts(ctx, name, src, &heldTree{tree, definitions})
}

func (p *Parser) facts(ctx context.Context, name string, src []byte, held *heldTree) *filefacts.File {
	head := src[:min(len(src), filekind.HeadBytes)]
	f := graph.File{Path: name, Lang: filekind.Language(ctx, filekind.DetectReq{Filename: name, HeadSample: head}), Size: int64(len(src))}
	if f.Lang == "" {
		return nil
	}
	return p.readFacts(ctx, f, src, held)
}

// readFacts is nil when reading stopped before it ended.
func (p *Parser) readFacts(ctx context.Context, f graph.File, src []byte, held *heldTree) *filefacts.File {
	facts, err := p.fileFacts(ctx, f, src, held)
	var stopped *tsparse.Failure
	switch {
	case err == nil:
		return facts
	case ctx.Err() != nil, errors.As(err, &stopped):
		return nil
	}
	problem := "parse_error"
	switch {
	case filekind.SupportedGrammar(f.Lang) == nil:
		problem = "missing_grammar"
	case len(src) > graph.MaxFileBytes:
		problem = "oversized"
	case errors.Is(err, graph.ErrLimit):
		problem = "resource_limit"
	}
	facts = &filefacts.File{Path: f.Path, Lang: f.Lang, Size: f.Size, Problem: problem}
	if graph.HeaderLanguage(f.Lang) {
		head := src[:min(len(src), graph.MaxHeaderBytes)]
		if syn, err := p.Parse(ctx, f, head); err == nil {
			facts.Header, _ = graph.HeaderPackage(f.Lang, head, syn)
		}
	}
	return facts
}

func (p *Parser) fileFacts(ctx context.Context, f graph.File, src []byte, held *heldTree) (*filefacts.File, error) {
	syn, err := p.parse(ctx, f, src, held)
	if err != nil {
		return nil, err
	}
	return graph.FileFacts(ctx, f, src, syn)
}
