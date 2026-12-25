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
// close beside each other within the reserve, the one that ctx cut short among
// them: one that does not end takes no time from another.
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
		if run.mustWait(candidate.name) { //nolint:contextcheck // run.own carries ctx across shutdown steps
			run.waiting = append(run.waiting, candidate)
			continue
		}
		run.close(candidate) //nolint:contextcheck // run.own carries ctx across shutdown steps
	}
	// Those that wait for a user come last: the others must not lose time to it.
	for _, candidate := range run.waiting {
		run.close(candidate) //nolint:contextcheck // run.own carries ctx across shutdown steps
	}
	unreleased, errs := run.finish() //nolint:contextcheck // run.own carries ctx across shutdown steps
	return state.settle(true, unreleased, errs)
}

var errStillRunning = errors.New("still running")

type shutdownRun struct {
	plan  Shutdown
	scope Scope
	// own is the release's time, reserve what follows it.
	own, reserve context.Context
	spent        context.CancelFunc
	closing      []*closing
	waiting      []entry
	kept         []keptOpen
}

// keptOpen is a resource that stays open for user.
type keptOpen struct {
	entry entry
	user  string
}

type closing struct {
	entry entry
	// ctx is the time the cleanup runs in.
	ctx   context.Context
	done  chan struct{}
	began time.Time
	// took and err are set once done is closed.
	took time.Duration
	err  error
}

func (s *shutdownRun) close(candidate entry) {
	if user := s.openUser(candidate.name); user != "" {
		s.kept = append(s.kept, keptOpen{entry: candidate, user: user})
		return
	}
	c := &closing{entry: candidate, began: time.Now()}
	s.closing = append(s.closing, c)
	s.start(c)
	if s.reserve == nil {
		select {
		case <-c.done:
		case <-c.ctx.Done():
		}
	}
}

func (s *shutdownRun) start(c *closing) {
	ctx, done := s.time(), make(chan struct{})
	c.ctx, c.done = ctx, done
	go func() {
		defer close(done)
		c.err = c.entry.cleanup(ctx, s.scope)
		c.took = time.Since(c.began)
	}()
}

// settled reports whether c has returned. A cleanup that the release's own time
// cut short goes on in the reserve.
func (s *shutdownRun) settled(c *closing) bool {
	select {
	case <-c.done:
	default:
		return false
	}
	if c.ctx == s.own && cutShort(c.err) && s.time() != s.own && s.time().Err() == nil {
		s.start(c)
		return false
	}
	return true
}

func cutShort(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func (s *shutdownRun) uses(user, name string) bool {
	users := s.plan.Users[name]
	return slices.Contains(users, user) || slices.Contains(users, AnyResource)
}

// mustWait reports whether a user of name has not returned yet or waits itself.
func (s *shutdownRun) mustWait(name string) bool {
	return slices.ContainsFunc(s.waiting, func(e entry) bool { return s.uses(e.name, name) }) ||
		slices.ContainsFunc(s.closing, func(c *closing) bool {
			return s.uses(c.entry.name, name) && !s.settled(c)
		})
}

// openUser returns a resource that uses name and has not ended.
func (s *shutdownRun) openUser(name string) string {
	for _, kept := range s.kept {
		if s.uses(kept.entry.name, name) {
			return kept.entry.name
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
	return s.returned(c) && !cutShort(c.err)
}

func (s *shutdownRun) returned(c *closing) bool {
	for !s.settled(c) {
		select {
		case <-c.done:
		case <-s.time().Done():
			if s.time().Err() != nil {
				return s.settled(c)
			}
		}
	}
	return true
}

// finish returns what stays open and why, the resources that still run first.
func (s *shutdownRun) finish() ([]entry, []error) {
	var unreleased []entry
	var running, failed, kept []error
	var slowest *closing
	for _, c := range s.closing {
		returned := s.returned(c)
		switch {
		case !returned || cutShort(c.err):
			running = append(running, fmt.Errorf("%s: %w after %s", c.entry.name, errStillRunning, time.Since(c.began).Round(time.Millisecond)))
		case c.err != nil:
			failed = append(failed, fmt.Errorf("%s: %w", c.entry.name, c.err))
		}
		if !returned || c.err != nil {
			unreleased = append(unreleased, c.entry)
		}
		if returned && (slowest == nil || c.took > slowest.took) {
			slowest = c
		}
	}
	for _, k := range s.kept {
		unreleased = append(unreleased, k.entry)
		kept = append(kept, fmt.Errorf("%s: left open for %s", k.entry.name, k.user))
	}
	if s.reserve != nil && len(running) == 0 && slowest != nil {
		slog.WarnContext(s.reserve, "closing used up its own time", "slowest", slowest.entry.name, "took", slowest.took)
	}
	return slices.DeleteFunc(unreleased, func(e entry) bool { return !e.tracked }), slices.Concat(running, failed, kept)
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
