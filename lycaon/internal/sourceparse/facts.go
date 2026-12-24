package sourceparse

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/sourcegraph/filefacts"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/tsparse"
)

// Language recognizes a file's language as an outline does.
func Language(ctx context.Context, name string, head []byte) string {
	return filekind.Language(ctx, filekind.DetectReq{Filename: name, HeadSample: head, Mode: filekind.DepthDeep})
}

// Facts is what a file says by itself. It is nil for a file without a known
// language and when reading stopped before it ended.
func (p *Parser) Facts(ctx context.Context, name string, src []byte) *filefacts.File {
	head := src[:min(len(src), filekind.HeadBytes)]
	f := graph.File{Path: name, Lang: Language(ctx, name, head), Size: int64(len(src))}
	if f.Lang == "" {
		return nil
	}
	facts := p.readFacts(ctx, f, src)
	if facts != nil {
		facts.Stated, _ = filekind.StatesLanguage(ctx, name, func() ([]byte, error) { return head, nil })
	}
	return facts
}

// readFacts is nil when reading stopped before it ended.
func (p *Parser) readFacts(ctx context.Context, f graph.File, src []byte) *filefacts.File {
	facts, err := p.fileFacts(ctx, f, src)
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

func (p *Parser) fileFacts(ctx context.Context, f graph.File, src []byte) (*filefacts.File, error) {
	syn, err := p.Parse(ctx, f, src)
	if err != nil {
		return nil, err
	}
	return graph.FileFacts(ctx, f, src, syn)
}
