package queryengine

import (
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/sqlshape"
	"github.com/lycaon/lycaon/internal/watch"
)

// roster holds the live subscriptions, whose turn it is and when one comes due.
// Its lock guards them and every subscription that it holds. No callback of it
// may take the lock or block.
type roster struct {
	mu        sync.Mutex
	clock     watch.Clock
	deadlines *watch.DeadlineHeap
	// scheduled says that work or a deadline was added outside a step.
	scheduled func()
	// lookAgain has the waits on a handle ask whether anything is left to wait for.
	lookAgain func(handle string)

	byID         map[string]*Subscription
	byHandle     map[string]*Subscription
	byInvocation map[string]string // session+invocation -> watchID
	order        []string          // live subscriptions in the order they take turns
	nextTurn     int
	evaluating   map[string]*Subscription // those that have their turn now
	registering  map[string]*registration // by session+invocation
}

// registration is one that runs for an invocation. Its answer is set before done
// closes.
type registration struct {
	done    chan struct{}
	result  RegisterResult
	refusal *sqlshape.Refusal
	err     error
	// givenUp says that its own caller went away, which answers nobody else.
	givenUp bool
}

func newRoster(clock watch.Clock, deadlines *watch.DeadlineHeap, scheduled func(), lookAgain func(string)) *roster {
	return &roster{
		clock: clock, deadlines: deadlines, scheduled: scheduled, lookAgain: lookAgain,
		byID: map[string]*Subscription{}, byHandle: map[string]*Subscription{},
		byInvocation: map[string]string{}, evaluating: map[string]*Subscription{},
		registering: map[string]*registration{},
	}
}

// addLocked makes sub findable and, while it lives, gives it a turn.
func (r *roster) addLocked(sub *Subscription) {
	r.byID[sub.WatchID] = sub
	r.byHandle[sub.Handle] = sub
	if sub.InvocationID != "" {
		r.byInvocation[invocationKey(sub.Route.SessionID, sub.InvocationID)] = sub.WatchID
	}
	if sub.State != StateTerminal {
		r.order = append(r.order, sub.WatchID)
	}
}

func invocationKey(sessionID, invocationID string) string {
	return sessionID + "\x00" + invocationID
}

// claim starts the registration of an invocation, or returns the one that runs
// or the subscription that it left.
func (r *roster) claim(key string) (own, running *registration, left *RegisterResult) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if running = r.registering[key]; running != nil {
		return nil, running, nil
	}
	if sub := r.byID[r.byInvocation[key]]; sub != nil {
		res := sub.registration()
		return nil, nil, &res
	}
	own = &registration{done: make(chan struct{})}
	r.registering[key] = own
	return own, nil, nil
}

func (r *roster) registered(key string, own *registration) {
	r.mu.Lock()
	delete(r.registering, key)
	r.mu.Unlock()
	close(own.done)
}

// endRegistrationLocked keeps a registration that still runs from being stored.
func (r *roster) endRegistrationLocked(sub *Subscription, reason TerminalReason) {
	if sub.Registering && sub.withdrawn == "" {
		sub.withdrawn = reason
	}
}

// withdrawn returns the end of a subscription that ended while it registered.
func (r *roster) withdrawn(sub *Subscription) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if sub.withdrawn == "" {
		return nil
	}
	return &endedError{reason: sub.withdrawn}
}

// byWatch returns the subscription with an ID.
func (r *roster) byWatch(watchID string) (*Subscription, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	sub, ok := r.byID[watchID]
	return sub, ok
}

// liveHandles lists the live subscriptions of a session in the order they began.
func (r *roster) liveHandles(sessionID string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var handles []string
	for _, id := range r.order {
		if sub := r.byID[id]; sub != nil && sub.Route.SessionID == sessionID {
			handles = append(handles, sub.Handle)
		}
	}
	return handles
}

// forget drops a subscription that has no row: a registration that did not
// commit, or one whose session was deleted.
func (r *roster) forget(sub *Subscription) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.forgetLocked(sub)
}

