package eventing

import (
	"context"

	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/pkg/api"
)

// sourceIndexCoverageObserver publishes each root's coverage change as a
// source_index event. Coverage is rebuilt on demand, so the event is not durable.
// The hub refuses catalogs keyed by a folder rather than a project.
func sourceIndexCoverageObserver(ctx context.Context, hub events.EventHub) func(sourcecatalog.CoverageChange) {
	return func(change sourcecatalog.CoverageChange) {
		status := change.Status
		_ = hub.Publish(ctx, api.EventTopicSourceIndex,
			events.PublishKey{Project: change.ProjectID},
			api.SourceIndexCoverageEvent{
				ProjectID:         change.ProjectID,
				RootID:            change.RootID,
				State:             sourceIndexState(status.State),
				DiscoveryComplete: status.Complete,
				Refreshing:        status.Refreshing,
				Revision:          status.Revision,
				Error:             status.Error,
			})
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
