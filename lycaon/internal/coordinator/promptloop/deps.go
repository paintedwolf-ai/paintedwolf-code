package promptloop

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/trainingcapture"
	"github.com/lycaon/lycaon/pkg/api"
)

// DoomLoopGuard tracks repetition and structured survey outcomes.
type DoomLoopGuard interface {
	Check(ctx context.Context, sessionID, responseID, tool string, args map[string]any, offered bool, reads *tools.AgentReadBases) (allowed bool, count int, repeatedCode string, err error)
	RecordAttempt(ctx context.Context, sessionID, responseID, tool string, args map[string]any, failure *api.InvocationFailure, mutated bool) error
	RecordSearchOutcome(ctx context.Context, sessionID, tool string, args map[string]any, foundMaterial bool) (int, error)
}

func rootModelRequestSessionID(sess *api.Session, sessionID string) string {
	if sess != nil && strings.TrimSpace(sess.ParentSessionID) != "" {
		return strings.TrimSpace(sess.ParentSessionID)
	}
	return strings.TrimSpace(sessionID)
}

func (l *modelTurn) sessionRoutingClient(sess *api.Session) modelcall.LLMClient {
	client := llm.WithClientDispatch(l.Deps.LLM)
	if l.Deps.LLMService != nil && l.Deps.LLMService.Registry != nil && l.Deps.LLMService.Router != nil {
		client = llm.NewRoutingClient(l.Deps.LLMService.Registry, l.Deps.LLMService.Router, l.Deps.LLM, l.Deps.LLMService.Utility, l.Deps.LLMService.Capacity, l.Deps.LLMService.Refusals, func(ctx context.Context) (*llm.ModelSelection, error) {
			roots, err := l.Context.overlayRootPaths(ctx, sess)
			if err != nil {
				return nil, err
			}
			router := l.Deps.LLMService.Router.WithOverlayRoots(roots)
			return router.ResolveSession(ctx, sess)
		})
	}
	if l.Deps.LLMService != nil && l.Deps.LLMService.Preparation != nil {
		client = l.Deps.LLMService.Preparation.Wrap(client)
	}
	return client
}

// trainingCapturePolicy gives an opted-in collection turn the durable
// transcript policy and the provider registry's offline request rendering.
func (l *modelTurn) trainingCapturePolicy(ctx context.Context, sess *api.Session, reader prompts.Reader) trainingcapture.Policy {
	policy := trainingcapture.Policy{StorageChanges: func(msg api.Message) bool { return l.Projection.storageChanges(ctx, msg) }}
	if l.Deps.LLMService != nil && l.Deps.LLMService.Registry != nil {
		policy.Render = l.Deps.LLMService.Registry.RenderRequest
	}
	if surface := l.Context.Deps.PromptSurface; surface != nil {
		policy.Surface = func(ctx context.Context, offered []string) (trainingcapture.PromptSurface, error) {
			if !reader.Valid() {
				return trainingcapture.PromptSurface{}, fmt.Errorf("request reader unavailable")
			}
			return surface(ctx, sess, reader, offered)
		}
	}
	return policy
}

// providerProfile uses the default driver profile for unknown provider IDs.
func (l *modelTurn) providerProfile(providerID string) providerprofile.Profile {
	if l.Deps.LLMService != nil && l.Deps.LLMService.Registry != nil && strings.TrimSpace(providerID) != "" {
		if p, err := l.Deps.LLMService.Registry.Get(providerID); err == nil && p != nil {
			return p.Profile()
		}
	}
	return providerprofile.Default()
}

func sessionProjectKey(sess *api.Session) string {
	if sess == nil {
		return ""
	}
	return strings.TrimSpace(sess.ProjectID)
}
