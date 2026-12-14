package observability

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
)

const (
	// PrepStallThreshold is the no-progress interval after which a required
	// local preparation child surfaces a typed stalled phase.
	PrepStallThreshold = 30 * time.Second
	// PrepNoProgressCancelTimeout is the no-progress interval after which a
	// required local preparation attempt cancels with a retryable local error.
	PrepNoProgressCancelTimeout = 90 * time.Second
)

// LocalPreparationStalledError reports that a required local preparation child
// made no forward progress for PrepNoProgressCancelTimeout and was canceled
// locally before provider transport.
type LocalPreparationStalledError struct {
	Phase         string
	OwnerJobSeq   uint64
	OwnerCallID   string
	OwnerRole     string
	NoProgressFor time.Duration
}

func (e *LocalPreparationStalledError) Error() string {
	if e == nil {
		return "local preparation stalled; retryable"
	}
	phase := strings.TrimSpace(e.Phase)
	if phase == "" {
		phase = "turn_preparation"
	}
	return fmt.Sprintf("local preparation stalled in phase %q after %s without progress; retryable", phase, e.NoProgressFor.Round(time.Second))
}

// Retryable reports that the caller may cleanly retry the attempt locally.
func (e *LocalPreparationStalledError) Retryable() bool {
	return e != nil
}

// AsLocalPreparationStalled extracts a LocalPreparationStalledError from err.
func AsLocalPreparationStalled(err error) (*LocalPreparationStalledError, bool) {
	var target *LocalPreparationStalledError
	if errors.As(err, &target) && target != nil {
		return target, true
	}
	return nil, false
}

// PrepStallSnapshot describes a stalled required local preparation child.
type PrepStallSnapshot struct {
	Phase         string
	OwnerJobSeq   uint64
	OwnerCallID   string
	OwnerRole     string
	JoinedJobID   string
	NoProgressFor time.Duration
	Cancel        func()
}

type (
	prepMonitorKey       struct{}
	prepStallObserverKey struct{}
)

// WithPrepStallObserver attaches a callback invoked when a required local
// preparation child crosses PrepStallThreshold without progress.
func WithPrepStallObserver(ctx context.Context, fn func(PrepStallSnapshot)) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, prepStallObserverKey{}, fn)
}

func prepStallObserverFromContext(ctx context.Context) func(PrepStallSnapshot) {
	if ctx == nil {
		return nil
	}
	fn, _ := ctx.Value(prepStallObserverKey{}).(func(PrepStallSnapshot))
	return fn
}

// PrepProgressMonitor enforces the 30s stalled / 90s no-progress cancellation
// contract for one foreground local preparation attempt.
type PrepProgressMonitor struct {
	clock     PhaseClock
	identity  CallIdentity
	cancel    context.CancelCauseFunc
	onStalled func(PrepStallSnapshot)

	mu           sync.Mutex
	activePhase  string
	seenPhases   map[string]bool
	ownerJobSeq  uint64
	ownerCallID  string
	ownerRole    string
	joinedJobID  string
	lastProgress time.Time
	stalled      bool
	stopped      bool

	wakeCh   chan struct{}
	stopCh   chan struct{}
	doneCh   chan struct{}
	stopOnce sync.Once
}

// BeginPrepProgressMonitor creates a cancelable child context governed by the
// 30s stalled and 90s no-progress local cancellation contract. Any shorter
// existing deadline on ctx is preserved.
func BeginPrepProgressMonitor(ctx context.Context, rootPhase string) (context.Context, *PrepProgressMonitor) {
	return beginPrepProgressMonitorWithClock(ctx, rootPhase, PhaseClock{})
}

