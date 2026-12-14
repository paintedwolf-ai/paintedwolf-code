package observability

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
)

// CallRole is a fixed enum identifying why a model or preparation call exists.
type CallRole string

const (
	CallRoleCoordinator CallRole = "coordinator"
	CallRoleWorker      CallRole = "worker"
	CallRoleUtility     CallRole = "utility"
	CallRoleTool        CallRole = "tool"
	CallRoleBackground  CallRole = "background"
)

// PhaseState is the fixed lifecycle state of a traced phase.
type PhaseState string

const (
	PhaseStateEntered   PhaseState = "entered"
	PhaseStateWaiting   PhaseState = "waiting"
	PhaseStateStalled   PhaseState = "stalled"
	PhaseStateCompleted PhaseState = "completed"
	PhaseStateFailed    PhaseState = "failed"
	PhaseStateCanceled  PhaseState = "canceled"
)

// PhaseResult is the fixed terminal outcome enum for a phase or step.
type PhaseResult string

const (
	PhaseResultOK        PhaseResult = "ok"
	PhaseResultError     PhaseResult = "error"
	PhaseResultCanceled  PhaseResult = "canceled"
	PhaseResultWithdrawn PhaseResult = "withdrawn"
)

const (
	// PhaseWaitFirstHeartbeat is the initial wait threshold before emitting a blocked heartbeat.
	PhaseWaitFirstHeartbeat = 5 * time.Second
	// PhaseWaitRepeatHeartbeat is the recurring interval while still blocked.
	PhaseWaitRepeatHeartbeat = 30 * time.Second
)

// CallIdentity propagates opaque call and span correlation through context.
type CallIdentity struct {
	SessionID    string
	TurnID       string
	AttemptID    string
	CallID       string
	Role         CallRole
	Purpose      string
	ParentSpanID string
	SpanID       string
}

// PhaseClock supplies injectable time and timer primitives for deterministic phase tests.
type PhaseClock struct {
	Now   func() time.Time
	After func(time.Duration) <-chan time.Time
}

type (
	callIdentityKey struct{}
	phaseClockKey   struct{}
)

var spanSequence atomic.Uint64

// NextSpanID returns a process-local opaque span identifier.
func NextSpanID() string {
	return fmt.Sprintf("sp-%d", spanSequence.Add(1))
}

// OpaqueRootHash returns a short deterministic hash of a path so diagnostics never log raw paths.
func OpaqueRootHash(path string) string {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(trimmed))
	return hex.EncodeToString(sum[:6])
}

// WithCallIdentity attaches call correlation metadata to ctx.
func WithCallIdentity(ctx context.Context, id CallIdentity) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(id.SpanID) == "" {
		id.SpanID = NextSpanID()
	}
	return context.WithValue(ctx, callIdentityKey{}, id)
}

// CallIdentityFromContext returns the active call correlation metadata from ctx.
func CallIdentityFromContext(ctx context.Context) CallIdentity {
	if ctx == nil {
		return CallIdentity{}
	}
	id, _ := ctx.Value(callIdentityKey{}).(CallIdentity)
	return id
}

// WithIndependentCall starts a new call identity with its own CallID, no
// inherited parent span, and no inherited foreground preparation monitor.
func WithIndependentCall(ctx context.Context, role CallRole, purpose, sessionID string) (context.Context, CallIdentity) {
	id := CallIdentity{
		SessionID: strings.TrimSpace(sessionID),
		CallID:    uuid.NewString(),
		Role:      role,
		Purpose:   strings.TrimSpace(purpose),
		SpanID:    NextSpanID(),
	}
	ctx = WithCallIdentity(ctx, id)
	ctx = context.WithValue(ctx, prepMonitorKey{}, nil)
	ctx = context.WithValue(ctx, prepStallObserverKey{}, nil)
	return ctx, id
}

// WithAttachedParentSpan explicitly links a demonstrated dependency parent span.
func WithAttachedParentSpan(ctx context.Context, parentSpanID string) context.Context {
	id := CallIdentityFromContext(ctx)
	id.ParentSpanID = strings.TrimSpace(parentSpanID)
	return WithCallIdentity(ctx, id)
}

