package events

import (
	"slices"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

const (
	maxClosedActivitiesPerSession = 256
	maxTrackedClosedSessions      = 1024
)

type closedActivityRing struct {
	order []string
	set   map[string]struct{}
}

func (r *closedActivityRing) has(id string) bool {
	if r == nil || r.set == nil {
		return false
	}
	_, ok := r.set[id]
	return ok
}

func (r *closedActivityRing) add(id string) {
	if r.set == nil {
		r.set = make(map[string]struct{})
	}
	// Duplicate terminal edges are a no-op so capacity cannot be emptied.
	if _, exists := r.set[id]; exists {
		return
	}
	if len(r.order) >= maxClosedActivitiesPerSession {
		oldest := r.order[0]
		r.order = r.order[1:]
		delete(r.set, oldest)
	}
	r.order = append(r.order, id)
	r.set[id] = struct{}{}
}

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
		if p.closedActivities[sessionID].has(activityID) {
			return api.ActivityEvent{}, false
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
		p.closedActivities = make(map[string]*closedActivityRing)
	}
	ring := p.closedActivities[sessionID]
	if ring == nil {
		if len(p.closedActivities) >= maxTrackedClosedSessions {
			for sid := range p.closedActivities {
				if sid != sessionID && len(p.activities[sid]) == 0 {
					delete(p.closedActivities, sid)
					if len(p.closedActivities) < maxTrackedClosedSessions {
						break
					}
				}
			}
		}
		ring = &closedActivityRing{}
		p.closedActivities[sessionID] = ring
	}
	ring.add(activityID)
	delete(p.activities[sessionID], activityID)
	if len(p.activities[sessionID]) == 0 {
		delete(p.activities, sessionID)
	}
	return cloneActivity(event), true
}

// ClearSessionActivities reclaims all active and closed activity tracking state
// for sessionID on session teardown.
func (p *Publisher) ClearSessionActivities(sessionID string) {
	if p == nil {
		return
	}
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		return
	}
	p.activitiesMu.Lock()
	defer p.activitiesMu.Unlock()
	delete(p.activities, sid)
	delete(p.closedActivities, sid)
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
