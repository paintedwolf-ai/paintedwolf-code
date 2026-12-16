package llm

import (
	"context"
	"log/slog"
	"net/http/httptrace"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/tools"
)

type requestLifecycleKey struct{}

type requestLifecycle struct {
	started    time.Time
	attrs      []any
	dispatch   sync.Once
	dispatched atomic.Bool
	attempt    atomic.Int64
}

func (t *requestLifecycle) record(ctx context.Context, phase string, attrs ...any) {
	if t == nil {
		return
	}
	fields := append([]any(nil), t.attrs...)
	fields = append(fields, "phase", phase, "elapsed_ms", time.Since(t.started).Milliseconds())
	fields = append(fields, attrs...)
	slog.InfoContext(ctx, "model request phase", fields...)
}

func lifecycleFromContext(ctx context.Context) *requestLifecycle {
	trace, _ := ctx.Value(requestLifecycleKey{}).(*requestLifecycle)
	return trace
}

// CredentialRootWaitRecorder attaches indexing waits to the existing request lifecycle.
func CredentialRootWaitRecorder(ctx context.Context) func(tools.CredentialRootWait) {
	trace := lifecycleFromContext(ctx)
	if trace == nil {
		return nil
	}
	return func(wait tools.CredentialRootWait) {
		trace.record(ctx, "root_readiness_wait", "root_id", wait.RootID, "wait_ms", wait.Duration.Milliseconds(),
			"failed", wait.Failed, "withdrawn", wait.Withdrawn)
	}
}

// lifecycleProvider measures preparation as well as transport, without logging payloads.
type lifecycleProvider struct {
	limit int
	modelcall.Provider
	capacity *modelcall.CapacityGroup
}

func (p *lifecycleProvider) generationLimit() int { return p.limit }

func (p *lifecycleProvider) CapacityGroup() *modelcall.CapacityGroup { return p.capacity }

func (p *lifecycleProvider) start(ctx context.Context, req *modelcall.CompletionRequest) (context.Context, *requestLifecycle) {
	id := observability.CallIdentityFromContext(ctx)
	callID := req.Debug.CallID
	if callID == "" {
		if id.CallID != "" && (req.Debug.Purpose == "" || req.Debug.Purpose == id.Purpose) {
			callID = id.CallID
		} else {
			callID = uuid.NewString()
		}
		req.Debug.CallID = callID
	}
	if id.CallID != callID {
		role := observability.CallRoleCoordinator
		if req.Debug.Purpose != "" && req.Debug.Purpose != "model_turn" {
			role = observability.CallRoleUtility
		} else if req.Debug.ParentSessionID != "" {
			role = observability.CallRoleWorker
		}
		id = observability.CallIdentity{
			SessionID: req.Debug.SessionID,
			CallID:    callID,
			Role:      role,
			Purpose:   req.Debug.Purpose,
			SpanID:    observability.NextSpanID(),
		}
		ctx = observability.WithCallIdentity(ctx, id)
	}
	attrs := []any{
		"call_id", callID, "session_id", req.Debug.SessionID,
		"provider_id", p.ID(), "model", req.Model, "purpose", req.Debug.Purpose,
	}
	if id.TurnID != "" {
		attrs = append(attrs, "turn_id", id.TurnID)
	}
	if id.AttemptID != "" {
		attrs = append(attrs, "attempt_id", id.AttemptID)
	}
	if id.Role != "" {
		attrs = append(attrs, "role", string(id.Role))
	}
	if id.ParentSpanID != "" {
		attrs = append(attrs, "parent_span_id", id.ParentSpanID)
	}
	if id.SpanID != "" {
		attrs = append(attrs, "span_id", id.SpanID)
	}
	trace := &requestLifecycle{started: time.Now(), attrs: attrs}
	ctx = context.WithValue(ctx, requestLifecycleKey{}, trace)
	trace.record(ctx, "preparing")
	return ctx, trace
}

func (p *lifecycleProvider) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	return p.completeAdmitted(ctx, req, nil)
}

