package fzfhost

import (
	"context"
	"io"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

const defaultMaxHistoryBytes int64 = 1 << 20

// HostAuthorityConfig wires fzf filter-mode --history setup to the host
// permission and held-path owners. Tool names the invoking tool in write-scope
// rejections; without WriteHistory, history writes refuse.
type HostAuthorityConfig struct {
	ToolContext     tools.ToolContext
	Paths           *projectpaths.ProgramPaths
	AllowedRoot     string
	MaxHistoryBytes int64
	Tool            string
	WriteHistory    HistoryWriter
}

// HostAuthority enforces host permissions and held-path writes for fzf
// filter-mode --history setup.
type HostAuthority struct {
	cfg HostAuthorityConfig
}

// NewHostAuthority constructs a host-backed history authorizer.
func NewHostAuthority(cfg HostAuthorityConfig) *HostAuthority {
	if cfg.MaxHistoryBytes <= 0 {
		cfg.MaxHistoryBytes = defaultMaxHistoryBytes
	}
	return &HostAuthority{cfg: cfg}
}

// CheckCurrentAuthority verifies that the session context and roots remain valid.
func (h *HostAuthority) CheckCurrentAuthority(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if reject := tools.ValidateRootsCurrent(h.cfg.ToolContext); reject != nil {
		return &RefusalError{
			Code:   policycode.FzfHistoryRefused,
			Effect: "history",
			Reason: "root_detached",
			Detail: reject.Error(),
		}
	}
	return nil
}

func readBoundFileLimited(bound projectpaths.BoundPath, maxBytes int64) ([]byte, error) {
	shared, err := bound.OpenSharedRoot()
	if err != nil {
		return nil, err
	}
	defer func() { _ = shared.Close() }()
	f, err := bound.OpenWithRoot(shared)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, &RefusalError{
			Code:   policycode.FzfHistoryRefused,
			Effect: "history",
			Reason: "history_budget_exceeded",
		}
	}
	return data, nil
}
