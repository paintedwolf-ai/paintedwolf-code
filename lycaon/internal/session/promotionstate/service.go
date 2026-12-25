// Package promotionstate plans how the open results of a chat land, and keeps the
// one answer to how they merge that every reader takes.
package promotionstate

import (
	"context"

	"github.com/lycaon/lycaon/internal/overlayplan"
	"github.com/lycaon/lycaon/internal/scopedstore"
)

type Service struct {
	planSources PlanSources
	storedPaths scopedstore.LRU[map[storedKey][]overlayplan.Path]
	looks       *looks
	observe     func(ctx context.Context, sessionID string, plan overlayplan.Plan)
}

func New() *Service { return &Service{looks: newLooks()} }

// SetLanding names what tries landings.
func (m *Service) SetLanding(landing Landing) { m.looks.landing = landing }

// SetRepublish names what publishes a chat's board again once its results were judged.
func (m *Service) SetRepublish(publish func(ctx context.Context, projectID, sessionID string)) {
	m.looks.republish = publish
}

// SetObserver names what follows the plan of every published board.
func (m *Service) SetObserver(observe func(ctx context.Context, sessionID string, plan overlayplan.Plan)) {
	m.observe = observe
}

// Forget ends the looks at a chat and drops what is known of its results.
func (m *Service) Forget(sessionID string) {
	m.storedPaths.Delete(sessionID)
	m.looks.forget(sessionID)
}

// Close ends every look and waits for them.
func (m *Service) Close() { m.looks.close() }
