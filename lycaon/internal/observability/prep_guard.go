package observability

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var nextPrepMonitorID atomic.Uint64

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
	MonitorID     uint64
	StateSeq      uint64
	Phase         string
	OwnerJobSeq   uint64
	OwnerCallID   string
	OwnerRole     string
	JoinedJobID   string
	NoProgressFor time.Duration
	Cancel        func()
}

// PrepProgressState describes one monotonic state transition on a foreground
// preparation monitor (active required child phase, stall, or recovery).
type PrepProgressState struct {
	MonitorID uint64
	StateSeq  uint64
	Phase     string
	Stalled   bool
}

type prepPhaseFrame struct {
	spanID      string
	phase       string
	ownerJobSeq uint64
	ownerCallID string
	ownerRole   string
	joinedJobID string
}

type (
	prepMonitorKey       struct{}
	prepStallObserverKey struct{}
	prepStateObserverKey struct{}
)

// WithPrepStateObserver attaches a callback invoked outside monitor locks on
// active required phase changes, stall entry, and stall recovery. Existing
// observers on ctx are preserved and invoked alongside fn.
func WithPrepStateObserver(ctx context.Context, fn func(PrepProgressState)) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if fn == nil {
		return ctx
	}
	if prev := prepStateObserverFromContext(ctx); prev != nil {
		combined := func(st PrepProgressState) {
			prev(st)
			fn(st)
		}
		return context.WithValue(ctx, prepStateObserverKey{}, combined)
	}
	return context.WithValue(ctx, prepStateObserverKey{}, fn)
}

func prepStateObserverFromContext(ctx context.Context) func(PrepProgressState) {
	if ctx == nil {
		return nil
	}
	fn, _ := ctx.Value(prepStateObserverKey{}).(func(PrepProgressState))
	return fn
}

// WithPrepStallObserver attaches a callback invoked when a required local
// preparation child crosses PrepStallThreshold without progress. Existing
// observers on ctx are preserved and invoked alongside fn.
func WithPrepStallObserver(ctx context.Context, fn func(PrepStallSnapshot)) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if fn == nil {
		return ctx
	}
	if prev := prepStallObserverFromContext(ctx); prev != nil {
		combined := func(snap PrepStallSnapshot) {
			prev(snap)
			fn(snap)
		}
		return context.WithValue(ctx, prepStallObserverKey{}, combined)
	}
	return context.WithValue(ctx, prepStallObserverKey{}, fn)
}

// HasPrepStallObserver reports whether ctx already carries a stall observer.
func HasPrepStallObserver(ctx context.Context) bool {
	return prepStallObserverFromContext(ctx) != nil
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
	id        uint64
	clock     PhaseClock
	identity  CallIdentity
	cancel    context.CancelCauseFunc
	onStalled func(PrepStallSnapshot)
	onState   func(PrepProgressState)

	mu           sync.Mutex
	rootPhase    string
	stack        []prepPhaseFrame
	seenPhases   map[string]bool
	jobProgress  map[string]int64
	lastProgress time.Time
	progressSeq  uint64
	stateSeq     uint64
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
	return BeginPrepProgressMonitorWithClock(ctx, rootPhase, PhaseClock{})
}

// BeginPrepProgressMonitorWithClock creates a cancelable preparation monitor
// using an explicit per-monitor PhaseClock (defaulting to stdlib time).
func BeginPrepProgressMonitorWithClock(ctx context.Context, rootPhase string, clock PhaseClock) (context.Context, *PrepProgressMonitor) {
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
		id:           nextPrepMonitorID.Add(1),
		clock:        clock,
		identity:     CallIdentityFromContext(ctx),
		cancel:       cancel,
		onStalled:    prepStallObserverFromContext(ctx),
		onState:      prepStateObserverFromContext(ctx),
		rootPhase:    phase,
		seenPhases:   map[string]bool{phase: true},
		lastProgress: now,
		wakeCh:       make(chan struct{}, 1),
		stopCh:       make(chan struct{}),
		doneCh:       make(chan struct{}),
	}
	monCtx = context.WithValue(monCtx, prepMonitorKey{}, m)
	// Arm the initial stall timer synchronously before returning so callers
	// and deterministic fake-clock tests never race with the monitor goroutine's
	// first clock.After call.
	initialTimer := clock.After(PrepStallThreshold)
	go m.run(monCtx, initialTimer)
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

// WithoutPrepProgressMonitor detaches any foreground preparation monitor and
// stall observer from ctx while preserving call identity and tracing metadata.
// Independent background runners use this so they never compete with a
// foreground waiter's phase stack.
func WithoutPrepProgressMonitor(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	ctx = context.WithValue(ctx, prepMonitorKey{}, nil)
	ctx = context.WithValue(ctx, prepStallObserverKey{}, nil)
	ctx = context.WithValue(ctx, prepStateObserverKey{}, nil)
	return ctx
}

