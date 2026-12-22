package contextpreparation

import (
	"encoding/json"

	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/pkg/api"
)

var promptChangingTopics = map[api.EventTopic]bool{
	api.EventTopicMessage:       true,
	api.EventTopicWorkflow:      true,
	api.EventTopicSourceChanged: true,
	api.EventTopicSettings:      true,
	api.EventTopicProviders:     true,
	api.EventTopicModelPolicy:   true,
}

// Observe receives committed publications without becoming a presence subscriber.
func (s *Service) Observe(topic api.EventTopic, key events.PublishKey, data any) {
	if s == nil {
		return
	}
	if promptChangingTopics[topic] {
		s.Changed(key.Session, key.Project)
		return
	}
	if topic != api.EventTopicSession {
		return
	}
	var event api.SessionEvent
	switch value := data.(type) {
	case api.SessionEvent:
		event = value
	case *api.SessionEvent:
		if value == nil {
			return
		}
		event = *value
	default:
		encoded, err := json.Marshal(data)
		if err != nil || json.Unmarshal(encoded, &event) != nil {
			return
		}
	}
	if s.observeSessionActivity(event) {
		return
	}
	if event.Action == api.SessionEventActionDeleted || event.Status != api.SessionStatusIdle || event.PromptPending {
		s.Suspend(event.ID, event.Action == api.SessionEventActionDeleted)
	} else {
		s.Retry(event.ID)
	}
}

// Foreground turns in any chat share the one native checkpoint. Hold Home work
// until the last one settles, then reconsider the prefix even if its key matches.
func (s *Service) observeSessionActivity(event api.SessionEvent) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped || event.ID == "" {
		return false
	}
	busy := event.Action != api.SessionEventActionDeleted && (event.Status == api.SessionStatusBusy || event.PromptPending)
	wasBusy := s.activeSessions[event.ID]
	if busy && !wasBusy {
		if s.activeSessions == nil {
			s.activeSessions = make(map[string]bool)
		}
		s.activeSessions[event.ID] = true
	} else if !busy && wasBusy {
		delete(s.activeSessions, event.ID)
	} else {
		return s.focus.Home
	}
	if !s.focus.Home {
		return false
	}
	s.invalidateLocked()
	s.suspended = len(s.activeSessions) != 0
	s.wakeLocked()
	return true
}
