// Package lifecycle serializes session admission and stop transitions across a session tree.
package lifecycle

import (
	"context"
	"errors"
	"maps"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/session/tree"
)

// ErrStopping rejects work after session stop begins.
var ErrStopping = errors.New("session is stopping")

type Flight struct {
	done chan struct{}
	err  error
}

type Turn struct {
	root       string
	generation uint64
}

type State struct {
	store       tree.Reader
	mu          sync.Mutex
	generations map[string]uint64
	active      map[string]*Flight
	gates       map[string]*admissionGate
	// chats keeps the chat of each session once read; it never changes.
	chats map[string]string
}

func New(store tree.Reader) *State {
	return &State{store: store, chats: make(map[string]string)}
}

func (m *State) chat(ctx context.Context, sessionID string) (string, error) {
	sessionID = strings.TrimSpace(sessionID)
	m.mu.Lock()
	rootID, known := m.chats[sessionID]
	m.mu.Unlock()
	if known {
		return rootID, nil
	}
	rootID, err := tree.RootOf(ctx, m.store, sessionID)
	if err != nil {
		return "", err
	}
	m.Know(sessionID, rootID)
	return rootID, nil
}

// Know takes a session's chat from a caller that has read it, so that waiting
// work needs no read to begin.
func (m *State) Know(sessionID, rootID string) {
	if rootID == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.chats[strings.TrimSpace(sessionID)] = rootID
}

type admissionGate struct {
	mu   sync.RWMutex
	refs int
}

func (m *State) Begin(rootID string) (*Flight, bool) {
	rootID = strings.TrimSpace(rootID)
	gate := m.retainGate(rootID)
	defer m.releaseGate(rootID, gate)
	gate.mu.Lock()
	defer gate.mu.Unlock()
	return m.beginUnderGate(rootID)
}

func (m *State) beginUnderGate(rootID string) (*Flight, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active == nil {
		m.active = make(map[string]*Flight)
	}
	if flight := m.active[rootID]; flight != nil {
		return flight, false
	}
	if m.generations == nil {
		m.generations = make(map[string]uint64)
	}
	m.generations[rootID]++
	flight := &Flight{done: make(chan struct{})}
	m.active[rootID] = flight
	return flight, true
}

func (m *State) Finish(rootID string, flight *Flight, err error) {
	m.mu.Lock()
	flight.err = err
	if m.active[rootID] == flight {
		delete(m.active, rootID)
	}
	close(flight.done)
	m.mu.Unlock()
}

func (m *State) Capture(ctx context.Context, sessionID string) (Turn, error) {
	rootID, err := m.chat(ctx, sessionID)
	if err != nil {
		return Turn{}, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.active[rootID] != nil {
		return Turn{}, ErrStopping
	}
	return Turn{root: rootID, generation: m.generations[rootID]}, nil
}

func (m *State) MayDrain(token Turn) bool {
	if m == nil || token.root == "" {
		return true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active[token.root] == nil && m.generations[token.root] == token.generation
}

// InProgress reports whether the chat of a session is stopping. It reads only
// while some chat is stopping, for a session that never took a turn or work here.
func (m *State) InProgress(ctx context.Context, sessionID string) (bool, error) {
	if m == nil || !m.anyStopping() {
		return false, nil
	}
	rootID, err := m.chat(ctx, sessionID)
	if err != nil {
		return false, err
	}
	return m.Stopping(rootID), nil
}

func (m *State) anyStopping() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.active) > 0
}

// Stopping reports whether a chat is stopping, for a caller that holds its id.
func (m *State) Stopping(rootID string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.active[rootID] != nil
}

// WithSessionTreeAdmission serializes new work against session stop.
func (m *State) WithSessionTreeAdmission(ctx context.Context, sessionID string, fn func() error) error {
	leave, err := m.AdmitSessionTree(ctx, sessionID)
	if err != nil {
		return err
	}
	defer leave()
	return fn()
}

// AdmitSessionTree holds back a session stop until leave is called, for work
// that spans more than one function. The holder must not admit itself again:
// a stop that waits in between blocks the second admission.
func (m *State) AdmitSessionTree(ctx context.Context, sessionID string) (leave func(), err error) {
	rootID, err := m.chat(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	gate := m.retainGate(rootID)
	gate.mu.RLock()
	leave = sync.OnceFunc(func() {
		gate.mu.RUnlock()
		m.releaseGate(rootID, gate)
	})
	m.mu.Lock()
	stopping := m.active[rootID] != nil
	m.mu.Unlock()
	if stopping {
		leave()
		return nil, ErrStopping
	}
	return leave, nil
}

// Take runs claim as WithSessionTreeAdmission does and returns the turn the
// claimed work belongs to. A stop that begins later refuses that turn.
func (m *State) Take(ctx context.Context, sessionID string, claim func() error) (Turn, error) {
	var turn Turn
	err := m.WithSessionTreeAdmission(ctx, sessionID, func() error {
		var err error
		if turn, err = m.Capture(ctx, sessionID); err != nil {
			return err
		}
		return claim()
	})
	return turn, err
}

func (m *State) Forget(sessionID string) {
	if m == nil {
		return
	}
	sessionID = strings.TrimSpace(sessionID)
	m.mu.Lock()
	maps.DeleteFunc(m.chats, func(id, chat string) bool { return id == sessionID || chat == sessionID })
	if m.active[sessionID] == nil {
		delete(m.generations, sessionID)
		if gate := m.gates[sessionID]; gate != nil && gate.refs == 0 {
			delete(m.gates, sessionID)
		}
	}
	m.mu.Unlock()
}

func (m *State) retainGate(rootID string) *admissionGate {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.gates == nil {
		m.gates = make(map[string]*admissionGate)
	}
	gate := m.gates[rootID]
	if gate == nil {
		gate = &admissionGate{}
		m.gates[rootID] = gate
	}
	gate.refs++
	return gate
}

func (m *State) releaseGate(rootID string, gate *admissionGate) {
	m.mu.Lock()
	defer m.mu.Unlock()
	gate.refs--
	if gate.refs == 0 && m.active[rootID] == nil {
		if _, live := m.generations[rootID]; !live && m.gates[rootID] == gate {
			delete(m.gates, rootID)
		}
	}
}

func (m *State) Commit(ctx context.Context, rootID string, transition func(context.Context) error) (*Flight, error) {
	gate := m.retainGate(rootID)
	defer m.releaseGate(rootID, gate)
	gate.mu.Lock()
	defer gate.mu.Unlock()
	if m.Stopping(rootID) {
		return nil, ErrStopping
	}
	// Only a committed decision advances the turn generation.
	if err := transition(ctx); err != nil {
		return nil, err
	}
	flight, _ := m.beginUnderGate(rootID)
	return flight, nil
}

func (f *Flight) Wait(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-f.done:
		return f.err
	}
}
