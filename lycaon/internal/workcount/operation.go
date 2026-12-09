package workcount

import (
	"context"
	"sync"
	"time"
)

// Background labels waits and polls made outside any operation.
const Background = "background"

type operationKey struct{}

// Operation labels ctx with the operation a caller is waiting on, so blocking
// waits and poll iterations made under it count toward that operation.
func Operation(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, operationKey{}, name)
}

// Detached drops the operation label from ctx for shared work that outlives
// the caller, such as a refresh other callers may join.
func Detached(ctx context.Context) context.Context {
	return context.WithValue(ctx, operationKey{}, "")
}

// OperationOf names the operation labelling ctx, or Background.
func OperationOf(ctx context.Context) string {
	if ctx != nil {
		if name, ok := ctx.Value(operationKey{}).(string); ok && name != "" {
			return name
		}
	}
	return Background
}

// Wait is a kind of blocking wait: the caller found a resource or condition
// unavailable and blocked until it was.
type Wait string

const (
	// WaitLease is an admission broker grant that was not given on request.
	WaitLease Wait = "lease"
	// WaitLock is a lock or serialized admission held by another caller.
	WaitLock Wait = "lock"
	// WaitCatalogReadiness is a join of a source catalog build still running.
	WaitCatalogReadiness Wait = "catalog_readiness"
	// WaitWatcherSettle drains pending file-watcher deliveries for a root.
	WaitWatcherSettle Wait = "watcher_settle"
	// WaitDiscoveryFetch is a provider model listing fetched or joined.
	WaitDiscoveryFetch Wait = "discovery_fetch"
)

// blockingWaits counts waits by "<operation>.<kind>"; pollIterations counts
// sleep-and-recheck wakes by "<operation>.<loop>".
var (
	blockingWaits  = For("blocking_waits")
	pollIterations = For("poll_iterations")
)

// Waited counts one blocking wait of kind under the operation labelling ctx.
func Waited(ctx context.Context, kind Wait) {
	blockingWaits.Inc(OperationOf(ctx) + "." + string(kind))
}

// TryLocker is a lock that can report contention, such as *sync.Mutex.
type TryLocker interface {
	TryLock() bool
	Lock()
}

// TryRLocker is a read lock that can report contention, such as *sync.RWMutex.
type TryRLocker interface {
	TryRLock() bool
	RLock()
}

// LockCounted takes mu, counting a lock wait under ctx's operation when
// another holder made it block.
func LockCounted(ctx context.Context, mu TryLocker) {
	if mu.TryLock() {
		return
	}
	Waited(ctx, WaitLock)
	mu.Lock()
}

// RLockCounted read-locks mu, counting a lock wait under ctx's operation when
// a writer made it block.
func RLockCounted(ctx context.Context, mu TryRLocker) {
	if mu.TryRLock() {
		return
	}
	Waited(ctx, WaitLock)
	mu.RLock()
}

var (
	declaredMu    sync.Mutex
	declaredWaits = map[string]int64{}
)

// DeclareWait records that one run of operation makes at most perRun blocking
// waits of kind by design. Undeclared waits are defects.
func DeclareWait(operation string, kind Wait, perRun int64) {
	declaredMu.Lock()
	defer declaredMu.Unlock()
	key := operation + "." + string(kind)
	declaredWaits[key] = max(declaredWaits[key], perRun)
}

// DeclaredWaits reports each declared "<operation>.<kind>" bound per run.
func DeclaredWaits() map[string]int64 {
	declaredMu.Lock()
	defer declaredMu.Unlock()
	out := make(map[string]int64, len(declaredWaits))
	for key, n := range declaredWaits {
		out[key] = n
	}
	return out
}

// Poll is a sleep-and-recheck loop waiting on a condition for the operation
// labelling the context it started under.
type Poll struct {
	Periodic
	key string
}

// StartPoll declares a running poll named name that rechecks every period.
// Stop it when the loop returns.
func StartPoll(ctx context.Context, name string, period time.Duration) Poll {
	return Poll{Periodic: StartPeriodic(name, period), key: OperationOf(ctx) + "." + name}
}

// Wake counts one recheck after a sleep. Unlike a periodic wake it is counted
// work and advances Sequence.
func (p Poll) Wake() {
	p.Periodic.Wake()
	pollIterations.Inc(p.key)
}

// Polled counts one sleep-and-recheck iteration of the loop name under ctx's
// operation, for loops that sleep instead of declaring a Poll.
func Polled(ctx context.Context, name string) {
	pollIterations.Inc(OperationOf(ctx) + "." + name)
}
