package fileops

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/keylock"
	"github.com/lycaon/lycaon/pkg/api"
)

var ErrCapacity = errors.New("file operation queue is full")

type Service struct {
	store     *Store
	mu        sync.Mutex
	active    map[string]*Run
	workers   chan struct{}
	projects  keylock.Group
	observers []func(Request)
	// holdBeforeWork lets a test host hold a cancelable run; nil in the product.
	holdBeforeWork func(context.Context, Request)
}

// Observe receives every persisted request state in order, outside the service's locks.
func (s *Service) Observe(observer func(Request)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.observers = append(s.observers, observer)
}

func (s *Service) notify(request Request) {
	s.mu.Lock()
	observers := slices.Clone(s.observers)
	s.mu.Unlock()
	for _, observer := range observers {
		observer(request)
	}
}

type Run struct {
	service *Service
	mu      sync.Mutex
	request Request
	// saved is the request as the store has it.
	saved            Request
	done             chan struct{}
	canceled         chan struct{}
	cancelOnce       sync.Once
	firstAnswer      FirstAnswerKind
	firstAnswerReady chan struct{}
	lastSaved        time.Time
}

type Outcome struct {
	Status int
	Body   string
}

func NewService(store *Store) *Service {
	return &Service{
		store:   store,
		active:  make(map[string]*Run),
		workers: make(chan struct{}, 4),
	}
}

// HoldBeforeWorkForTest runs hold before each run's work, while it is still
// cancelable; only isolated test hosts set it.
func (s *Service) HoldBeforeWorkForTest(hold func(context.Context, Request)) { s.holdBeforeWork = hold }

func (s *Service) Recover(ctx context.Context, reconcile func(context.Context, Request) (Outcome, bool, error)) error {
	return s.store.Recover(ctx, reconcile)
}

// Admit persists acceptance before the transport may acknowledge it.
func (s *Service) Admit(ctx context.Context, request Request, retry bool) (*Run, bool, error) {
	run, created, err := s.admit(ctx, request, retry)
	if err == nil && created {
		s.notify(run.Snapshot())
	}
	return run, created, err
}

func (s *Service) admit(ctx context.Context, request Request, retry bool) (*Run, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	held, err := s.store.Get(ctx, request.ID)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return nil, false, err
	}
	stored := held
	if err == nil {
		if held.InputDigest != request.InputDigest || held.PersonID != request.PersonID || held.ProjectID != request.ProjectID || held.RootScope != request.RootScope {
			return nil, false, ErrConflict
		}
		if running := s.active[request.ID]; running != nil {
			select {
			case <-running.Done():
				if !retry {
					return running, false, nil
				}
				held = running.Snapshot()
			default:
				return running, false, nil
			}
		}
		if !retry || held.State == api.SourceOperationStateCompleted {
			return settledRun(s, held), false, nil
		}
		request = held
	}
	if len(s.active) >= 64 && s.active[request.ID] == nil {
		return nil, false, ErrCapacity
	}
	now := time.Now().UTC()
	request.State, request.Phase, request.Cancelable = api.SourceOperationStateQueued, api.SourceOperationPhasePreparing, true
	request.ResponseStatus, request.ResponseBody = 0, ""
	request.EntriesProcessed, request.BytesProcessed = 0, 0
	request.UpdatedAt = now
	request.CompletedAt = nil
	if errors.Is(err, ErrNotFound) {
		request.CreatedAt = now
		err = s.store.Insert(ctx, request)
	} else {
		err = s.store.Update(ctx, stored, request)
	}
	if errors.Is(err, ErrChanged) {
		// Another retry took it up first.
		held, err := s.store.Get(ctx, request.ID)
		if err != nil {
			return nil, false, err
		}
		return settledRun(s, held), false, nil
	}
	if err != nil {
		return nil, false, err
	}
	run := newRun(s, request)
	s.active[request.ID] = run
	return run, true, nil
}

// settledRun tells how a request stands that has no work here.
func settledRun(s *Service, r Request) *Run {
	run := newRun(s, r)
	close(run.done)
	return run
}

func newRun(s *Service, r Request) *Run {
	run := &Run{
		service:          s,
		request:          r,
		saved:            r,
		done:             make(chan struct{}),
		canceled:         make(chan struct{}),
		firstAnswer:      r.FirstAnswerKind,
		firstAnswerReady: make(chan struct{}),
	}
	if r.FirstAnswerKind != FirstAnswerPending {
		close(run.firstAnswerReady)
	}
	return run
}
func (r *Run) Done() <-chan struct{}             { return r.done }
func (r *Run) FirstAnswerReady() <-chan struct{} { return r.firstAnswerReady }
func (r *Run) FirstAnswer() FirstAnswerKind      { r.mu.Lock(); defer r.mu.Unlock(); return r.firstAnswer }
func (r *Run) Snapshot() Request                 { r.mu.Lock(); defer r.mu.Unlock(); return r.request }

// RecordFirstAnswer persists the first transport response kind emitted for r
// once and returns the stored value so concurrent waiters and future restarts
// agree on one kind.
func (r *Run) RecordFirstAnswer(ctx context.Context, kind FirstAnswerKind) (FirstAnswerKind, error) {
	r.mu.Lock()
	if r.firstAnswer != FirstAnswerPending {
		got := r.firstAnswer
		r.mu.Unlock()
		return got, nil
	}
	id := r.request.ID
	r.mu.Unlock()
	if kind == FirstAnswerPending {
		return FirstAnswerPending, nil
	}
	recorded, err := r.service.store.RecordFirstAnswer(context.WithoutCancel(ctx), id, kind)
	if err != nil {
		return FirstAnswerPending, err
	}
	r.mu.Lock()
	if r.firstAnswer == FirstAnswerPending {
		r.firstAnswer = recorded
		r.request.FirstAnswerKind = recorded
		close(r.firstAnswerReady)
	} else {
		recorded = r.firstAnswer
	}
	r.mu.Unlock()
	return recorded, nil
}

