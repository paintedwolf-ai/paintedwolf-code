package events

import (
	"cmp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/google/uuid"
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

// publishOrder assigns the sequence clients use to order and deduplicate
// deliveries. The epoch names this publisher instance, so a host restart that
// resets the sequence also changes the epoch.
type publishOrder struct {
	once  sync.Once
	epoch string
	seq   atomic.Int64
}

func (o *publishOrder) next() (string, int64) {
	o.once.Do(func() { o.epoch = uuid.NewString() })
	return o.epoch, o.seq.Add(1)
}

func isForegroundRole(role api.ActivityCallRole) bool {
	return role == api.ActivityCallRoleCoordinator || role == api.ActivityCallRoleWorker
}

// observeActivity admits one lease edge and returns the edges to deliver in
// order: closures of leases from a superseded foreground attempt, then the
// edge itself. It is the only place stale progress is rejected.
func (p *Publisher) observeActivity(event api.ActivityEvent) []api.ActivityEvent {
	sessionID := strings.TrimSpace(event.SessionID)
	activityID := strings.TrimSpace(event.ActivityID)
	p.activitiesMu.Lock()
	defer p.activitiesMu.Unlock()
	if sessionID == "" || activityID == "" {
		return []api.ActivityEvent{p.stampLocked(event)}
	}
	if event.Status != api.ActivityStatusActive {
		p.closeLocked(sessionID, activityID)
		return []api.ActivityEvent{p.stampLocked(cloneActivity(event))}
	}
	if p.closedActivities[sessionID].has(activityID) {
		return nil
	}
	existing, tracked := p.activities[sessionID][activityID]
	if tracked && event.Indexing != nil {
		merged, ok := mergeIndexingMonotonic(existing.Indexing, event.Indexing)
		if !ok {
			return nil
		}
		event.Indexing = merged
	}
	var out []api.ActivityEvent
	if !tracked {
		out = p.closeSupersededLocked(sessionID, event)
	}
	if p.activities == nil {
		p.activities = make(map[string]map[string]api.ActivityEvent)
	}
	if p.activities[sessionID] == nil {
		p.activities[sessionID] = make(map[string]api.ActivityEvent)
	}
	stamped := p.stampLocked(cloneActivity(event))
	p.activities[sessionID][activityID] = stamped
	return append(out, cloneActivity(stamped))
}

// closeSupersededLocked closes the session's foreground leases that belong to
// an earlier attempt once a lease of a newer attempt opens.
func (p *Publisher) closeSupersededLocked(sessionID string, opening api.ActivityEvent) []api.ActivityEvent {
	attempt := strings.TrimSpace(opening.AttemptID)
	if attempt == "" || !isForegroundRole(opening.Role) {
		return nil
	}
	var superseded []api.ActivityEvent
	for _, lease := range p.activities[sessionID] {
		prior := strings.TrimSpace(lease.AttemptID)
		if prior != "" && prior != attempt && isForegroundRole(lease.Role) {
			superseded = append(superseded, lease)
		}
	}
	slices.SortFunc(superseded, func(a, b api.ActivityEvent) int { return cmp.Compare(a.Seq, b.Seq) })
	out := make([]api.ActivityEvent, 0, len(superseded))
	for _, lease := range superseded {
		p.closeLocked(sessionID, lease.ActivityID)
		lease.Status = api.ActivityStatusDone
		out = append(out, p.stampLocked(cloneActivity(lease)))
	}
	return out
}

func (p *Publisher) stampLocked(event api.ActivityEvent) api.ActivityEvent {
	event.Epoch, event.Seq = p.order.next()
	return event
}

func (p *Publisher) closeLocked(sessionID, activityID string) {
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
	slices.SortFunc(result, func(a, b api.ActivityEvent) int { return cmp.Compare(a.Seq, b.Seq) })
	return result
}
