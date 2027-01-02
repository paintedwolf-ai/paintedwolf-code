package stream

import (
	"strings"
	"sync"

	"github.com/lycaon/lycaon/pkg/api"
)

type activeStreamState struct {
	mu        sync.RWMutex
	bySession map[string]string // sessionID -> streaming message id
	tokens    map[string]int    // sessionID -> generating-token estimate
}

func (s *activeStreamState) set(sessionID, messageID string, generatingTokens int) {
	if s == nil {
		return
	}
	sessionID = strings.TrimSpace(sessionID)
	messageID = strings.TrimSpace(messageID)
	if sessionID == "" || messageID == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bySession == nil {
		s.bySession = make(map[string]string)
	}
	if s.tokens == nil {
		s.tokens = make(map[string]int)
	}
	s.bySession[sessionID] = messageID
	s.tokens[sessionID] = generatingTokens
}

func (s *activeStreamState) take(sessionID string) string {
	if s == nil {
		return ""
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	messageID := s.bySession[sessionID]
	delete(s.bySession, sessionID)
	delete(s.tokens, sessionID)
	return messageID
}

func (s *activeStreamState) messageID(sessionID string) string {
	if s == nil {
		return ""
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.bySession[sessionID]
}

func (s *activeStreamState) generatingTokens(sessionID string) int {
	if s == nil {
		return 0
	}
	sessionID = strings.TrimSpace(sessionID)
	if sessionID == "" {
		return 0
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.tokens[sessionID]
}

func (m *State) SetActive(sessionID, messageID string, generatingTokens int) {
	m.activeStream.set(sessionID, messageID, generatingTokens)
}

// Finish ends the session's live stream.
func (m *State) Finish(sessionID string) {
	m.signalDone(m.activeStream.take(sessionID))
}

func (m *State) ActiveMessageID(sessionID string) string {
	return m.activeStream.messageID(sessionID)
}

func (m *State) StampMessages(sessionID string, msgs []api.Message) []api.Message {
	if len(msgs) == 0 {
		return msgs
	}
	out := make([]api.Message, len(msgs))
	for i, msg := range msgs {
		out[i] = m.StampMessage(sessionID, msg)
	}
	return out
}

func (m *State) StampMessage(sessionID string, msg api.Message) api.Message {
	activeID := m.ActiveMessageID(sessionID)
	if activeID != "" && msg.ID == activeID {
		msg.Status = api.MessageLiveStatusStreaming
		msg.GeneratingTokens = m.activeStream.generatingTokens(sessionID)
		if m.hub != nil {
			m.hub.mu.Lock()
			msg.ComposingTokens = m.hub.composing[msg.ID]
			m.hub.mu.Unlock()
		}
	} else {
		msg.Status = api.MessageLiveStatusComplete
		msg.ComposingTokens = 0
	}
	return msg
}

// CacheComposing publishes a count without caching any unaccepted argument content.
func (m *State) CacheComposing(sessionID, messageID string, sampled int) {
	m.SetActive(sessionID, messageID, sampled)
	m.publishComposing(messageID, sampled)
}

func (m *State) publishComposing(messageID string, sampled int) {
	hub := m.hub
	if hub == nil || messageID == "" {
		return
	}
	hub.mu.Lock()
	defer hub.mu.Unlock()
	previous := hub.composing[messageID]
	if previous == sampled {
		return
	}
	hub.composing[messageID] = sampled
	// Reconnect gets the exact count. Limit intermediate live announcements.
	if previous == 0 || sampled == 0 || previous/16 != sampled/16 {
		hub.deliver(messageID, Frame{ComposingTokens: sampled})
	}
}
