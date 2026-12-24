package resourcelifecycle

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"
)

// AnyResource stands for every resource of the scope in Shutdown.Users.
const AnyResource = "*"

// Shutdown describes the last release of a scope. A resource that does not end
// holds back only what it uses.
type Shutdown struct {
	// Users names, per resource, the ones that must have ended before it
	// closes. A resource without users refuses further use once it is closed.
	Users map[string][]string
	// Reserve opens the time that is left once the release's own has ended.
	Reserve func() (context.Context, context.CancelFunc)
}

// Shutdown releases scope in order. When ctx ends, the resources that remain
// close beside each other within the reserve: one that does not end takes no
// time from another.
func (r *Registry) Shutdown(ctx context.Context, scope Scope, plan Shutdown) error {
	if r == nil {
		return nil
	}
	state := r.acquireScope(scope)
	state.gate.Lock()
	defer r.leaveScope(scope, state)
	if state.disposed {
		return nil
	}
	run := &shutdownRun{plan: plan, scope: scope, own: ctx, spent: func() {}}
	defer func() { run.spent() }()
	for _, candidate := range r.takeEntries(scope, state, true) {
		if run.mustWait(candidate.name) {
			run.waiting = append(run.waiting, candidate)
			continue
		}
		run.close(candidate)
	}
	// Those that wait for a user come last: the others must not lose time to it.
	for _, candidate := range run.waiting {
		run.close(candidate)
	}
	return state.settle(true, run.finish(), run.errs)
}

var errDidNotReturn = errors.New("did not return in time")

type shutdownRun struct {
	plan  Shutdown
	scope Scope
	// own is the release's time, reserve what follows it.
	own, reserve context.Context
	spent        context.CancelFunc
	closing      []*closing
	waiting      []entry
	kept         []entry
	errs         []error
}

type closing struct {
	entry entry
	done  chan struct{}
	// took and err are set once done is closed.
	took time.Duration
	err  error
}

func (s *shutdownRun) close(candidate entry) {
	if user := s.openUser(candidate.name); user != "" {
		s.kept = append(s.kept, candidate)
		s.errs = append(s.errs, fmt.Errorf("%s: kept for %s, which did not end", candidate.name, user))
		return
	}
	ctx := s.time()
	c := &closing{entry: candidate, done: make(chan struct{})}
	s.closing = append(s.closing, c)
	go func() {
		defer close(c.done)
		started := time.Now()
		c.err = candidate.cleanup(ctx, s.scope)
		c.took = time.Since(started)
	}()
	if s.reserve == nil {
		select {
		case <-c.done:
		case <-ctx.Done():
		}
	}
}

func (s *shutdownRun) uses(user, name string) bool {
	users := s.plan.Users[name]
	return slices.Contains(users, user) || slices.Contains(users, AnyResource)
}

// mustWait reports whether a user of name has not returned yet or waits itself.
func (s *shutdownRun) mustWait(name string) bool {
	return slices.ContainsFunc(s.waiting, func(e entry) bool { return s.uses(e.name, name) }) ||
		slices.ContainsFunc(s.closing, func(c *closing) bool {
			select {
			case <-c.done:
				return false
			default:
				return s.uses(c.entry.name, name)
			}
		})
}

// openUser returns a resource that uses name and has not ended.
func (s *shutdownRun) openUser(name string) string {
	for _, kept := range s.kept {
		if s.uses(kept.name, name) {
			return kept.name
		}
	}
	for _, c := range s.closing {
		if s.uses(c.entry.name, name) && !s.ended(c) {
			return c.entry.name
		}
	}
	return ""
}

// ended waits for c while there is time and reports whether nothing of it runs any more.
func (s *shutdownRun) ended(c *closing) bool {
	return s.returned(c) && !errors.Is(c.err, context.Canceled) && !errors.Is(c.err, context.DeadlineExceeded)
}

func (s *shutdownRun) returned(c *closing) bool {
	select {
	case <-c.done:
		return true
	default:
	}
	select {
	case <-c.done:
		return true
	case <-s.time().Done():
		return false
	}
}

func (s *shutdownRun) finish() []entry {
	unreleased := slices.Clone(s.kept)
	var slowest *closing
	for _, c := range s.closing {
		err := errDidNotReturn
		if s.returned(c) {
			err = c.err
			if slowest == nil || c.took > slowest.took {
				slowest = c
			}
		}
		if err != nil {
			s.errs = append(s.errs, fmt.Errorf("%s: %w", c.entry.name, err))
			unreleased = append(unreleased, c.entry)
		}
	}
	if s.reserve != nil && slowest != nil {
		slog.WarnContext(s.reserve, "closing used up its own time", "slowest", slowest.entry.name, "took", slowest.took, "unreleased", len(unreleased))
	}
	return slices.DeleteFunc(unreleased, func(e entry) bool { return !e.tracked })
}

// time returns the release's own time and, once that has ended, the reserve.
func (s *shutdownRun) time() context.Context {
	if s.own.Err() == nil {
		return s.own
	}
	if s.reserve == nil {
		s.reserve, s.spent = s.plan.Reserve()
	}
	return s.reserve
}
