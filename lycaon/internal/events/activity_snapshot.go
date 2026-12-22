package events

import (
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/pkg/api"
)

func cloneActivity(event api.ActivityEvent) api.ActivityEvent {
	event.WaitTriggers = slices.Clone(event.WaitTriggers)
	if event.Progress != nil {
		progress := *event.Progress
		progress.CommandProgram = cloneCommandActivityProgram(event.Progress.CommandProgram)
		event.Progress = &progress
	}
	return event
}

func (p *Publisher) observeActivity(event api.ActivityEvent) {
	if event.SessionID == "" || strings.TrimSpace(event.ActivityID) == "" {
		return
	}
	p.activitiesMu.Lock()
	defer p.activitiesMu.Unlock()
	if event.Status == api.ActivityStatusActive {
		if p.activities == nil {
			p.activities = make(map[string]map[string]api.ActivityEvent)
		}
		if p.activities[event.SessionID] == nil {
			p.activities[event.SessionID] = make(map[string]api.ActivityEvent)
		}
		p.activities[event.SessionID][event.ActivityID] = cloneActivity(event)
	} else {
		delete(p.activities[event.SessionID], event.ActivityID)
		if len(p.activities[event.SessionID]) == 0 {
			delete(p.activities, event.SessionID)
		}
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
	slices.SortFunc(result, func(a, b api.ActivityEvent) int {
		return strings.Compare(a.ActivityID, b.ActivityID)
	})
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

const maxTerminatedLLMCallsPerSession = 64

func (p *Publisher) isLLMCallTerminatedLocked(sessionID, callID string) bool {
	if callID == "" {
		return false
	}
	return slices.Contains(p.llmTerminated[sessionID], callID)
}

func (p *Publisher) markLLMCallTerminatedLocked(sessionID, callID string) {
	if callID == "" {
		return
	}
	if p.llmTerminated == nil {
		p.llmTerminated = make(map[string][]string)
	}
	list := p.llmTerminated[sessionID]
	if slices.Contains(list, callID) {
		return
	}
	list = append(list, callID)
	if len(list) > maxTerminatedLLMCallsPerSession {
		list = list[len(list)-maxTerminatedLLMCallsPerSession:]
	}
	p.llmTerminated[sessionID] = list
}

func (p *Publisher) ensureLLMCallEpochLocked() string {
	if p.llmCallEpoch == "" {
		p.llmCallEpoch = uuid.NewString()
	}
	return p.llmCallEpoch
}

func (p *Publisher) observeLLMCall(event api.LLMCallEvent) (api.LLMCallEvent, bool) {
	p.llmCallsMu.Lock()
	defer p.llmCallsMu.Unlock()
	epoch := p.ensureLLMCallEpochLocked()
	if event.SessionID == "" {
		event.Epoch = epoch
		event.Seq = p.llmCallSeq.Add(1)
		return event, true
	}
	if p.isLLMCallTerminatedLocked(event.SessionID, event.CallID) {
		// Reject late callbacks for a terminated or replaced call before
		// assigning a sequence or mutating the active snapshot.
		return event, false
	}
	event.Epoch = epoch
	event.Seq = p.llmCallSeq.Add(1)
	if event.Status == api.LLMCallStatusActive {
		if p.llmCalls == nil {
			p.llmCalls = make(map[string]api.LLMCallEvent)
		}
		if cur, ok := p.llmCalls[event.SessionID]; ok && cur.CallID != "" && cur.CallID != event.CallID {
			p.markLLMCallTerminatedLocked(event.SessionID, cur.CallID)
		}
		p.llmCalls[event.SessionID] = cloneLLMCall(event)
		return event, true
	}
	p.markLLMCallTerminatedLocked(event.SessionID, event.CallID)
	if cur, ok := p.llmCalls[event.SessionID]; ok && (cur.CallID == event.CallID || event.CallID == "") {
		delete(p.llmCalls, event.SessionID)
	}
	return event, true
}

// SessionLLMCallSnapshot atomically returns the active logical model call (if
// any), the publisher's current sequence floor, and its epoch identifier.
func (p *Publisher) SessionLLMCallSnapshot(sessionID string) (active *api.LLMCallEvent, seq int64, epoch string) {
	if p == nil {
		return nil, 0, ""
	}
	p.llmCallsMu.Lock()
	defer p.llmCallsMu.Unlock()
	epoch = p.ensureLLMCallEpochLocked()
	seq = p.llmCallSeq.Load()
	if ev, ok := p.llmCalls[strings.TrimSpace(sessionID)]; ok {
		cp := cloneLLMCall(ev)
		active = &cp
	}
	return active, seq, epoch
}

// SessionLLMCall returns the current active logical model call snapshot for
// sessionID at a bootstrap boundary, or nil when no model call is active.
func (p *Publisher) SessionLLMCall(sessionID string) *api.LLMCallEvent {
	active, _, _ := p.SessionLLMCallSnapshot(sessionID)
	return active
}
