package project

import (
	"context"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/noticeerr"
	wire "github.com/lycaon/lycaon/pkg/api"
)

var ErrMutationInProgress error = noticeerr.NewSentinel("project lifecycle mutation in progress", wire.NoticeCodeProjectMutationInProgress)

// MutationGate serializes project lifecycle transitions with runtime work.
//
// A turn takes its chat's prompt lock first and the project second, and keeps the
// lock while it waits here. A mutation must therefore not block on a chat's lock
// unless the chat's turn was stopped, or RefuseTurns has let the waiting ones go.
type MutationGate struct {
	mu        sync.Mutex
	mutations map[string]*mutationState
	runtimes  map[string]int
	// waiting holds per project what a refused mutation left to run once it is free.
	waiting map[string]func()
}

type mutationState struct {
	drained chan struct{}
	closed  bool
	// turns wait for the end of the mutation; removing refuses them instead.
	turns    []*waitingTurn
	removing bool
}

// waitingTurn is admitted or refused once settled is closed.
type waitingTurn struct {
	settled chan struct{}
	release func()
	err     error
}

func NewMutationGate() *MutationGate {
	return &MutationGate{
		mutations: make(map[string]*mutationState),
		runtimes:  make(map[string]int),
		waiting:   make(map[string]func()),
	}
}

// BeginMutation acquires the project's exclusive lifecycle lock.
func (g *MutationGate) BeginMutation(projectID string) error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.beginMutationLocked(projectID)
}

// BeginMutationOrLater is BeginMutation for work that must not be forgotten:
// when it is refused, what refused returns runs once the project is free. Neither
// may block; refused runs while the project cannot become free.
func (g *MutationGate) BeginMutationOrLater(projectID string, refused func(error) (later func())) error {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	err := g.beginMutationLocked(projectID)
	if err != nil {
		g.waiting[projectID] = refused(err)
	}
	return err
}

func (g *MutationGate) beginMutationLocked(projectID string) error {
	if _, ok := g.mutations[projectID]; ok {
		return ErrMutationInProgress
	}
	if g.runtimes[projectID] > 0 {
		return ErrProjectBusy
	}
	g.mutations[projectID] = newMutationState(true)
	return nil
}

// takeWaitingLocked returns what waits for a project that has become free.
func (g *MutationGate) takeWaitingLocked(projectID string) func() {
	later := g.waiting[projectID]
	if _, mutating := g.mutations[projectID]; mutating || g.runtimes[projectID] > 0 || later == nil {
		return func() {}
	}
	delete(g.waiting, projectID)
	return later
}

// BeginDrainingMutation blocks admission and returns the runtime drain wait.
func (g *MutationGate) BeginDrainingMutation(projectID string) (func(context.Context) error, error) {
	if g == nil {
		return func(context.Context) error { return nil }, nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, ok := g.mutations[projectID]; ok {
		return nil, ErrMutationInProgress
	}
	state := newMutationState(g.runtimes[projectID] == 0)
	g.mutations[projectID] = state
	return func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-state.drained:
			return nil
		}
	}, nil
}

func newMutationState(drained bool) *mutationState {
	state := &mutationState{drained: make(chan struct{})}
	if drained {
		close(state.drained)
		state.closed = true
	}
	return state
}

func (g *MutationGate) EndMutation(projectID string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	state := g.mutations[projectID]
	delete(g.mutations, projectID)
	if state != nil {
		for _, turn := range state.turns {
			turn.release = g.admitLocked(projectID)
			close(turn.settled)
		}
		state.turns = nil
	}
	later := g.takeWaitingLocked(projectID)
	g.mu.Unlock()
	later()
}

// RefuseTurns refuses the turns that wait for the project's mutation, and those
// still to come: it removes the project, and with it the chats they belong to.
func (g *MutationGate) RefuseTurns(projectID string) {
	if g == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	state := g.mutations[projectID]
	if state == nil {
		return
	}
	state.removing = true
	for _, turn := range state.turns {
		turn.err = ErrMutationInProgress
		close(turn.settled)
	}
	state.turns = nil
}

// MutationDrained reports whether the lifecycle lock has no runtimes.
func (g *MutationGate) MutationDrained(projectID string) bool {
	if g == nil {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	state := g.mutations[projectID]
	return state != nil && state.closed
}

// BeginRuntime registers a runtime until the returned release runs.
func (g *MutationGate) BeginRuntime(projectID string) (func(), error) {
	if g == nil {
		return func() {}, nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, ok := g.mutations[projectID]; ok {
		return nil, ErrMutationInProgress
	}
	return g.admitLocked(projectID), nil
}

// AwaitTurn is BeginRuntime for a turn, whose message must not fail because the
// project changes for a moment: it waits for the end of the mutation, which admits
// it before another mutation can begin. The end of ctx ends the wait.
//
// A mutation that still waits for the runtimes it found admits a worker's turn, as
// one of those runtimes may be waiting for that worker.
func (g *MutationGate) AwaitTurn(ctx context.Context, projectID string, worker bool) (func(), error) {
	if g == nil {
		return func() {}, nil
	}
	g.mu.Lock()
	state := g.mutations[projectID]
	if state == nil || (worker && !state.closed) {
		defer g.mu.Unlock()
		return g.admitLocked(projectID), nil
	}
	if state.removing {
		g.mu.Unlock()
		return nil, ErrMutationInProgress
	}
	turn := &waitingTurn{settled: make(chan struct{})}
	state.turns = append(state.turns, turn)
	g.mu.Unlock()

	select {
	case <-turn.settled:
		return turn.release, turn.err
	case <-ctx.Done():
	}
	g.mu.Lock()
	state.turns = slices.DeleteFunc(state.turns, func(other *waitingTurn) bool { return other == turn })
	admitted := turn.release
	g.mu.Unlock()
	if admitted != nil {
		admitted()
	}
	return nil, context.Cause(ctx)
}

func (g *MutationGate) admitLocked(projectID string) (release func()) {
	g.runtimes[projectID]++
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			if g.runtimes[projectID] <= 1 {
				delete(g.runtimes, projectID)
				if state := g.mutations[projectID]; state != nil && !state.closed {
					close(state.drained)
					state.closed = true
				}
			} else {
				g.runtimes[projectID]--
			}
			later := g.takeWaitingLocked(projectID)
			g.mu.Unlock()
			later()
		})
	}
}