func (m *PrepProgressMonitor) ownsContext(ctx context.Context) bool {
	if m == nil {
		return false
	}
	caller := CallIdentityFromContext(ctx)
	if caller.Role == CallRoleUtility || caller.Role == CallRoleBackground {
		return false
	}
	if m.identity.CallID != "" && caller.CallID != "" && caller.CallID != m.identity.CallID {
		return false
	}
	return true
}

// ID returns the monotonic process-local identifier of this monitor instance.
func (m *PrepProgressMonitor) ID() uint64 {
	if m == nil {
		return 0
	}
	return m.id
}

// EnterChild pushes a required local preparation child phase onto the attempt's
// dependency stack. Only a forward phase transition (a phase not previously
// entered in this attempt) resets the no-progress clock; repeated restarts do
// not reset it.
func (m *PrepProgressMonitor) EnterChild(spanID, phase string, ownerJobSeq uint64, ownerCallID, ownerRole, joinedJobID string) {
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
	m.stack = append(m.stack, prepPhaseFrame{
		spanID:      strings.TrimSpace(spanID),
		phase:       phase,
		ownerJobSeq: ownerJobSeq,
		ownerCallID: strings.TrimSpace(ownerCallID),
		ownerRole:   strings.TrimSpace(ownerRole),
		joinedJobID: strings.TrimSpace(joinedJobID),
	})
	forward := !m.seenPhases[phase]
	shouldWake := false
	if forward {
		now := m.clock.Now()
		shouldWake = m.stalled || !now.Equal(m.lastProgress)
		m.seenPhases[phase] = true
		m.lastProgress = now
		m.progressSeq++
		m.stalled = false
	}
	m.stateSeq++
	state := PrepProgressState{
		MonitorID: m.id,
		StateSeq:  m.stateSeq,
		Phase:     m.activeFrameLocked().phase,
		Stalled:   m.stalled,
	}
	onState := m.onState
	m.mu.Unlock()
	if onState != nil {
		onState(state)
	}
	if shouldWake {
		m.signalWake()
	}
}

// ExitChild pops the completed child frame from the attempt's dependency stack,
// restoring the still-waiting parent phase without resetting the no-progress clock.
func (m *PrepProgressMonitor) ExitChild(spanID string) {
	if m == nil {
		return
	}
	spanID = strings.TrimSpace(spanID)
	m.mu.Lock()
	if m.stopped || len(m.stack) == 0 {
		m.mu.Unlock()
		return
	}
	popped := false
	for i := len(m.stack) - 1; i >= 0; i-- {
		if m.stack[i].spanID == spanID {
			m.stack = append(m.stack[:i], m.stack[i+1:]...)
			popped = true
			break
		}
	}
	if !popped {
		m.mu.Unlock()
		return
	}
	m.stateSeq++
	state := PrepProgressState{
		MonitorID: m.id,
		StateSeq:  m.stateSeq,
		Phase:     m.activeFrameLocked().phase,
		Stalled:   m.stalled,
	}
	onState := m.onState
	m.mu.Unlock()
	if onState != nil {
		onState(state)
	}
}

func (m *PrepProgressMonitor) activeFrameLocked() prepPhaseFrame {
	if len(m.stack) > 0 {
		return m.stack[len(m.stack)-1]
	}
	return prepPhaseFrame{phase: m.rootPhase}
}

func (m *PrepProgressMonitor) hasJoinedJobLocked(jobID string) bool {
	for i := len(m.stack) - 1; i >= 0; i-- {
		if m.stack[i].joinedJobID == jobID {
			return true
		}
	}
	return false
}

func (m *PrepProgressMonitor) recordProgressLocked() (PrepProgressState, func(PrepProgressState)) {
	m.lastProgress = m.clock.Now()
	m.progressSeq++
	m.stateSeq++
	m.stalled = false
	state := PrepProgressState{
		MonitorID: m.id,
		StateSeq:  m.stateSeq,
		Phase:     m.activeFrameLocked().phase,
		Stalled:   false,
	}
	return state, m.onState
}

// RecordWorkUnit resets the no-progress clock for completed work units on a
// non-empty required jobID actually joined by this attempt. Empty jobIDs and
// unrelated jobs are always ignored.
func (m *PrepProgressMonitor) RecordWorkUnit(jobID string, completedUnits int64) bool {
	if m == nil || completedUnits <= 0 {
		return false
	}
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return false
	}
	m.mu.Lock()
	if m.stopped || !m.hasJoinedJobLocked(jobID) {
		m.mu.Unlock()
		return false
	}
	state, onState := m.recordProgressLocked()
	m.mu.Unlock()
	if onState != nil {
		onState(state)
	}
	m.signalWake()
	return true
}