func (p *lifecycleProvider) completeAdmitted(ctx context.Context, req modelcall.CompletionRequest, adm *callAdmission) (*modelcall.Completion, error) {
	ctx, trace := p.start(ctx, &req)
	out, err := completeWithAdmission(ctx, p.Provider, req, adm)
	trace.record(ctx, "finished", "dispatched", trace.dispatched.Load(), "failed", err != nil)
	return out, err
}

func (p *lifecycleProvider) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	return p.streamAdmitted(ctx, req, nil)
}

func (p *lifecycleProvider) streamAdmitted(ctx context.Context, req modelcall.CompletionRequest, adm *callAdmission) (<-chan modelcall.StreamChunk, error) {
	ctx, trace := p.start(ctx, &req)
	ch, err := streamWithAdmission(ctx, p.Provider, req, adm)
	if err != nil {
		trace.record(ctx, "finished", "dispatched", trace.dispatched.Load(), "failed", true)
		return nil, err
	}
	out := make(chan modelcall.StreamChunk, 64)
	go func() {
		defer close(out)
		first, outcome := true, streamOutcomeAbandoned
		for chunk := range ch {
			if chunk.Err != nil {
				outcome = streamOutcomeFailed
			} else if chunk.Done {
				outcome = streamOutcomeCompleted
			}
			if first && streamChunkHasOutput(chunk) {
				trace.record(ctx, "first_output")
				first = false
			}
			if !modelcall.SendChunk(ctx, out, chunk) {
				outcome = streamOutcomeAbandoned
				modelcall.DrainStream(ch)
				break
			}
		}
		trace.record(ctx, "finished", "outcome", outcome, "dispatched", trace.dispatched.Load(), "failed", outcome != streamOutcomeCompleted)
	}()
	return out, nil
}

// streamOutcome is how a stream ended. A consumer that cancels after the
// terminal chunk has still received a completed stream.
type streamOutcome string

const (
	// streamOutcomeCompleted: the terminal chunk arrived without an error.
	streamOutcomeCompleted streamOutcome = "completed"
	// streamOutcomeFailed: the stream carried an error.
	streamOutcomeFailed streamOutcome = "failed"
	// streamOutcomeAbandoned: the stream closed before its terminal chunk, or
	// the consumer stopped reading.
	streamOutcomeAbandoned streamOutcome = "abandoned"
)

// dispatchProvider starts network timing only after local policy and screening.
type dispatchProvider struct{ modelcall.Provider }

func dispatchContext(ctx context.Context, adm *callAdmission) context.Context {
	adm.markDispatched()
	notifyDispatch(ctx)
	trace := lifecycleFromContext(ctx)
	if trace == nil {
		return ctx
	}
	trace.dispatched.Store(true)
	trace.dispatch.Do(func() { trace.record(ctx, "dispatch") })
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GetConn:              func(string) { trace.record(ctx, "connection_wait", "http_attempt", trace.attempt.Add(1)) },
		GotConn:              func(info httptrace.GotConnInfo) { trace.record(ctx, "connected", "reused", info.Reused) },
		WroteRequest:         func(info httptrace.WroteRequestInfo) { trace.record(ctx, "request_written", "failed", info.Err != nil) },
		GotFirstResponseByte: func() { trace.record(ctx, "response_started") },
	})
}

func (p *dispatchProvider) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	return p.completeAdmitted(ctx, req, nil)
}

func (p *dispatchProvider) completeAdmitted(ctx context.Context, req modelcall.CompletionRequest, adm *callAdmission) (*modelcall.Completion, error) {
	return p.Provider.Complete(dispatchContext(ctx, adm), req)
}

func (p *dispatchProvider) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	return p.streamAdmitted(ctx, req, nil)
}

func (p *dispatchProvider) streamAdmitted(ctx context.Context, req modelcall.CompletionRequest, adm *callAdmission) (<-chan modelcall.StreamChunk, error) {
	return p.Provider.Stream(dispatchContext(ctx, adm), req)
}
