// Package stream maintains transient session output, replay, and live progress.
package stream

import "sync"

// Frame reports a draft's progress or ends a subscription.
type Frame struct {
	ComposingTokens int
	Done            bool
}

type liveStreamHub struct {
	mu        sync.Mutex
	subs      map[string]map[*liveStreamSubscriber]struct{}
	composing map[string]int
}

type liveStreamSubscriber struct {
	frames chan Frame
	closed bool
}

func (s *liveStreamSubscriber) close() {
	if s == nil || s.closed {
		return
	}
	s.closed = true
	close(s.frames)
}

// deliver replaces the frame a slow reader has not taken yet: only the newest
// one has a use. The hub's lock makes this the only sender.
func (s *liveStreamSubscriber) deliver(frame Frame) {
	if s == nil || s.closed {
		return
	}
	select {
	case <-s.frames:
	default:
	}
	s.frames <- frame
}

func newLiveStreamHub() *liveStreamHub {
	return &liveStreamHub{
		subs:      make(map[string]map[*liveStreamSubscriber]struct{}),
		composing: make(map[string]int),
	}
}

// Subscribe starts with the latest published count.
func (m *State) Subscribe(messageID string) (<-chan Frame, func()) {
	hub := m.hub
	if hub == nil || messageID == "" {
		ch := make(chan Frame)
		close(ch)
		return ch, func() {}
	}
	sub := &liveStreamSubscriber{frames: make(chan Frame, 1)}
	hub.mu.Lock()
	if hub.subs[messageID] == nil {
		hub.subs[messageID] = make(map[*liveStreamSubscriber]struct{})
	}
	hub.subs[messageID][sub] = struct{}{}
	if count, ok := hub.composing[messageID]; ok {
		sub.deliver(Frame{ComposingTokens: count})
	}
	hub.mu.Unlock()

	var unsubscribe sync.Once
	unsub := func() {
		unsubscribe.Do(func() {
			hub.mu.Lock()
			defer hub.mu.Unlock()
			if set, ok := hub.subs[messageID]; ok {
				delete(set, sub)
				if len(set) == 0 {
					delete(hub.subs, messageID)
				}
			}
			sub.close()
		})
	}
	return sub.frames, unsub
}

func (h *liveStreamHub) deliver(messageID string, frame Frame) {
	for sub := range h.subs[messageID] {
		sub.deliver(frame)
	}
}

func (m *State) signalDone(messageID string) {
	hub := m.hub
	if hub == nil || messageID == "" {
		return
	}
	hub.mu.Lock()
	defer hub.mu.Unlock()
	delete(hub.composing, messageID)
	subs := hub.subs[messageID]
	delete(hub.subs, messageID)
	for sub := range subs {
		sub.deliver(Frame{Done: true})
	}
}
