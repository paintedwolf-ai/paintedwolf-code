package search

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/native"
	"github.com/lycaon/lycaon/internal/tools/native/fzfhost"
)

// HostFzfEffectPort implements FzfEffectPort for portable command fzf
// invocations that carry host effects (such as --history in filter mode) while
// preserving no-terminal refusal for interactive-only effect modes.
// All file and permission checks delegate to fzfhost.HostAuthority backed by
// the invocation's real ToolContext and ProgramPaths (no default booleans),
// and filter execution delegates to IS04's single runFzfFilter implementation.
type HostFzfEffectPort struct {
	Cwd string
}

// RunEffect enforces host effect authorization through the real host permission
// and held-path owners, performs authorized history setup matching pinned fzf
// v0.73.1 (creating an empty file if missing, leaving existing content unchanged),
// and routes filtering through IS04's metered runFzfFilter implementation.
func (p *HostFzfEffectPort) RunEffect(ctx context.Context, req FzfEffectRequest) (toolcontract.ProducerResult, error) {
	if req.Options == nil {
		return toolcontract.ProducerResult{Status: 2, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectNone}, errors.New("fzf options required")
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
		res := toolcontract.ProducerResult{
			Status:          2,
			Terminal:        toolcontract.ProducerFailed,
			EffectCertainty: toolcontract.EffectNone,
		}
		rej := &toolrejection.ToolReject{
			Code: policycode.FzfTerminalRequired,
			Data: map[string]any{
				"reason":  "interactive_effect_requires_terminal",
				"reasons": req.Classification.Reasons,
			},
		}
		return res, rej
	}

	hostAuth := fzfhost.NewHostAuthority(fzfhost.HostAuthorityConfig{
		ToolContext:  req.ToolContext,
		Paths:        req.Paths,
		AllowedRoot:  cwd,
		Tool:         "fzf",
		WriteHistory: native.WriteFzfHistory,
	})

	effectCertainty := toolcontract.EffectNone
	if req.Options.HistoryPath != "" {
		created, err := hostAuth.EnsureHistoryFile(ctx, req.Options.HistoryPath)
		if err != nil {
			var ref *fzfhost.RefusalError
			if errors.As(err, &ref) {
				res := toolcontract.ProducerResult{
					Status:          2,
					Terminal:        toolcontract.ProducerFailed,
					EffectCertainty: toolcontract.EffectNone,
				}
				rej := &toolrejection.ToolReject{
					Code: ref.Code,
					Data: map[string]any{
						"effect": ref.Effect,
						"reason": ref.Reason,
						"detail": ref.Detail,
					},
				}
				return res, rej
			}
			return toolcontract.ProducerResult{Status: 2, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectNone}, err
		}
		if created {
			effectCertainty = toolcontract.EffectCompleted
		}
	}

	if req.RunFilter == nil {
		return toolcontract.ProducerResult{Status: 2, Terminal: toolcontract.ProducerFailed, EffectCertainty: effectCertainty}, errors.New("fzf filter runner unavailable")
	}
	if err := req.RunFilter(ctx); err != nil {
		return toolcontract.ProducerResult{Status: 2, Terminal: toolcontract.ProducerFailed, EffectCertainty: effectCertainty}, err
	}
	// runFzfFilter sets inv.status and inv.noMatchPublishes directly; returning
	// zero error lets applyFzfPortResult preserve the filter's exact status.
	return toolcontract.ProducerResult{
		Status:           -1, // sentinel: preserve inv.status set by runFzfFilter
		Terminal:         toolcontract.ProducerCompleted,
		EffectCertainty:  effectCertainty,
		PublicationBasis: toolcontract.NativeComparisonPublication,
	}, nil
}