func (s *Service) Get(ctx context.Context, id string) (Request, error) {
	s.mu.Lock()
	run := s.active[id]
	s.mu.Unlock()
	if run != nil {
		return run.Snapshot(), nil
	}
	return s.store.Get(ctx, id)
}

func (s *Service) List(ctx context.Context, projectID, personID string) ([]Request, error) {
	requests, err := s.store.List(ctx, projectID, personID)
	if err != nil {
		return nil, err
	}
	for i := range requests {
		if current, err := s.Get(ctx, requests[i].ID); err == nil {
			requests[i] = current
		}
	}
	return requests, nil
}

func (s *Service) Cancel(id string) error {
	s.mu.Lock()
	run := s.active[id]
	s.mu.Unlock()
	if run == nil {
		return ErrNotCancelable
	}
	run.mu.Lock()
	defer run.mu.Unlock()
	if !run.request.Cancelable {
		return ErrNotCancelable
	}
	run.cancelOnce.Do(func() { close(run.canceled) })
	return nil
}

// save stores the request as the run has it now. The caller holds the run's lock.
// A cancel does not cut it off, which could leave a change stored and unknown here.
func (r *Run) save(ctx context.Context) error {
	err := r.service.store.Update(context.WithoutCancel(ctx), r.saved, r.request)
	if err == nil {
		r.saved = r.request
	}
	return err
}

func (r *Run) Report(ctx context.Context, phase api.SourceOperationPhase, entries, bytes int64) {
	r.mu.Lock()
	changed := r.request.Phase != phase
	r.request.Phase, r.request.EntriesProcessed, r.request.BytesProcessed = phase, entries, bytes
	persisted := false
	if changed || time.Since(r.lastSaved) >= time.Second {
		r.request.UpdatedAt = time.Now().UTC()
		if r.save(ctx) == nil {
			r.lastSaved = r.request.UpdatedAt
			persisted = true
		}
	}
	snapshot := r.request
	r.mu.Unlock()
	if persisted {
		r.service.notify(snapshot)
	}
}

// BeginEffect enters the irreversible effect unless cancellation won the run lock first.
func (r *Run) BeginEffect(ctx context.Context) error {
	r.mu.Lock()
	select {
	case <-r.canceled:
		r.mu.Unlock()
		return context.Canceled
	default:
	}
	if err := ctx.Err(); err != nil {
		r.mu.Unlock()
		return err
	}
	r.request.Phase, r.request.Cancelable = api.SourceOperationPhaseApplying, false
	r.request.UpdatedAt = time.Now().UTC()
	err := r.save(ctx)
	snapshot := r.request
	r.mu.Unlock()
	if err == nil {
		r.service.notify(snapshot)
	}
	return err
}

func (r *Run) Execute(parent context.Context, work func(context.Context) Outcome) {
	ctx, cancel := context.WithCancel(parent)
	defer cancel()
	go func() {
		select {
		case <-r.canceled:
			cancel()
		case <-ctx.Done():
		}
	}()
	outcome := Outcome{Status: 500, Body: `{"code":"internal_error","error":"The file operation was interrupted."}`}
	defer func() { r.finish(context.WithoutCancel(parent), ctx, outcome) }()
	// Project queues wait without occupying global workers.
	release, err := r.service.projects.Acquire(ctx, r.Snapshot().ProjectID)
	if err != nil {
		return
	}
	defer release()
	select {
	case r.service.workers <- struct{}{}:
		defer func() { <-r.service.workers }()
	case <-ctx.Done():
		return
	}
	r.mu.Lock()
	r.request.State = api.SourceOperationStateRunning
	r.mu.Unlock()
	r.Report(ctx, api.SourceOperationPhasePreparing, 0, 0)
	if hold := r.service.holdBeforeWork; hold != nil {
		hold(ctx, r.Snapshot())
	}
	outcome = work(ctx)
}

func (r *Run) finish(ctx, runContext context.Context, outcome Outcome) {
	r.mu.Lock()
	if outcome.Status == 0 {
		outcome.Status = 204
	}
	r.request.ResponseStatus, r.request.ResponseBody = outcome.Status, outcome.Body
	r.request.State = api.SourceOperationStateCompleted
	if outcome.Status >= 400 {
		r.request.State = api.SourceOperationStateFailed
	}
	if runContext.Err() != nil && outcome.Status >= 400 {
		r.request.State = api.SourceOperationStateInterrupted
		select {
		case <-r.canceled:
			if r.request.Cancelable {
				r.request.State = api.SourceOperationStateCanceled
			}
		default:
		}
	}
	r.request.Cancelable = false
	now := time.Now().UTC()
	r.request.UpdatedAt = now
	r.request.CompletedAt = &now
	persistErr := r.save(ctx)
	if persistErr != nil {
		r.request.State = api.SourceOperationStateInterrupted
		r.request.ResponseStatus = 500
		r.request.ResponseBody = `{"code":"internal_error","error":"The file operation result could not be recorded. Review file history before retrying."}`
	}
	id := r.request.ID
	snapshot := r.request
	r.mu.Unlock()
	if persistErr == nil {
		r.service.mu.Lock()
		delete(r.service.active, id)
		r.service.mu.Unlock()
	}
	// Observers see the terminal state before waiters resume.
	r.service.notify(snapshot)
	close(r.done)
}
