package sourceledger

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/sharedcall"
	"github.com/lycaon/lycaon/internal/sourcesnapshot"
)

// errPassSuperseded ends a pass over roots that a newer generation replaced.
var errPassSuperseded = errors.New("source inventory roots were replaced")

// inventoryPass is one walk of a scope, shared by everyone who asked before it
// began.
type inventoryPass struct {
	// request merges what its callers asked for until the pass begins.
	request InventoryRequest
	began   time.Time
	call    *sharedcall.Call[struct{}]
	// retired ends the pass for all of its callers.
	retired context.Context
	retire  context.CancelCauseFunc
	done    chan struct{}
}

// scopePasses holds the pass that reads and the one that follows it.
type scopePasses struct {
	running, next *inventoryPass
}

// joinPass finds the pass that will answer req. It returns nil if the scope is
// idle, so that the caller first consults the recorded state.
func (s *Inventory) joinPass(ctx context.Context, req InventoryRequest) (*inventoryPass, error) {
	s.inventoryMu.Lock()
	defer s.inventoryMu.Unlock()
	if s.inventorySuspended[req.ProjectID] > 0 {
		return nil, context.Canceled
	}
	scope := s.passes[req.scopeKey()]
	if scope == nil {
		return nil, nil
	}
	if running := scope.running; running != nil && s.covers(running, req) && running.call.Join() {
		return running, nil
	}
	return s.nextPassLocked(ctx, req), nil
}

// startPass begins a pass for req, or joins the one that started meanwhile.
func (s *Inventory) startPass(ctx context.Context, req InventoryRequest) (*inventoryPass, error) {
	s.inventoryMu.Lock()
	defer s.inventoryMu.Unlock()
	if s.inventorySuspended[req.ProjectID] > 0 {
		return nil, context.Canceled
	}
	return s.nextPassLocked(ctx, req), nil
}

// covers reports whether a pass that already reads answers a later request:
// nothing is known to have moved since it began, or its roots are newer.
func (s *Inventory) covers(p *inventoryPass, req InventoryRequest) bool {
	if p.retired.Err() != nil || req.RootsGeneration > p.request.RootsGeneration {
		return false
	}
	return req.RootsGeneration < p.request.RootsGeneration ||
		!req.Force && req.Verify != sourcesnapshot.VerifyContent && req.requestedEpoch == p.request.requestedEpoch &&
			s.epochReusable(p.began, req.Roots)
}

// merge widens a pass that has not begun so that it also answers req.
func (p *inventoryPass) merge(req InventoryRequest) {
	if req.RootsGeneration < p.request.RootsGeneration {
		return
	}
	if req.RootsGeneration == p.request.RootsGeneration {
		req.Force = req.Force || p.request.Force
		if p.request.Verify == sourcesnapshot.VerifyContent {
			req.Verify = sourcesnapshot.VerifyContent
		}
	}
	p.request = req
}

func (s *Inventory) nextPassLocked(ctx context.Context, req InventoryRequest) *inventoryPass {
	if s.passes == nil {
		s.passes = make(map[string]*scopePasses)
	}
	scope := s.passes[req.scopeKey()]
	if scope == nil {
		scope = &scopePasses{}
		s.passes[req.scopeKey()] = scope
	}
	if running := scope.running; running != nil && req.RootsGeneration > running.request.RootsGeneration {
		running.retire(errPassSuperseded)
	}
	if next := scope.next; next != nil && next.retired.Err() == nil && next.call.Join() {
		next.merge(req)
		return next
	}
	running := scope.running
	pass := &inventoryPass{request: req, done: make(chan struct{})}
	pass.retired, pass.retire = context.WithCancelCause(context.Background())
	scope.next = pass
	pass.call = sharedcall.Start(ctx, func(ctx context.Context) (_ struct{}, err error) {
		defer s.endPass(pass)
		err = s.runPass(ctx, pass, running)
		if errors.Is(context.Cause(pass.retired), errPassSuperseded) {
			err = errPassSuperseded
		}
		return struct{}{}, err
	})
	return pass
}

func (s *Inventory) runPass(ctx context.Context, pass *inventoryPass, before *inventoryPass) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	defer context.AfterFunc(pass.retired, func() { cancel(context.Cause(pass.retired)) })()
	if before != nil {
		select {
		case <-before.done:
		case <-ctx.Done():
			return context.Cause(ctx)
		}
	}
	req, err := s.beginPass(ctx, pass)
	if err != nil {
		return err
	}
	return s.runInventoryGeneration(ctx, req)
}

// beginPass closes the pass to further requests. It covers every change up to
// here, so the change token it records is the present one.
func (s *Inventory) beginPass(ctx context.Context, pass *inventoryPass) (InventoryRequest, error) {
	s.inventoryMu.Lock()
	defer s.inventoryMu.Unlock()
	if err := context.Cause(ctx); err != nil {
		return InventoryRequest{}, err
	}
	scope := s.passes[pass.request.scopeKey()]
	if scope == nil || scope.next != pass {
		// Its callers left, and another pass took its place.
		return InventoryRequest{}, context.Canceled
	}
	scope.running, scope.next = pass, nil
	pass.began = s.now()
	pass.request.requestedEpoch = sourcesnapshot.ChangeToken(snapshotRoots(pass.request.Roots))
	return pass.request, nil
}

func (s *Inventory) endPass(pass *inventoryPass) {
	defer close(pass.done)
	s.inventoryMu.Lock()
	defer s.inventoryMu.Unlock()
	pass.retire(nil)
	key := pass.request.scopeKey()
	scope := s.passes[key]
	if scope == nil {
		return
	}
	if scope.running == pass {
		scope.running = nil
	}
	if scope.next == pass {
		scope.next = nil
	}
	if scope.running == nil && scope.next == nil {
		delete(s.passes, key)
	}
}

// SuspendInventory cancels and drains every branch's discovery before a project
// changes roots or is removed. Admission stays closed until resume is called.
func (s *Inventory) SuspendInventory(ctx context.Context, projectID string) (resume func(), err error) {
	if s == nil {
		return func() {}, nil
	}
	s.inventoryMu.Lock()
	if s.inventorySuspended == nil {
		s.inventorySuspended = make(map[string]int)
	}
	s.inventorySuspended[projectID]++
	var draining []*inventoryPass
	for _, scope := range s.passes {
		for _, pass := range []*inventoryPass{scope.running, scope.next} {
			if pass != nil && pass.request.ProjectID == projectID {
				pass.retire(context.Canceled)
				draining = append(draining, pass)
			}
		}
	}
	s.inventoryMu.Unlock()
	resume = sync.OnceFunc(func() {
		s.inventoryMu.Lock()
		defer s.inventoryMu.Unlock()
		if s.inventorySuspended[projectID] <= 1 {
			delete(s.inventorySuspended, projectID)
		} else {
			s.inventorySuspended[projectID]--
		}
	})
	for _, pass := range draining {
		select {
		case <-ctx.Done():
			return resume, ctx.Err()
		case <-pass.done:
		}
	}
	return resume, nil
}
