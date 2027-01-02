package history

import (
	"context"

	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/scopedstore"
	"github.com/lycaon/lycaon/pkg/api"
)

// refusedSize is what a provider's refusal of a request's size established.
type refusedSize struct {
	providerID string
	model      string
	// window is the capacity the provider named. It holds for later requests.
	window int
	// retryInput bounds only the retry, after a refusal that named no capacity.
	retryInput int
}

// refusedSizes holds the last refusal of each session.
type refusedSizes struct {
	held scopedstore.LRU[refusedSize]
}

// ObserveRefusedSize records that a provider refused a request of input
// estimated tokens, and the capacity it named, if any.
func (m *Service) ObserveRefusedSize(sessionID, providerID, model string, window, input int) {
	m.refusals.observe(sessionID, refusedSize{providerID: providerID, model: model, window: window}, input)
}

func (m *Service) refused(ctx context.Context, sess *api.Session) refusedSize {
	if m == nil || sess == nil {
		return refusedSize{}
	}
	providerID, model := m.Model(ctx, sess)
	return m.refusals.by(sess.ID, providerID, model)
}

func (s *refusedSizes) observe(sessionID string, refused refusedSize, input int) {
	if sessionID == "" {
		return
	}
	if refused.window <= 0 {
		refused.window = s.by(sessionID, refused.providerID, refused.model).window
		refused.retryInput = max(1, input/2)
	}
	s.held.Store(sessionID, refused)
}

// by returns what the refusals of this provider and model established.
func (s *refusedSizes) by(sessionID, providerID, model string) refusedSize {
	refused, ok := s.held.Load(sessionID)
	if !ok || refused.providerID != providerID || refused.model != model {
		return refusedSize{}
	}
	return refused
}

// retryFitted ends the bound that only the retry carries.
func (s *refusedSizes) retryFitted(sessionID string) {
	if refused, ok := s.held.Load(sessionID); ok && refused.retryInput > 0 {
		refused.retryInput = 0
		s.held.Store(sessionID, refused)
	}
}

// within lowers cfg to the capacity the provider named.
func (r refusedSize) within(cfg compaction.CompactionConfig) compaction.CompactionConfig {
	known := cfg.ModelContextWindow
	if r.window <= 0 || known > 0 && r.window >= known {
		return cfg
	}
	if known > 0 {
		cfg.HardCeilingTokens = cfg.HardCeilingTokens * r.window / known
		cfg.TargetTokens = cfg.TargetTokens * r.window / known
	}
	cfg.ModelContextWindow = r.window
	return cfg
}