func (r *roster) forgetLocked(sub *Subscription) {
	r.endRegistrationLocked(sub, TerminalCanceled)
	sub.end(TerminalCanceled)
	sub.Undelivered = nil
	r.unscheduleLocked(sub.WatchID)
	r.deadlines.Remove(watch.KindSubscriptionDelivery, sub.WatchID)
	delete(r.byID, sub.WatchID)
	delete(r.byHandle, sub.Handle)
	if sub.InvocationID != "" {
		delete(r.byInvocation, invocationKey(sub.Route.SessionID, sub.InvocationID))
	}
	r.lookAgain(sub.Handle)
}

// forgetSession drops the subscriptions of a deleted session.
func (r *roster) forgetSession(sessionID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, sub := range r.byID {
		if sub.Route.SessionID == sessionID {
			r.forgetLocked(sub)
		}
	}
}

// unscheduleLocked takes away a subscription's turn and deadlines.
func (r *roster) unscheduleLocked(watchID string) {
	r.deadlines.Remove(watch.KindWatchExpiry, watchID)
	r.deadlines.Remove(watch.KindSubscriptionDue, watchID)
	if i := slices.Index(r.order, watchID); i >= 0 {
		r.order = slices.Delete(r.order, i, i+1)
		if i < r.nextTurn {
			r.nextTurn--
		}
	}
}

func (r *roster) terminateLocked(sub *Subscription, reason TerminalReason) {
	sub.end(reason)
	r.unscheduleLocked(sub.WatchID)
	r.lookAgain(sub.Handle)
}

// adoptStoredEnd ends sub in memory for the reason the store gives, when err
// says that it has ended there.
func (r *roster) adoptStoredEnd(sub *Subscription, err error) bool {
	var ended *endedError
	if !errors.As(err, &ended) {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if sub.State != StateTerminal {
		r.terminateLocked(sub, ended.reason)
	}
	return true
}

// markAdvanced reports whether any subscription reads what advanced.
func (r *roster) markAdvanced(ev AdvanceEvent) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	matched := false
	for _, sub := range r.byID {
		if sub.State == StateTerminal || sub.Paused {
			continue
		}
		if !subscriptionMatchesAdvance(sub, ev) || ev.Rearms && sub.Analysis != nil && !sub.awaitsEmpty() {
			continue
		}
		matched = true
		sub.Pending.Eval = true
		if sub.Retry.HostFailures > 0 {
			sub.Retry.At = time.Time{}
		}
	}
	return matched
}

func subscriptionMatchesAdvance(sub *Subscription, ev AdvanceEvent) bool {
	if ev.SessionID != "" && ev.SessionID != sub.Route.SessionID || ev.ProjectID != "" && ev.ProjectID != sub.Route.ProjectID {
		return false
	}
	if sub.Analysis == nil {
		// Not readmitted yet; its evaluation is pending and reads everything.
		return true
	}
	if ev.Kind == AdvanceObserved {
		return slices.ContainsFunc(sub.Analysis.RevisionInputs, func(input sqlshape.RevisionInput) bool {
			return input.Contract.InMemory() && strings.EqualFold(input.Store, ev.Store.Store) && (input.Root == "" || ev.Store.Root == "" || input.Root == ev.Store.Root)
		})
	}
	for k := range sub.Position.Entries {
		if storeKeyMatchesAdvance(k, ev.Store) {
			return true
		}
	}
	for _, inp := range sub.Analysis.RevisionInputs {
		if storeKeyMatchesAdvance(KeyOf(inp), ev.Store) {
			return true
		}
	}
	return false
}

func storeKeyMatchesAdvance(target, ev StoreKey) bool {
	if !strings.EqualFold(target.Store, ev.Store) || !strings.EqualFold(target.Table, ev.Table) {
		return false
	}
	return target.Database == ev.Database
}