// WithPhaseClock attaches an injectable clock for phase durations and wait heartbeats.
func WithPhaseClock(ctx context.Context, clock PhaseClock) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, phaseClockKey{}, clock)
}

// PhaseClockFromContext returns the active phase clock, defaulting to stdlib time.
func PhaseClockFromContext(ctx context.Context) PhaseClock {
	var clock PhaseClock
	if ctx != nil {
		clock, _ = ctx.Value(phaseClockKey{}).(PhaseClock)
	}
	if clock.Now == nil {
		clock.Now = time.Now
	}
	if clock.After == nil {
		clock.After = time.After
	}
	return clock
}

// PhaseSpan tracks one instrumented execution or wait phase with optional periodic heartbeats.
type PhaseSpan struct {
	phase        string
	identity     CallIdentity
	clock        PhaseClock
	started      time.Time
	baseAttrs    []any
	infoTerminal bool

	stopOnce sync.Once
	stopCh   chan struct{}
	doneCh   chan struct{}
	waited   atomic.Bool
	monitor  *PrepProgressMonitor

	endOnce sync.Once
}

// BeginPhase opens a child phase span and emits its entered record.
func BeginPhase(ctx context.Context, phase string, attrs ...any) (context.Context, *PhaseSpan) {
	return beginPhase(ctx, phase, false, nil, attrs...)
}

// BeginBlockingPhase opens a child phase span, emits entered, and schedules 5s/30s wait heartbeats.
func BeginBlockingPhase(ctx context.Context, phase string, heartbeatAttrs func() []any, attrs ...any) (context.Context, *PhaseSpan) {
	return beginPhase(ctx, phase, true, heartbeatAttrs, attrs...)
}

func beginPhase(ctx context.Context, phase string, blocking bool, heartbeatAttrs func() []any, attrs ...any) (context.Context, *PhaseSpan) {
	if ctx == nil {
		ctx = context.Background()
	}
	parent := CallIdentityFromContext(ctx)
	child := parent
	child.ParentSpanID = parent.SpanID
	child.SpanID = NextSpanID()
	clock := PhaseClockFromContext(ctx)
	span := &PhaseSpan{
		phase:     phase,
		identity:  child,
		clock:     clock,
		started:   clock.Now(),
		baseAttrs: append([]any(nil), attrs...),
	}
	childCtx := WithCallIdentity(ctx, child)
	span.emit(childCtx, slog.LevelDebug, PhaseStateEntered, "", 0, nil)
	if blocking {
		if mon := PrepProgressMonitorFromContext(ctx); mon != nil && mon.ownsContext(childCtx) {
			ownerSeq, ownerCallID, ownerRole, joinedJobID := extractOwnerAttrs(attrs)
			mon.EnterChild(child.SpanID, phase, ownerSeq, ownerCallID, ownerRole, joinedJobID)
			span.monitor = mon
		}
		span.startHeartbeat(childCtx, heartbeatAttrs)
	}
	return childCtx, span
}

// MarkInfoTerminal ensures the terminal record logs at Info even when fast and successful.
func (s *PhaseSpan) MarkInfoTerminal() *PhaseSpan {
	if s != nil {
		s.infoTerminal = true
	}
	return s
}

// Identity returns the span's call correlation identity.
func (s *PhaseSpan) Identity() CallIdentity {
	if s == nil {
		return CallIdentity{}
	}
	return s.identity
}

func (s *PhaseSpan) startHeartbeat(ctx context.Context, extra func() []any) {
	s.stopCh = make(chan struct{})
	s.doneCh = make(chan struct{})
	go func() {
		defer close(s.doneCh)
		interval := PhaseWaitFirstHeartbeat
		for {
			waitCh := s.clock.After(interval)
			select {
			case <-s.stopCh:
				return
			case <-waitCh:
				s.waited.Store(true)
				var dynamic []any
				if extra != nil {
					dynamic = extra()
				}
				elapsed := max(int64(0), s.clock.Now().Sub(s.started).Milliseconds())
				s.emit(context.WithoutCancel(ctx), slog.LevelInfo, PhaseStateWaiting, "", elapsed, dynamic)
				interval = PhaseWaitRepeatHeartbeat
			}
		}
	}()
}

