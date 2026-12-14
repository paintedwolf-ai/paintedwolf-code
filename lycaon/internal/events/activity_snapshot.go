package events

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

const maxClosedActivitiesPerSession = 256

func cloneActivity(event api.ActivityEvent) api.ActivityEvent {
	event.WaitTriggers = slices.Clone(event.WaitTriggers)
	event.WaitHandles = slices.Clone(event.WaitHandles)
	if event.Progress != nil {
		progress := *event.Progress
		progress.CommandProgram = cloneCommandActivityProgram(event.Progress.CommandProgram)
		event.Progress = &progress
	}
	if event.Indexing != nil {
		indexing := *event.Indexing
		event.Indexing = &indexing
	}
	return event
}

func mergeIndexingMonotonic(prev, next *api.CredentialIndexingProgress) (*api.CredentialIndexingProgress, bool) {
	if next == nil {
		return nil, true
	}
	merged := *next
	if prev == nil {
		return &merged, true
	}
	if prev.StepSequence > 0 && merged.StepSequence > 0 {
		if merged.StepSequence < prev.StepSequence {
			return nil, false
		}
		if merged.StepSequence == prev.StepSequence {
			if merged.DirectoriesVisited < prev.DirectoriesVisited || merged.CredentialFilesRead < prev.CredentialFilesRead {
				return nil, false
			}
		}
	}
	if merged.CumulativeDirectoriesVisited < prev.CumulativeDirectoriesVisited {
		merged.CumulativeDirectoriesVisited = prev.CumulativeDirectoriesVisited
	}
	if merged.CumulativeCredentialFilesRead < prev.CumulativeCredentialFilesRead {
		merged.CumulativeCredentialFilesRead = prev.CumulativeCredentialFilesRead
	}
	return &merged, true
}

func (p *Publisher) observeActivity(event api.ActivityEvent) (api.ActivityEvent, bool) {
	sessionID := strings.TrimSpace(event.SessionID)
	activityID := strings.TrimSpace(event.ActivityID)
	if sessionID == "" || activityID == "" {
		return event, true
	}
	p.activitiesMu.Lock()
	defer p.activitiesMu.Unlock()
	if event.Status == api.ActivityStatusActive {
		if closed := p.closedActivities[sessionID]; closed != nil {
			if _, isClosed := closed[activityID]; isClosed {
				return api.ActivityEvent{}, false
			}
		}
		if p.activities == nil {
			p.activities = make(map[string]map[string]api.ActivityEvent)
		}
		if p.activities[sessionID] == nil {
			p.activities[sessionID] = make(map[string]api.ActivityEvent)
		}
		if existing, ok := p.activities[sessionID][activityID]; ok && event.Indexing != nil {
			merged, ok := mergeIndexingMonotonic(existing.Indexing, event.Indexing)
			if !ok {
				return api.ActivityEvent{}, false
			}
			event.Indexing = merged
		}
		cloned := cloneActivity(event)
		p.activities[sessionID][activityID] = cloned
		return cloned, true
	}
	if p.closedActivities == nil {
		p.closedActivities = make(map[string]map[string]struct{})
	}
	if p.closedActivities[sessionID] == nil {
		p.closedActivities[sessionID] = make(map[string]struct{})
	}
	if len(p.closedActivities[sessionID]) >= maxClosedActivitiesPerSession {
		p.closedActivities[sessionID] = make(map[string]struct{})
	}
	p.closedActivities[sessionID][activityID] = struct{}{}
	delete(p.activities[sessionID], activityID)
	if len(p.activities[sessionID]) == 0 {
		delete(p.activities, sessionID)
	}
	return cloneActivity(event), true
}

// SessionActivities replaces missed activity edges at a bootstrap boundary.
func (p *Publisher) SessionActivities(sessionID string) []api.ActivityEvent {
	if p == nil {
		return nil
	}
	p.activitiesMu.Lock()
	defer p.activitiesMu.Unlock()
	active := p.activities[strings.TrimSpace(sessionID)]
	result := make([]api.ActivityEvent, 0, len(active))
	for _, event := range active {
		result = append(result, cloneActivity(event))
	}
	slices.SortFunc(result, func(a, b api.ActivityEvent) int {
		return strings.Compare(a.ActivityID, b.ActivityID)
	})
	return result
}