// collectAgain gives the subscriptions of a session their turn after some of its
// unread fires may have gone. One that is still full finds that out itself.
func (r *roster) collectAgain(sessionID string) {
	r.mu.Lock()
	any := false
	for _, sub := range r.byID {
		if sub.Full && sub.Route.SessionID == sessionID {
			sub.Full = false
			any = true
		}
	}
	r.mu.Unlock()
	if any {
		r.scheduled()
	}
}

// reconsider has a live subscription evaluate again under what its reader may
// see now. It returns false for one that has ended.
func (r *roster) reconsider(sub *Subscription) bool {
	r.mu.Lock()
	live := sub.State != StateTerminal
	if live {
		sub.Pending.Eval = true
		sub.Full = false
	}
	r.mu.Unlock()
	if live {
		r.scheduled()
	}
	return live
}

// postpone leaves sub as it is until its source may be readable again.
func (r *roster) postpone(sub *Subscription) {
	r.mu.Lock()
	defer r.mu.Unlock()
	sub.Retry.At = r.sourceRetry()
}

// sourceRetry returns when a source that cannot be read now is asked again.
func (r *roster) sourceRetry() time.Time {
	return r.clock.Now().Add(retryDelays[len(retryDelays)-1])
}

// turns counts the evaluations that run: at most MaxConcurrentAgentPer in a
// project, and one in a session, whose evaluations share a limit of unread rows.
type turns struct {
	projects map[string]int
	sessions map[string]bool
}

func (r *roster) turnsLocked() turns {
	t := turns{projects: map[string]int{}, sessions: map[string]bool{}}
	for _, sub := range r.evaluating {
		t.add(sub)
	}
	return t
}

func (t turns) add(sub *Subscription) {
	t.projects[sub.Route.ProjectID]++
	t.sessions[sub.Route.SessionID] = true
}

func (t turns) allow(sub *Subscription) bool {
	return sub.runnable() && !t.sessions[sub.Route.SessionID] && t.projects[sub.Route.ProjectID] < MaxConcurrentAgentPer
}

// takeTurns marks the subscriptions that may evaluate now, in turn.
func (r *roster) takeTurns() []*Subscription {
	r.mu.Lock()
	defer r.mu.Unlock()
	now, running := r.clock.Now(), r.turnsLocked()
	var picked []*Subscription
	first, n := r.nextTurn, len(r.order)
	for i := range n {
		idx := (first + i) % n
		sub := r.byID[r.order[idx]]
		if sub == nil || sub.Retry.At.After(now) || !running.allow(sub) {
			continue
		}
		running.add(sub)
		r.evaluating[sub.WatchID] = sub
		picked = append(picked, sub)
		r.nextTurn = (idx + 1) % n
	}
	return picked
}

// takePausedTurn gives a paused subscription its turn, for its fires to be taken
// back without an evaluation. It returns false while one still runs.
func (r *roster) takePausedTurn(sub *Subscription) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !sub.Paused || sub.Registering || sub.State == StateTerminal || r.evaluating[sub.WatchID] != nil {
		return false
	}
	r.evaluating[sub.WatchID] = sub
	return true
}

// endTurn follows takeTurns and takePausedTurn. No look comes after the turn of
// a paused subscription, so its waits ask again.
func (r *roster) endTurn(sub *Subscription) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.evaluating, sub.WatchID)
	if sub.Paused {
		r.lookAgain(sub.Handle)
	}
}

// nextStep returns when the engine next has work, or false when only an advance,
// a registration or the end of an evaluation can bring it any.
func (r *roster) nextStep() (time.Time, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var next time.Time
	found := false
	consider := func(at time.Time) {
		if !found || at.Before(next) {
			next, found = at, true
		}
	}
	if entry, ok := r.deadlines.Peek(); ok {
		consider(entry.DueAt)
	}
	running := r.turnsLocked()
	for _, sub := range r.byID {
		if running.allow(sub) {
			consider(sub.Retry.At)
		}
	}
	return next, found
}
