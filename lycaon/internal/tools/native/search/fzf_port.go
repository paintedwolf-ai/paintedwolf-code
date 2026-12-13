package search

import (
	"bytes"
	"context"
	"errors"
	"io"

	fzf "github.com/junegunn/fzf/src"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/native/fzfhost"
)

// HostFzfEffectPort implements FzfEffectPort for portable command fzf
// invocations that carry host effects (such as --history in filter mode) while
// preserving no-terminal refusal for interactive-only effect modes.
// All file and permission checks delegate to fzfhost.HostAuthority backed by
// the invocation's real ToolContext and ProgramPaths (no default booleans).
type HostFzfEffectPort struct {
	Cwd string
}

// RunEffect enforces host effect authorization through the real host permission
// and held-path owners before running any effect-capable fzf invocation on the
// portable command path.
func (p *HostFzfEffectPort) RunEffect(ctx context.Context, req FzfEffectRequest) (toolcontract.ProducerResult, error) {
	if req.Options == nil {
		return toolcontract.ProducerResult{Status: 2, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.NoEffect}, errors.New("fzf options required")
	}
	cwd := p.Cwd
	if cwd == "" && req.Paths != nil {
		cwd = req.Paths.Cwd().Abs
	}
	if cwd == "" {
		cwd = req.ToolContext.ActiveRootPath()
	}

	// Non-filter effect-capable modes require an interactive terminal surface.
	if req.Options.Filter == nil {
		return toolcontract.ProducerResult{
				Status:          2,
				Terminal:        toolcontract.ProducerFailed,
				EffectCertainty: toolcontract.NoEffect,
			}, &toolrejection.ToolReject{
				Code: "FZF_TERMINAL_REQUIRED",
				Data: map[string]any{
					"reason":  "interactive_effect_requires_terminal",
					"reasons": req.Classification.Reasons,
				},
			}
	}

	hostAuth := fzfhost.NewHostAuthority(fzfhost.HostAuthorityConfig{
		ToolContext: req.ToolContext,
		Paths:       req.Paths,
		AllowedRoot: cwd,
	})

	// Filter mode with --history: verify live host write authority via held-path
	// owner BEFORE running filter or persisting query.
	var historyPath string
	if req.Options.HistoryPath != "" {
		if _, err := hostAuth.AuthorizeHistory(ctx, req.Options.HistoryPath, true); err != nil {
			var ref *fzfhost.RefusalError
			if errors.As(err, &ref) {
				return toolcontract.ProducerResult{
						Status:          2,
						Terminal:        toolcontract.ProducerFailed,
						EffectCertainty: toolcontract.NoEffect,
					}, &toolrejection.ToolReject{
						Code: ref.Code,
						Data: map[string]any{
							"effect": ref.Effect,
							"reason": ref.Reason,
							"detail": ref.Detail,
						},
					}
			}
			return toolcontract.ProducerResult{Status: 2, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.NoEffect}, err
		}
		historyPath = req.Options.HistoryPath
	}

	matcher, err := fzf.NewHostMatcher(req.Options, *req.Options.Filter)
	if err != nil {
		return toolcontract.ProducerResult{Status: 2, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.NoEffect}, err
	}
	data, err := io.ReadAll(req.Streams.Input)
	if err != nil {
		return toolcontract.ProducerResult{Status: 2, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.NoEffect}, err
	}
	delim := byte('\n')
	if req.Options.ReadZero {
		delim = 0
	}
	sep := "\n"
	if req.Options.PrintZero {
		sep = "\x00"
	}
	slab := fzf.NewHostSlab()
	var ansiState *fzf.HostANSIState
	if req.Options.Ansi {
		ansiState = &fzf.HostANSIState{}
	}

	parts := bytes.Split(data, []byte{delim})
	if len(parts) > 0 && len(parts[len(parts)-1]) == 0 {
		parts = parts[:len(parts)-1]
	}
	matched := false
	for i, raw := range parts {
		res := matcher.Match(raw, int32(i), slab, ansiState)
		if !res.Matched {
			continue
		}
		matched = true
		if _, werr := io.WriteString(req.Streams.Output, res.Output+sep); werr != nil {
			return toolcontract.ProducerResult{Status: 2, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.NoEffect}, werr
		}
	}

	if historyPath != "" && *req.Options.Filter != "" {
		if err := hostAuth.AppendHistoryLine(ctx, historyPath, *req.Options.Filter, req.Options.HistoryMax); err != nil {
			return toolcontract.ProducerResult{Status: 2, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectUnknown}, err
		}
	}

	status := 0
	if !matched {
		status = 1
	}
	certainty := toolcontract.NoEffect
	if historyPath != "" {
		certainty = toolcontract.EffectCompleted
	}
	return toolcontract.ProducerResult{
		Status:           status,
		Terminal:         toolcontract.ProducerCompleted,
		EffectCertainty:  certainty,
		PublicationBasis: toolcontract.NativeComparisonPublication,
	}, nil
}
