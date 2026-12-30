package eventing

import (
	"context"
	"log/slog"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/pkg/api"
)

// sourceIndexCoverageObserver publishes each root's coverage change as a
// source_index event. Coverage is rebuilt on demand, so the event is not durable.
// Non-UUID project or root identifiers (unregistered folders, view-private
// surrogates) are internal catalog keys and have no wire event.
func sourceIndexCoverageObserver(ctx context.Context, hub events.EventHub) func(sourcecatalog.CoverageChange) {
	return func(change sourcecatalog.CoverageChange) {
		if _, err := uuid.Parse(change.RootID); err != nil {
			return
		}
		status := change.Status
		if err := hub.Publish(ctx, api.EventTopicSourceIndex,
			events.PublishKey{Project: change.ProjectID, Facet: change.RootID, EntityRevision: status.Revision},
			api.SourceIndexCoverageEvent{
				ProjectID:         change.ProjectID,
				RootID:            change.RootID,
				State:             sourceIndexState(status.State),
				DiscoveryComplete: status.Complete,
				Refreshing:        status.Refreshing,
				Revision:          status.Revision,
				Error:             status.Error,
			}); err != nil {
			slog.WarnContext(ctx, "publish source index coverage event failed", "project_id", change.ProjectID, "root_id", change.RootID, "error", err)
		}
	}
}

func sourceIndexState(state sourcecatalog.State) api.SourceIndexState {
	switch state {
	case sourcecatalog.StateReady:
		return api.SourceIndexStateReady
	case sourcecatalog.StateFailed:
		return api.SourceIndexStateFailed
	default:
		return api.SourceIndexStateWarming
	}
}
