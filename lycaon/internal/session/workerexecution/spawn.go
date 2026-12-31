package workerexecution

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/session/tree"
	"github.com/lycaon/lycaon/internal/session/workercloseout"
	"github.com/lycaon/lycaon/pkg/api"
)

// SpawnChild creates a child session whose messages stay isolated from the parent.
func (m *Service) SpawnChild(ctx context.Context, parentID string, req api.SpawnChildRequest) (*api.Session, error) {
	parent, err := m.sessionStore.Get(ctx, parentID)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(req.Prompt) != "" {
		req.Prompt = guidance.StripHostBlocks(req.Prompt)
	}
	var child *api.Session
	err = m.gate.WithSessionTreeAdmission(ctx, parentID, func() error {
		parentUntrusted, untrustedErr := m.evidenceStore.SessionUntrustedContentResult(ctx, parentID)
		if untrustedErr != nil {
			return fmt.Errorf("read parent untrusted-content state: %w", untrustedErr)
		}
		parentSecret, exposureErr := m.evidenceStore.SessionSecretExposure(ctx, parentID)
		if exposureErr != nil {
			return fmt.Errorf("read parent secret-exposure state: %w", exposureErr)
		}
		var roots []string
		if m.router != nil {
			var err error
			roots, err = m.workspace.SettingsRoots(ctx, parent)
			if err != nil {
				return err
			}
		}
		var createErr error
		child, createErr = m.sessionStore.CreateChild(ctx, parent, req)
		if createErr != nil {
			return createErr
		}
		rollbackChild := func(cause error) error {
			deleteErr := m.sessionStore.Delete(context.WithoutCancel(ctx), child.ID)
			child = nil
			if deleteErr != nil {
				return errors.Join(cause, fmt.Errorf("remove partially initialized child: %w", deleteErr))
			}
			return cause
		}
		if err := m.assignWorkerModel(ctx, roots, child); err != nil {
			return rollbackChild(err)
		}
		if parentUntrusted || req.Copied {
			if err := m.evidenceStore.SeedUntrustedContent(ctx, child.ID); err != nil {
				return rollbackChild(fmt.Errorf("inherit untrusted-content state: %w", err))
			}
			child.UntrustedContent = true
		}
		if parentSecret {
			if err := m.evidenceStore.SeedSecretExposure(ctx, child.ID); err != nil {
				return rollbackChild(fmt.Errorf("inherit secret-exposure state: %w", err))
			}
		}
		m.injectWorkerKickOnSpawn(ctx, child)
		return nil
	})
	if err != nil {
		return nil, err
	}
	m.gate.Know(child.ID, tree.Root(child))
	return child, nil
}

// A worker keeps one pool assignment across completions and host restarts.
func (m *Service) assignWorkerModel(ctx context.Context, overlayRoots []string, child *api.Session) error {
	if m.router == nil {
		return nil
	}
	selection, err := m.router.WithOverlayRoots(overlayRoots).Select(ctx)
	if err != nil {
		return fmt.Errorf("select worker model: %w", err)
	}
	if err := m.sessionStore.UpdateSession(ctx, child.ID, func(s *api.Session) {
		s.ProviderID, s.Model = selection.ProviderID, selection.Model
	}); err != nil {
		return fmt.Errorf("save worker model: %w", err)
	}
	child.ProviderID, child.Model = selection.ProviderID, selection.Model
	return nil
}

func (m *Service) injectWorkerKickOnSpawn(ctx context.Context, child *api.Session) {
	if m == nil || child == nil || m.prompts == nil {
		return
	}
	data := map[string]string{
		"agent_type": strings.TrimSpace(child.AgentType),
		"leg_id":     "",
		"phase_id":   "",
	}
	if m.workerContext != nil {
		if legCtx, err := m.workerContext.BuildWorkerPromptContext(ctx, child.ID, child); err == nil {
			data["agent_type"] = strings.TrimSpace(legCtx.AgentType)
			data["leg_id"] = strings.TrimSpace(legCtx.LegID)
			data["phase_id"] = strings.TrimSpace(legCtx.PhaseID)
		}
	}
	m.guidance.EmitEager(ctx, child.ID, anchor.WorkerTaskStarted, data)
}

// WorkerSummaryMaxChars is the brief limit for a worker child: the limit of
// the coordinator its report goes to.
func (m *Service) WorkerSummaryMaxChars(ctx context.Context, child *api.Session) (int, error) {
	if child == nil || !child.IsWorkerChild() {
		return 0, errors.New("worker brief limit: session is not a worker child")
	}
	parent, err := m.sessionStore.Get(ctx, strings.TrimSpace(child.ParentSessionID))
	if err != nil {
		return 0, fmt.Errorf("worker brief limit: load parent of %s: %w", child.ID, err)
	}
	return m.limits.WorkerSummaryMaxChars(ctx, parent)
}

// WorkerSummaryFinalizeOpts returns host limits for worker survey bounding after child runs.
func (m *Service) WorkerSummaryFinalizeOpts(ctx context.Context, child *api.Session) (workercloseout.WorkerSummaryFinalizeOpts, error) {
	maxChars, err := m.WorkerSummaryMaxChars(ctx, child)
	if err != nil {
		return workercloseout.WorkerSummaryFinalizeOpts{}, err
	}
	return workercloseout.WorkerSummaryFinalizeOpts{
		MaxChars:          maxChars,
		WorkflowHints:     m.workflowHints,
		RenderWorkerKick:  m.RenderKick,
		NextRequestReader: m.NextRequestReader,
		WorkspaceCheck:    m.WorkspaceCheck,
		Ledger:            m.evidenceStore,
		Pipeline:          m.pipeline,
		DecisionPending:   m.DecisionPending,
	}, nil
}

// DecisionPending reports whether the child is parked on an unanswered
// request_decision.
func (m *Service) DecisionPending(ctx context.Context, childSessionID string) bool {
	if m == nil || m.decisions == nil || strings.TrimSpace(childSessionID) == "" {
		return false
	}
	_, ok, err := m.decisions.Get(ctx, childSessionID)
	return err == nil && ok
}

func (m *Service) RenderKick(ctx context.Context, reader prompts.Reader, kickID string, data map[string]any) (string, error) {
	if m == nil || m.prompts == nil {
		return "", nil
	}
	// kickID is the Binding.render stem queued by Emit / EmitMatch.
	return m.prompts.RenderKick(ctx, reader, strings.TrimSpace(kickID), data)
}

func (m *Service) RenderRepairKick(ctx context.Context, reader prompts.Reader, kickID string, data map[string]any) (string, error) {
	if m == nil || m.prompts == nil {
		return "", nil
	}
	if engine, ok := m.prompts.(interface {
		RenderRepairKick(context.Context, prompts.Reader, string, map[string]any) (string, error)
	}); ok {
		return engine.RenderRepairKick(ctx, reader, kickID, data)
	}
	// Engines without a file graph define their own kick inputs.
	return m.prompts.RenderKick(ctx, reader, kickID, data)
}
