package promptsource

import (
	"context"

	"github.com/lycaon/lycaon/internal/coordinator/promptloop"
	"github.com/lycaon/lycaon/internal/cost"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/history"
	sessionlimits "github.com/lycaon/lycaon/internal/session/limits"
	"github.com/lycaon/lycaon/internal/session/policyindex"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/pkg/api"
)

type Model struct {
	PolicyIndex *policyindex.Service
	Workspace   *sessionscope.Service
	Cost        cost.CostTracker
	History     *history.Service
	LLM         modelcall.LLMClient
	LLMService  *llm.Service
	Limits      *sessionlimits.Service
	scratch     *scratch.Folders
}

// SetScratch supplies read-only session-area lookup for model source context filtering.
func (m *Model) SetScratch(folders *scratch.Folders) { m.scratch = folders }

func (m *Model) Build() promptloop.ModelDeps {
	deps := promptloop.ModelDeps{
		LLM:        m.LLM,
		LLMService: m.LLMService,
		Cost:       m.Cost,
		SessionAreasFor: func(ctx context.Context, sessionID string) projectroot.SessionAreas {
			if m == nil || m.scratch == nil || sessionID == "" {
				return projectroot.SessionAreas{}
			}
			areas, err := m.scratch.SessionAreasFor(ctx, sessionID)
			if err != nil {
				return projectroot.SessionAreas{}
			}
			return areas
		},
	}
	deps.CompactionConfig = m.Limits.Compaction
	if m.History != nil {
		budgetsFor := func() history.RequestBudgets {
			if m.LLMService != nil && m.LLMService.Registry != nil {
				return m.LLMService
			}
			return nil
		}
		deps.FitRequest = func(ctx context.Context, sess *api.Session, rows []api.Message, req modelcall.CompletionRequest) (modelcall.CompletionRequest, error) {
			return m.History.FitRequest(ctx, sess, rows, req, budgetsFor(), m.PolicyIndex)
		}
		deps.PreviewFitRequest = func(ctx context.Context, sess *api.Session, rows []api.Message, req modelcall.CompletionRequest) error {
			return m.History.PreviewFitRequest(ctx, sess, rows, req, budgetsFor())
		}
	}
	deps.RecordCompactionTokenObservation = func(sessionID, providerID, model string, reportedPromptTokens, transcriptEstimate int) {
		if m != nil && m.History != nil {
			m.History.ObserveTokens(sessionID, providerID, model, reportedPromptTokens, transcriptEstimate)
		}
	}
	if m.History != nil {
		deps.RecordRefusedSize = m.History.ObserveRefusedSize
		deps.CompactAfterContextOverflow = func(ctx context.Context, sess *api.Session, rows []api.Message, reportedWindow int) ([]api.Message, error) {
			if sess == nil {
				return rows, nil
			}
			_, err := m.History.ForceCompact(ctx, sess.ID)
			reloaded, loadErr := m.History.Load(ctx, sess)
			if loadErr == nil && len(reloaded) > 0 {
				rows = reloaded
			}
			return rows, err
		}
	}

	return deps
}

// Vision reports whether sess's model accepts images. A worker that is not
// created yet has no model until its spawn assigns one, so it has no vision.
func (m *Model) Vision(ctx context.Context, sess *api.Session) bool {
	if m == nil || m.LLMService == nil || m.LLMService.Registry == nil || m.LLMService.Router == nil || sess == nil {
		return false
	}
	if sess.ID == "" && sess.IsWorkerChild() && sess.Model == "" {
		return false
	}
	overlayRoots, err := m.Workspace.SettingsRoots(ctx, sess)
	if err != nil {
		return false
	}
	router := m.LLMService.Router.WithOverlayRoots(overlayRoots)
	sel, err := router.ResolveSession(ctx, sess)
	if err != nil || sel == nil {
		return false
	}
	return m.LLMService.Registry.ModelHasVision(ctx, sel.ProviderID, sel.Model)
}
