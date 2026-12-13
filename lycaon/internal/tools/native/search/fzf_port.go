package search

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	fzf "github.com/junegunn/fzf/src"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools/native/fzfhost"
)

// HostFzfEffectPort implements FzfEffectPort for portable command fzf
// invocations that carry host effects (such as --history in filter mode) while
// preserving no-terminal refusal for interactive-only effect modes.
type HostFzfEffectPort struct {
	Authorizer fzfhost.EffectAuthorizer
	Cwd        string
}

// RunEffect enforces option-file revision binding and host effect authorization
// before running any effect-capable fzf invocation on the portable command path.
func (p *HostFzfEffectPort) RunEffect(ctx context.Context, req FzfEffectRequest) (toolcontract.ProducerResult, error) {
	if req.Options == nil {
		return toolcontract.ProducerResult{Status: 2, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.NoEffect}, errors.New("fzf options required")
	}
	cwd := p.Cwd
	if cwd == "" {
		cwd = req.ToolContext.ActiveRootPath()
	}
	auth := p.Authorizer
	if auth == nil {
		auth = fzfhost.NewDefaultAuthorizer(fzfhost.PolicyConfig{
			AllowedRoot:       cwd,
			AllowHistoryRead:  true,
			AllowHistoryWrite: true,
		})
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

	// Filter mode with --history: authorize history path, run filter, then persist query.
	var historyResolved string
	if req.Options.HistoryPath != "" {
		resolved, err := auth.AuthorizeHistory(ctx, req.Options.HistoryPath, true)
		if err != nil {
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
		historyResolved = resolved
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

	if historyResolved != "" && *req.Options.Filter != "" && cwd != "" {
		if err := appendAdmittedHistory(cwd, historyResolved, *req.Options.Filter, req.Options.HistoryMax); err != nil {
			return toolcontract.ProducerResult{Status: 2, Terminal: toolcontract.ProducerFailed, EffectCertainty: toolcontract.EffectUnknown}, err
		}
	}

	status := 0
	if !matched {
		status = 1
	}
	certainty := toolcontract.NoEffect
	if historyResolved != "" {
		certainty = toolcontract.EffectCompleted
	}
	return toolcontract.ProducerResult{
		Status:           status,
		Terminal:         toolcontract.ProducerCompleted,
		EffectCertainty:  certainty,
		PublicationBasis: toolcontract.NativeComparisonPublication,
	}, nil
}

func appendAdmittedHistory(root, resolved, entry string, maxSize int) error {
	var existing []string
	if data, err := os.ReadFile(resolved); err == nil {
		if trimmed := strings.Trim(string(data), "\n"); trimmed != "" {
			existing = strings.Split(trimmed, "\n")
		}
	}
	existing = append(existing, entry)
	if maxSize > 0 && len(existing) > maxSize {
		existing = existing[len(existing)-maxSize:]
	}
	rel, err := filepath.Rel(root, resolved)
	if err != nil {
		return fmt.Errorf("history path relative to root: %w", err)
	}
	content := strings.Join(existing, "\n") + "\n"
	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: root, Rel: rel},
		Source:   bytes.NewReader([]byte(content)),
		Mode:     0o600,
	})
	return err
}
