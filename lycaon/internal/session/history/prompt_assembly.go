package history

import (
	"context"
	"fmt"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/session/promptassembly"
	"github.com/lycaon/lycaon/pkg/api"
)

func (m *Service) Assemble(ctx context.Context, sess *api.Session, history []api.Message, surfaceID string) ([]api.Message, promptassembly.Report, error) {
	resolvedSess := sess
	if sess != nil {
		projectDir, err := m.Workspace.ActivePath(ctx, sess)
		if err != nil {
			return nil, promptassembly.Report{}, err
		}
		if projectDir != "" {
			copy := *sess
			copy.WorkspacePath = projectDir
			resolvedSess = &copy
		}
	}
	deps := promptassembly.Config{
		SurfaceID: surfaceID,
	}
	if m != nil {
		var err error
		deps.CompactionConfig, err = m.compactionConfig(ctx, sess)
		if err != nil {
			return nil, promptassembly.Report{}, err
		}
	} else {
		deps.CompactionConfig = compaction.DefaultCompactionConfig()
	}
	if sess != nil && sess.IsWorkerChild() {
		deps.CompactionConfig = compaction.WorkerChildCompactionConfig(deps.CompactionConfig)
	}
	if len(history) == 0 {
		return history, promptassembly.Report{}, nil
	}
	history = m.ApplyView(ctx, resolvedSess, history)
	deps.CompactionViewApplied = true
	assembled, report := promptassembly.Assemble(resolvedSess, history, deps)
	return assembled, report, nil
}

// Reload loads canonical messages and returns the dieted projection.
func (m *Service) Reload(ctx context.Context, sessionID string, sess *api.Session, surfaceID string) ([]api.Message, error) {
	if m == nil || (m.sessionStore == nil || m.transcriptStore == nil || m.compactionStore == nil) {
		return nil, fmt.Errorf("session store not configured")
	}
	if sess == nil {
		return nil, fmt.Errorf("session required for reload assemble")
	}
	msgs, err := m.Load(ctx, sess)
	if err != nil {
		return nil, err
	}
	assembled, _, err := m.Assemble(ctx, sess, msgs, surfaceID)
	return assembled, err
}
