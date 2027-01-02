package loopwake

import (
	"context"
	"slices"

	awaitstore "github.com/lycaon/lycaon/internal/await"
	"github.com/lycaon/lycaon/internal/watch"
)

func (l *WaitSubscriptions) SetWatchStore(store *watch.Store) {
	if l == nil {
		return
	}
	l.depsMu.Lock()
	l.watchStore = store
	l.depsMu.Unlock()
}

func (l *WaitSubscriptions) WatchStore() *watch.Store {
	if l == nil {
		return nil
	}
	l.depsMu.RLock()
	defer l.depsMu.RUnlock()
	return l.watchStore
}

// NotifyWatchLeaseResolved records the settled watch winner and wakes the coordinator turn.
func (l *WaitDeliveries) NotifyWatchLeaseResolved(ctx context.Context, sessionID, leaseID string, winner awaitstore.Condition) {
	if l == nil {
		return
	}
	var activity WaitLease
	if l.Subscriptions != nil {
		activity = l.Subscriptions.Waits.beginWaitDelivery(ctx, sessionID, "")
	}
	l.rememberWaitDelivery(ctx, sessionID, "", leaseID, winner, activity)
	if l.Subscriptions != nil {
		l.Subscriptions.Waits.BreakSleep(ctx, sessionID, winner.Kind, false)
	}
	l.runWaitResumeAsync(ctx, sessionID)
}

// watchedCommands are the commands behind the process_done watches among
// watchHandles.
func (l *WaitSubscriptions) watchedCommands(ctx context.Context, sessionID string, watchHandles []string) []string {
	store := l.WatchStore()
	if store == nil || len(watchHandles) == 0 {
		return nil
	}
	var out []string
	for command, watchHandle := range store.WatchedCommandHandles(ctx, sessionID) {
		if slices.Contains(watchHandles, watchHandle) {
			out = append(out, command)
		}
	}
	return out
}

func watchHandlesFromConditions(conditions []awaitstore.Condition) []string {
	var handles []string
	for _, condition := range conditions {
		if condition.Kind == watch.ConditionWatchMatch {
			handles = append(handles, condition.Handles...)
		}
	}
	return normalizeProcessHandles(handles)
}