func beginPrepProgressMonitorWithClock(ctx context.Context, rootPhase string, clock PhaseClock) (context.Context, *PrepProgressMonitor) {
	if ctx == nil {
		ctx = context.Background()
	}
	clock = normalizePhaseClock(clock)
	monCtx, cancel := context.WithCancelCause(ctx)
	now := clock.Now()
	phase := strings.TrimSpace(rootPhase)
	if phase == "" {
		phase = "turn_preparation"
	}
	m := &PrepProgressMonitor{
		clock:        clock,
		identity:     CallIdentityFromContext(ctx),
		cancel:       cancel,
		onStalled:    prepStallObserverFromContext(ctx),
		activePhase:  phase,
		seenPhases:   map[string]bool{phase: true},
		lastProgress: now,
		wakeCh:       make(chan struct{}, 1),
		stopCh:       make(chan struct{}),
		doneCh:       make(chan struct{}),
	}
	monCtx = context.WithValue(monCtx, prepMonitorKey{}, m)
	go m.run(monCtx)
	return monCtx, m
}

// PrepProgressMonitorFromContext returns the active foreground preparation monitor, if any.
func PrepProgressMonitorFromContext(ctx context.Context) *PrepProgressMonitor {
	if ctx == nil {
		return nil
	}
	m, _ := ctx.Value(prepMonitorKey{}).(*PrepProgressMonitor)
	return m
}

// EnterChild records entry into a required local preparation child phase.
// Only a forward phase transition (a phase not previously entered in this
// attempt) resets the no-progress clock; repeated restarts do not reset it.
func (m *PrepProgressMonitor) EnterChild(phase string, ownerJobSeq uint64, ownerCallID, ownerRole, joinedJobID string) {
	if m == nil {
		return
	}
	phase = strings.TrimSpace(phase)
	if phase == "" {
		return
	}
	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return
	}
	m.activePhase = phase
	m.ownerJobSeq = ownerJobSeq
	m.ownerCallID = strings.TrimSpace(ownerCallID)
	m.ownerRole = strings.TrimSpace(ownerRole)
	m.joinedJobID = strings.TrimSpace(joinedJobID)
	forward := !m.seenPhases[phase]
	if forward {
		m.seenPhases[phase] = true
		m.lastProgress = m.clock.Now()
		m.stalled = false
	}
	m.mu.Unlock()
	if forward {
		m.signalWake()
	}
}

// RecordWorkUnit resets the no-progress clock for completed work units on a
// required job actually joined by this attempt (or empty jobID for direct
// attempt-owned work). Unrelated job completions are ignored.
func (m *PrepProgressMonitor) RecordWorkUnit(jobID string, completedUnits int64) bool {
	if m == nil || completedUnits <= 0 {
		return false
	}
	jobID = strings.TrimSpace(jobID)
	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return false
	}
	if jobID != "" && m.joinedJobID != jobID {
		m.mu.Unlock()
		return false
	}
	m.lastProgress = m.clock.Now()
	m.stalled = false
	m.mu.Unlock()
	m.signalWake()
	return true
}

// RecordPrepWorkUnit records completed work units on the context's active
// preparation monitor, if present and matching the joined required job.
func RecordPrepWorkUnit(ctx context.Context, jobID string, completedUnits int64) bool {
	return PrepProgressMonitorFromContext(ctx).RecordWorkUnit(jobID, completedUnits)
}

// Stop halts the monitor goroutine without canceling the parent context.
func (m *PrepProgressMonitor) Stop() {
	if m == nil {
		return
	}
	m.stopOnce.Do(func() {
		m.mu.Lock()
		m.stopped = true
		m.mu.Unlock()
		close(m.stopCh)
	})
	<-m.doneCh
}

func (m *PrepProgressMonitor) signalWake() {
	select {
	case m.wakeCh <- struct{}{}:
	default:
	}
}

func (m *PrepProgressMonitor) run(ctx context.Context) {
	defer close(m.doneCh)
	for {
		m.mu.Lock()
		if m.stopped {
			m.mu.Unlock()
			return
		}
		elapsed := max(time.Duration(0), m.clock.Now().Sub(m.lastProgress))
		var waitFor time.Duration
		if !m.stalled {
			waitFor = PrepStallThreshold - elapsed
		} else {
			waitFor = PrepNoProgressCancelTimeout - elapsed
		}
		m.mu.Unlock()

		if waitFor <= 0 {
			if m.evaluate(ctx) {
				return
			}
			continue
		}
		timerCh := m.clock.After(waitFor)
		select {
		case <-m.stopCh:
			return
		case <-ctx.Done():
			return
		case <-m.wakeCh:
			continue
		case <-timerCh:
			if m.evaluate(ctx) {
				return
			}
		}
	}
}

