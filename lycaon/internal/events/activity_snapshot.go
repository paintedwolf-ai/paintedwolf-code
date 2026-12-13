package events

import (
	"slices"
	"strings"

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

func (p *Publisher) observeLLMCall(event api.LLMCallEvent) api.LLMCallEvent {
	event.Seq = p.llmCallSeq.Add(1)
	if event.SessionID == "" {
		return event
	}
	p.llmCallsMu.Lock()
	defer p.llmCallsMu.Unlock()
	if event.Status == api.LLMCallStatusActive {
		if p.llmCalls == nil {
			p.llmCalls = make(map[string]api.LLMCallEvent)
		}
		p.llmCalls[event.SessionID] = cloneLLMCall(event)
		return event
	}
	if cur, ok := p.llmCalls[event.SessionID]; ok && (cur.CallID == event.CallID || event.CallID == "") {
		delete(p.llmCalls, event.SessionID)
	}
	return event
}

// SessionLLMCall returns the current active logical model call snapshot for
// sessionID at a bootstrap boundary, or nil when no model call is active.
func (p *Publisher) SessionLLMCall(sessionID string) *api.LLMCallEvent {
	if p == nil {
		return nil
	}
	p.llmCallsMu.Lock()
	defer p.llmCallsMu.Unlock()
	ev, ok := p.llmCalls[strings.TrimSpace(sessionID)]
	if !ok {
		return nil
	}
	cp := cloneLLMCall(ev)
	return &cp
}