func (s *PhaseSpan) stopHeartbeat() {
	if s == nil || s.stopCh == nil {
		return
	}
	s.stopOnce.Do(func() {
		close(s.stopCh)
	})
	<-s.doneCh
}

// End closes the span, stops any heartbeat, and emits one terminal record.
func (s *PhaseSpan) End(err error, extraAttrs ...any) {
	if s == nil {
		return
	}
	result := PhaseResultOK
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			result = PhaseResultCanceled
		} else {
			result = PhaseResultError
		}
	}
	s.EndWithResult(result, err, extraAttrs...)
}

// EndWithResult closes the span with an explicit fixed result enum.
func (s *PhaseSpan) EndWithResult(result PhaseResult, err error, extraAttrs ...any) {
	if s == nil {
		return
	}
	s.endOnce.Do(func() {
		if s.monitor != nil {
			s.monitor.ExitChild(s.identity.SpanID)
		}
		s.stopHeartbeat()
		elapsed := max(int64(0), s.clock.Now().Sub(s.started).Milliseconds())
		state := PhaseStateCompleted
		switch result {
		case PhaseResultCanceled:
			state = PhaseStateCanceled
		case PhaseResultError:
			state = PhaseStateFailed
		}
		level := slog.LevelDebug
		if s.infoTerminal || state != PhaseStateCompleted || s.waited.Load() || elapsed >= slowLatencyInfoMs {
			level = slog.LevelInfo
		}
		attrs := append([]any(nil), extraAttrs...)
		attrs = append(attrs, "failed", result == PhaseResultError || result == PhaseResultCanceled || err != nil)
		s.emit(context.Background(), level, state, result, elapsed, attrs)
	})
}

func (s *PhaseSpan) emit(ctx context.Context, level slog.Level, state PhaseState, result PhaseResult, durationMS int64, extra []any) {
	fields := make([]any, 0, 18+len(s.baseAttrs)+len(extra))
	fields = append(fields,
		"phase", s.phase,
		"state", string(state),
	)
	if result != "" {
		fields = append(fields, "result", string(result))
	}
	if state != PhaseStateEntered {
		fields = append(fields, "duration_ms", durationMS)
	}
	fields = appendIdentityAttrs(fields, s.identity)
	fields = append(fields, s.baseAttrs...)
	fields = append(fields, extra...)
	slog.Log(ctx, level, "host phase", dedupeKeyValues(fields)...)
}

// dedupeKeyValues collapses duplicate key-value pairs so the latest snapshot wins and no JSON record repeats a key.
func dedupeKeyValues(kvs []any) []any {
	if len(kvs) < 4 {
		return kvs
	}
	index := make(map[string]int, len(kvs)/2)
	out := make([]any, 0, len(kvs))
	for i := 0; i+1 < len(kvs); i += 2 {
		key, ok := kvs[i].(string)
		if !ok {
			out = append(out, kvs[i], kvs[i+1])
			continue
		}
		if prev, exists := index[key]; exists {
			out[prev+1] = kvs[i+1]
			continue
		}
		index[key] = len(out)
		out = append(out, key, kvs[i+1])
	}
	if len(kvs)%2 == 1 {
		out = append(out, kvs[len(kvs)-1])
	}
	return out
}

// IdentityAttrs returns structured slog key-value pairs for id.
func IdentityAttrs(id CallIdentity) []any {
	return appendIdentityAttrs(make([]any, 0, 16), id)
}

func appendIdentityAttrs(dst []any, id CallIdentity) []any {
	if id.SessionID != "" {
		dst = append(dst, "session_id", id.SessionID)
	}
	if id.TurnID != "" {
		dst = append(dst, "turn_id", id.TurnID)
	}
	if id.AttemptID != "" {
		dst = append(dst, "attempt_id", id.AttemptID)
	}
	if id.CallID != "" {
		dst = append(dst, "call_id", id.CallID)
	}
	if id.Role != "" {
		dst = append(dst, "role", string(id.Role))
	}
	if id.Purpose != "" {
		dst = append(dst, "purpose", id.Purpose)
	}
	if id.ParentSpanID != "" {
		dst = append(dst, "parent_span_id", id.ParentSpanID)
	}
	if id.SpanID != "" {
		dst = append(dst, "span_id", id.SpanID)
	}
	return dst
}