func (m *PrepProgressMonitor) evaluate(ctx context.Context) bool {
	m.mu.Lock()
	if m.stopped || ctx.Err() != nil {
		m.mu.Unlock()
		return true
	}
	noProgress := max(time.Duration(0), m.clock.Now().Sub(m.lastProgress))
	phase := m.activePhase
	ownerSeq, ownerCallID, ownerRole, joinedJobID := m.ownerJobSeq, m.ownerCallID, m.ownerRole, m.joinedJobID
	if noProgress >= PrepNoProgressCancelTimeout {
		m.stopped = true
		m.mu.Unlock()
		stallErr := &LocalPreparationStalledError{
			Phase:         phase,
			OwnerJobSeq:   ownerSeq,
			OwnerCallID:   ownerCallID,
			OwnerRole:     ownerRole,
			NoProgressFor: noProgress,
		}
		m.cancel(stallErr)
		m.emitState(ctx, slog.LevelWarn, PhaseStateCanceled, PhaseResultCanceled, phase, ownerSeq, ownerCallID, ownerRole, noProgress, true)
		return true
	}
	if !m.stalled && noProgress >= PrepStallThreshold {
		m.stalled = true
		onStalled := m.onStalled
		m.mu.Unlock()
		m.emitState(ctx, slog.LevelWarn, PhaseStateStalled, "", phase, ownerSeq, ownerCallID, ownerRole, noProgress, false)
		if onStalled != nil {
			onStalled(PrepStallSnapshot{
				Phase:         phase,
				OwnerJobSeq:   ownerSeq,
				OwnerCallID:   ownerCallID,
				OwnerRole:     ownerRole,
				JoinedJobID:   joinedJobID,
				NoProgressFor: noProgress,
				Cancel:        func() { m.cancel(context.Canceled) },
			})
		}
		return false
	}
	m.mu.Unlock()
	return false
}

func (m *PrepProgressMonitor) emitState(
	ctx context.Context,
	level slog.Level,
	state PhaseState,
	result PhaseResult,
	phase string,
	ownerSeq uint64,
	ownerCallID, ownerRole string,
	noProgress time.Duration,
	canceledByStall bool,
) {
	fields := make([]any, 0, 24)
	fields = append(fields,
		"phase", phase,
		"state", string(state),
		"no_progress_ms", noProgress.Milliseconds(),
		"cancelable", true,
	)
	if result != "" {
		fields = append(fields, "result", string(result))
	}
	if canceledByStall {
		fields = append(fields, "local_preparation_stalled", true, "retryable", true)
	}
	if ownerSeq != 0 {
		fields = append(fields, "owner_job_seq", ownerSeq)
	}
	if ownerCallID != "" {
		fields = append(fields, "owner_call_id", ownerCallID)
	}
	if ownerRole != "" {
		fields = append(fields, "owner_role", ownerRole)
	}
	fields = appendIdentityAttrs(fields, m.identity)
	slog.Log(context.WithoutCancel(ctx), level, "host phase", dedupeKeyValues(fields)...)
}

func extractOwnerAttrs(attrs []any) (ownerSeq uint64, ownerCallID, ownerRole, joinedJobID string) {
	for i := 0; i+1 < len(attrs); i += 2 {
		key, ok := attrs[i].(string)
		if !ok {
			continue
		}
		switch key {
		case "owner_job_seq":
			if v, ok := attrs[i+1].(uint64); ok {
				ownerSeq = v
			}
		case "owner_call_id":
			if v, ok := attrs[i+1].(string); ok {
				ownerCallID = v
			}
		case "owner_role":
			if v, ok := attrs[i+1].(string); ok {
				ownerRole = v
			}
		case "joined_job_id":
			if v, ok := attrs[i+1].(string); ok {
				joinedJobID = v
			}
		}
	}
	return ownerSeq, ownerCallID, ownerRole, joinedJobID
}
