package events

import (
	"cmp"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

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
	if p.closedActivities.has(sessionID, activityID) {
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
	p.closedActivities.add(sessionID, activityID, func(sid string) bool { return len(p.activities[sid]) > 0 })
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

func cloneLLMCall(event api.LLMCallEvent) api.LLMCallEvent {
	if event.CoordinatorLoop != nil {
		cp := *event.CoordinatorLoop
		event.CoordinatorLoop = &cp
	}
	if event.StartedAt != nil {
		t := *event.StartedAt
		event.StartedAt = &t
	}
	if event.NextRetryAt != nil {
		t := *event.NextRetryAt
		event.NextRetryAt = &t
	}
	return event
}

func (p *Publisher) observeLLMCall(event api.LLMCallEvent) (api.LLMCallEvent, bool) {
	p.llmCallsMu.Lock()
	defer p.llmCallsMu.Unlock()
	if event.SessionID == "" {
		event.Epoch, event.Seq = p.order.next()
		return event, true
	}
	if event.CallID != "" && p.closedLLMCalls.has(event.SessionID, event.CallID) {
		// Reject late callbacks for a terminated or replaced call before
		// assigning a sequence or mutating the active snapshot.
		return event, false
	}
	event.Epoch, event.Seq = p.order.next()
	if event.Status == api.LLMCallStatusActive {
		if p.llmCalls == nil {
			p.llmCalls = make(map[string]api.LLMCallEvent)
		}
		if cur, ok := p.llmCalls[event.SessionID]; ok && cur.CallID != "" && cur.CallID != event.CallID {
			p.closeLLMCallLocked(event.SessionID, cur.CallID)
		}
		p.llmCalls[event.SessionID] = cloneLLMCall(event)
		return event, true
	}
	p.closeLLMCallLocked(event.SessionID, event.CallID)
	if cur, ok := p.llmCalls[event.SessionID]; ok && (cur.CallID == event.CallID || event.CallID == "") {
		delete(p.llmCalls, event.SessionID)
	}
	return event, true
}

func (p *Publisher) closeLLMCallLocked(sessionID, callID string) {
	if callID == "" {
		return
	}
	p.closedLLMCalls.add(sessionID, callID, func(sid string) bool {
		_, active := p.llmCalls[sid]
		return active
	})
}

// SessionLLMCallSnapshot atomically returns the active logical model call (if
// any), the publisher's current sequence floor, and its epoch identifier.
func (p *Publisher) SessionLLMCallSnapshot(sessionID string) (active *api.LLMCallEvent, seq int64, epoch string) {
	if p == nil {
		return nil, 0, ""
	}
	p.llmCallsMu.Lock()
	defer p.llmCallsMu.Unlock()
	epoch, seq = p.order.floor()
	if ev, ok := p.llmCalls[strings.TrimSpace(sessionID)]; ok {
		cp := cloneLLMCall(ev)
		active = &cp
	}
	return active, seq, epoch
}