// RecordPrepWorkUnit records completed work units on the context's active
// preparation monitor when the caller owns the monitor and jobID matches an
// active joined required job.
func RecordPrepWorkUnit(ctx context.Context, jobID string, completedUnits int64) bool {
	mon := PrepProgressMonitorFromContext(ctx)
	if mon == nil || !mon.ownsContext(ctx) {
		return false
	}
	return mon.RecordWorkUnit(jobID, completedUnits)
}

// RecordCumulativeWork resets the no-progress clock only when totalCompleted
// strictly exceeds the highest cumulative count already recorded for jobID on
// this attempt. Empty jobIDs, unrelated jobs, and duplicate or non-advancing
// counts are ignored.
func (m *PrepProgressMonitor) RecordCumulativeWork(jobID string, totalCompleted int64) bool {
	if m == nil || totalCompleted <= 0 {
		return false
	}
	jobID = strings.TrimSpace(jobID)
	if jobID == "" {
		return false
	}
	m.mu.Lock()
	if m.stopped || !m.hasJoinedJobLocked(jobID) {
		m.mu.Unlock()
		return false
	}
	if m.jobProgress == nil {
		m.jobProgress = make(map[string]int64)
	}
	if totalCompleted <= m.jobProgress[jobID] {
		m.mu.Unlock()
		return false
	}
	m.jobProgress[jobID] = totalCompleted
	state, onState := m.recordProgressLocked()
	m.mu.Unlock()
	if onState != nil {
		onState(state)
	}
	m.signalWake()
	return true
}

// RecordPrepCumulativeWork records a cumulative completed-unit count on the
// context's active preparation monitor when the caller owns the monitor and
// jobID matches an active joined required job.
func RecordPrepCumulativeWork(ctx context.Context, jobID string, totalCompleted int64) bool {
	mon := PrepProgressMonitorFromContext(ctx)
	if mon == nil || !mon.ownsContext(ctx) {
		return false
	}
	return mon.RecordCumulativeWork(jobID, totalCompleted)
}

// Stop halts the monitor goroutine and invalidates any stale stall callbacks.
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

func (m *PrepProgressMonitor) run(ctx context.Context, initialTimer <-chan time.Time) {
	defer close(m.doneCh)
	for {
		var timerCh <-chan time.Time
		if initialTimer != nil {
			timerCh = initialTimer
			initialTimer = nil
		} else {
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
			timerCh = m.clock.After(waitFor)
		}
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
	active := m.activeFrameLocked()
	if noProgress >= PrepNoProgressCancelTimeout {
		m.stopped = true
		m.mu.Unlock()
		stallErr := &LocalPreparationStalledError{
			Phase:         active.phase,
			OwnerJobSeq:   active.ownerJobSeq,
			OwnerCallID:   active.ownerCallID,
			OwnerRole:     active.ownerRole,
			NoProgressFor: noProgress,
		}
		m.cancel(stallErr)
		m.emitState(ctx, slog.LevelWarn, PhaseStateCanceled, PhaseResultCanceled, active, noProgress, true)
		return true
	}
	if !m.stalled && noProgress >= PrepStallThreshold {
		m.stalled = true
		m.stateSeq++
		stallStateSeq := m.stateSeq
		stallSeq := m.progressSeq
		onStalled := m.onStalled
		onState := m.onState
		m.mu.Unlock()
		m.emitState(ctx, slog.LevelWarn, PhaseStateStalled, "", active, noProgress, false)
		if onState != nil {
			stallState := PrepProgressState{
				MonitorID: m.id,
				StateSeq:  stallStateSeq,
				Phase:     active.phase,
				Stalled:   true,
			}
			go onState(stallState)
		}
		if onStalled != nil {
			snap := PrepStallSnapshot{
				MonitorID:     m.id,
				StateSeq:      stallStateSeq,
				Phase:         active.phase,
				OwnerJobSeq:   active.ownerJobSeq,
				OwnerCallID:   active.ownerCallID,
				OwnerRole:     active.ownerRole,
				JoinedJobID:   active.joinedJobID,
				NoProgressFor: noProgress,
				Cancel: func() {
					// Hold m.mu across the staleness check and cancel call so Stop() or
					// forward progress can never interleave and let a stale callback
					// cancel live transport.
					m.mu.Lock()
					defer m.mu.Unlock()
					if m.stopped || m.progressSeq != stallSeq {
						return
					}
					m.cancel(context.Canceled)
				},
			}
			// Run observer asynchronously so a slow observer never blocks the 90s deadline.
			go onStalled(snap)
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
	active prepPhaseFrame,
	noProgress time.Duration,
	canceledByStall bool,
) {
	fields := make([]any, 0, 24)
	fields = append(fields,
		"phase", active.phase,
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
	if active.ownerJobSeq != 0 {
		fields = append(fields, "owner_job_seq", active.ownerJobSeq)
	}
	if active.ownerCallID != "" {
		fields = append(fields, "owner_call_id", active.ownerCallID)
	}
	if active.ownerRole != "" {
		fields = append(fields, "owner_role", active.ownerRole)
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
