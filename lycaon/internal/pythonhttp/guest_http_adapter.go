package pythonhttp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/egressgate"
	"github.com/lycaon/lycaon/internal/httpaction"
	"github.com/lycaon/lycaon/internal/outboundhttp"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

var errClosedByGuest = errors.New("guest closed response")

var ErrStreamHandleNotFound = errors.New("guest HTTP stream handle not found")

type GuestHTTPRequest struct {
	Method        string            `json:"method"`
	URL           string            `json:"url"`
	Headers       map[string]string `json:"headers"`
	OversizedBody bool              `json:"oversized_body,omitempty"`
	BodyBase64    string            `json:"body_base64"`
	TimeoutMillis int64             `json:"timeout_ms"`
	Stream        bool              `json:"stream"`
	Redirects     string            `json:"redirects"`
}

type GuestHTTPResponse struct {
	StatusCode     int                               `json:"status_code,omitempty"`
	Headers        map[string]string                 `json:"headers,omitempty"`
	FinalURL       string                            `json:"final_url,omitempty"`
	Redirects      []pythonadmission.HTTPRedirectHop `json:"redirects,omitempty"`
	StreamHandleID string                            `json:"stream_handle_id,omitempty"`
	Timeout        bool                              `json:"timeout,omitempty"`
	DecodingError  bool                              `json:"decoding_error,omitempty"`
	Error          string                            `json:"error,omitempty"`
}

type GuestHTTPStreamChunk struct {
	DataBase64     string `json:"data_base64,omitempty"`
	EOF            bool   `json:"eof,omitempty"`
	PartialFailure bool   `json:"partial_failure,omitempty"`
	Timeout        bool   `json:"timeout,omitempty"`
	DecodingError  bool   `json:"decoding_error,omitempty"`
	Error          string `json:"error,omitempty"`
}

type HTTPAuthority struct {
	DestinationScreener        pythonevidence.SecretScreener
	EchoScreen                 *secretcap.EchoScreen
	ReviewLoopback             httpaction.ReviewLoopbackPort
	NewIdleTimer               outboundhttp.IdleTimerFactory
	Deps                       httpaction.Deps
	Tool                       tools.ToolContext
	TLS                        *outboundhttp.ClientTLS
	BufferedLimit, StreamLimit int64
}

type GuestHTTPAdapter struct {
	authority           HTTPAuthority
	executionID, callID string
	observer            pythonruntime.OperationObserver
	evidence            pythonadmission.EvidenceSink
	latch               *pythonruntime.StopLatch
	seq                 atomic.Uint64
	mu                  sync.Mutex
	streams             map[string]*guestStreamHandle
}

func NewGuestHTTPAdapter(authority HTTPAuthority, execID, callID string, observer pythonruntime.OperationObserver, evidence pythonadmission.EvidenceSink, latch *pythonruntime.StopLatch) *GuestHTTPAdapter {
	authority.Tool.Local.PortReviews = &tools.InvocationPortReviews{ExecutionID: execID}
	return &GuestHTTPAdapter{authority: authority, executionID: execID, callID: callID, observer: observer, evidence: evidence, latch: latch, streams: make(map[string]*guestStreamHandle)}
}

func (a *GuestHTTPAdapter) HandleJSON(ctx context.Context, raw []byte) ([]byte, error) {
	id := fmt.Sprintf("http-%s-%d", a.executionID, a.seq.Add(1))
	var destination string
	refuse := func(cause string) ([]byte, error) {
		stop := pythonruntime.TerminalStop{OperationID: id, Code: policycode.CommandEffectNotAllowed, Reason: cause}
		return nil, a.stopRequest(stop, destination)
	}
	var req GuestHTTPRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return refuse("invalid prepared HTTP request")
	}
	target, err := url.Parse(req.URL)
	if err == nil && target.Scheme != "" && target.Hostname() != "" {
		destination = a.screenDestination(target.String())
	}
	if err != nil && urlHoldsReference(req.URL) {
		// Retain the attempted admission before prepareGuestRequest returns
		// the position-bearing refusal. Never dispatch the repaired URL.
		if recorded := outboundhttp.RecordURL(req.URL); recorded != "" {
			target, err = url.Parse(recorded)
		}
	}
	if err != nil {
		stop := pythonruntime.TerminalStop{OperationID: id, Code: policycode.CommandEffectNotAllowed, Reason: "invalid prepared request URL", InvalidPreparedURL: true}
		return nil, a.stopRequest(stop, destination)
	}
	dec, err := a.observer.Admit(ctx, pythonruntime.ReachedOperation{HTTPDestination: destination, ExecutionID: a.executionID, OperationID: id, Family: pythonruntime.EffectHTTP, Operation: "http.request", Target: pythonruntime.CanonicalTarget{Namespace: "http", RootID: target.Host, RelPath: target.EscapedPath()}, Args: map[string]any{"method": outboundhttp.RecordMethod(req.Method)}})
	if err != nil {
		return nil, a.stopRequest(httpStop(id, err), destination)
	}
	if dec.Kind != pythonruntime.DecisionAllow {
		if dec.Stop != nil {
			stop := *dec.Stop
			if stop.Reason == "" {
				stop.Reason = "HTTP admission refused"
			}
			return nil, a.stopRequest(stop, destination)
		}
		return refuse("HTTP admission refused")
	}
	limit := a.authority.BufferedLimit
	if req.Stream {
		limit = a.authority.StreamLimit
	}
	if limit <= 0 || a.authority.Deps.Boundary == nil {
		return refuse("native HTTP owner unavailable")
	}
	head := make(chan GuestHTTPResponse, 1)
	exchangeCtx, cancel := context.WithCancelCause(ctx)
	h := &guestStreamHandle{destination: destination, pulls: make(chan guestPull), cancel: cancel, done: make(chan struct{})}
	a.mu.Lock()
	a.streams[id] = h
	a.mu.Unlock()
	go a.exchange(exchangeCtx, id, req, destination, limit, h, head)
	select {
	case res := <-head:
		if res.StreamHandleID == "" {
			a.closeStream(id, context.Canceled)
		}
		return json.Marshal(res)
	case <-ctx.Done():
		_ = a.stopRequest(httpStop(id, ctx.Err()), destination)
		return nil, ctx.Err()
	}
}

// stopRequest latches the screened diagnostic before the bridge returns to the guest.
func (a *GuestHTTPAdapter) stopRequest(stop pythonruntime.TerminalStop, destination string) error {
	for i := range stop.Redirects {
		stop.Redirects[i].URL = a.screenDestination(stop.Redirects[i].URL)
		stop.Redirects[i].Location = a.screenDestination(stop.Redirects[i].Location)
	}
	stop.Reason = pythonruntime.HTTPRequestReason(destination, stop.Reason)
	a.latch.Trigger(stop)
	return errors.New(stop.Reason)
}

func (a *GuestHTTPAdapter) exchange(ctx context.Context, id string, req GuestHTTPRequest, requestTarget string, limit int64, h *guestStreamHandle, head chan<- GuestHTTPResponse) {
	defer close(h.done)
	started := false
	opts := httpaction.ExchangeOptions{MaxBodyBytes: limit, NewIdleTimer: a.authority.NewIdleTimer, RedirectLimit: outboundhttp.MaxRedirectLimit, TLS: a.authority.TLS, WireHeaders: true, PreserveHeaderValues: true, ReviewLoopback: a.authority.ReviewLoopback}
	opts.StreamBody = func(native outboundhttp.ResponseHead, body io.Reader) error {
		started = true
		requestTarget = a.screenDestination(native.FinalURL)
		a.mu.Lock()
		h.destination = requestTarget
		a.mu.Unlock()
		res := a.responseHead(id, native)
		head <- res
		return h.serve(ctx, body, requestTarget)
	}
	tc := a.authority.Tool
	tool := tc.Invocation.EntryTool
	if tool == "" {
		tool = tc.Invocation.ToolName
	}
	if tool == "" {
		tool = "python"
	}
	description := "Python HTTP request"
	if method := outboundhttp.RecordMethod(req.Method); method != "unknown" {
		description = "Python HTTP " + method
	}
	ctx = egressgate.WithAttribution(ctx, confine.EgressCommand{
		SessionID: tc.Identity.SessionID, RootSessionID: tc.ChatSessionID(), ProjectID: tc.Identity.ProjectID,
		ProjectDir: tc.ActiveRootPath(), ToolCallID: tc.Identity.ToolCallID, ActionID: a.executionID,
		Image: "python", ToolName: tool, CommandLine: description,
	})
	ex, err := a.performPrepared(ctx, req, opts)
	rec := pythonadmission.HTTPRecord{Decision: pythonruntime.DecisionAllow, ExecutionID: a.executionID, OperationID: id, CallID: a.callID, Method: outboundhttp.RecordMethod(req.Method), URL: a.referenceURL(evidenceURL(req.URL)), FinalURL: a.referenceURL(evidenceURL(ex.FinalURL)), Redirects: a.evidenceRedirects(ex.Redirects), Status: ex.Response.Status, BytesSent: ex.Response.BodyBytesSent, BytesReceived: ex.Response.Bytes, BodyComplete: ex.Response.BodyComplete, EffectCertainty: toolcontract.EffectCompleted}
	res := GuestHTTPResponse{}
	if err != nil {
		if !started {
			rec.EffectCertainty = outboundhttp.EffectCertainty(err)
		}
		var decoding *outboundhttp.DecodingError
		res.Timeout = errors.Is(err, context.DeadlineExceeded)
		res.DecodingError = !res.Timeout && errors.As(err, &decoding)
		var transport *httpaction.TransportFailure
		if errors.As(err, &transport) {
			rec.BytesReceived = transport.ResponseBytes
			rec.BodyComplete = transport.BodyComplete
		}
		var progress *outboundhttp.ExchangeError
		if errors.As(err, &progress) {
			rec.BytesSent = progress.SentBodyBytes
			rec.Status = progress.LastStatus
			rec.Redirects = a.evidenceRedirects(progress.Redirects)
		}
		var redirect *outboundhttp.RedirectError
		if errors.As(err, &redirect) && len(redirect.Hops) > 0 {
			rec.Redirects = a.evidenceRedirects(redirect.Hops)
			if progress != nil && len(rec.Redirects) >= progress.RequestsStarted {
				rec.Redirects[len(rec.Redirects)-1].Admitted = false
			}
		}
		destination := requestTarget
		if n := len(rec.Redirects); n > 0 {
			destination = a.screenDestination(rec.Redirects[n-1].ToURL)
		}
		res.Error = guestTransferErrorAt(err, destination)
		if transport == nil {
			stop := httpStop(id, err)
			rec.Decision = pythonruntime.DecisionStop
			rec.StopCode = stop.Code
			if n := len(rec.Redirects); n > 0 && progress != nil && n >= progress.RequestsStarted {
				rec.Redirects[n-1].Admitted = false
				rec.Redirects[n-1].StopCode = rec.StopCode
			}
			res.Error = a.stopRequest(stop, destination).Error()
		}
		rec.Error = res.Error
		if transport != nil && started && errors.Is(err, context.Canceled) && errors.Is(context.Cause(ctx), errClosedByGuest) {
			rec.ClosedByGuest = true
			rec.Error = ""
			err = nil
		} else {
			rec.PartialFailure = rec.EffectCertainty != toolcontract.EffectNone
		}
	}
	h.wireBytes = rec.BytesReceived
	a.evidence.RecordHTTP(rec)
	a.observer.RecordOutcome(ctx, id, pythonruntime.OperationOutcome{Succeeded: err == nil, BytesTransferred: rec.BytesSent + rec.BytesReceived, Error: rec.Error})
	if !started {
		head <- res
	}
}

// httpStop admits only host-authored fields to the guest's terminal record.
func httpStop(id string, err error) pythonruntime.TerminalStop {
	stop := pythonruntime.TerminalStop{OperationID: id, Code: policycode.CommandEffectNotAllowed, Reason: "Host refused the HTTP request"}
	if reject := toolrejection.AsToolReject(err); reject != nil {
		stop.Code = reject.Code
		stop.SecretRequestPosition = reject.SecretRequestPosition
		if redirect := reject.ProtectedRedirect; redirect != nil {
			stop.Redirects = slices.Clone(redirect.Hops)
			stop.RedirectSecretReferences = redirect.References
		}
		stop.Reason = reject.Code.String()
		facts, valid := reject.HTTPFacts()
		if valid {
			stop.Port, stop.ControlledHeader = facts.Port, facts.ControlledHeader
		} else {
			stop.Reason = "Host refused the request with invalid HTTP refusal details"
		}
		if valid && reject.Code == policycode.ToolArgsInvalid {
			stop.Reason = "The prepared request failed native HTTP argument validation"
			if facts.BodyReason != "" {
				stop.Reason = facts.BodyReason
			}
		}
	} else if errors.Is(err, context.Canceled) {
		stop.Code = policycode.PythonCancelled
		stop.Reason = "HTTP request cancelled"
	}
	return stop
}

func (a *GuestHTTPAdapter) redirectHistory(hops []outboundhttp.Hop) []pythonadmission.HTTPRedirectHop {
	var history []pythonadmission.HTTPRedirectHop
	for _, hop := range hops {
		history = append(history, pythonadmission.HTTPRedirectHop{RedirectSecretReferences: hop.RedirectSecretReferences, FromURL: a.referenceURL(hop.URL), ToURL: a.referenceURL(hop.Location), StatusCode: hop.Status, Admitted: true})
	}
	return history
}

func (a *GuestHTTPAdapter) ReadStreamChunk(ctx context.Context, id string, size int) (result []byte, err error) {
	a.mu.Lock()
	h := a.streams[id]
	if h == nil {
		a.mu.Unlock()
		return nil, ErrStreamHandleNotFound
	}
	destination := h.destination
	a.mu.Unlock()
	defer func() {
		if err != nil {
			_ = a.stopRequest(httpStop(id, err), destination)
		}
	}()
	if size <= 0 || size > 32768 {
		size = 32768
	}
	pull := guestPull{size: size, reply: make(chan GuestHTTPStreamChunk, 1)}
	select {
	case h.pulls <- pull:
	case <-h.done:
		return nil, ErrStreamHandleNotFound
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	select {
	case chunk := <-pull.reply:
		if chunk.EOF || chunk.Error != "" {
			<-h.done
			a.closeStream(id, context.Canceled)
		}
		return json.Marshal(chunk)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (a *GuestHTTPAdapter) CloseStream(id string) int64 {
	return a.closeStream(id, errClosedByGuest)
}

func (a *GuestHTTPAdapter) closeStream(id string, cause error) int64 {
	a.mu.Lock()
	h := a.streams[id]
	delete(a.streams, id)
	a.mu.Unlock()
	if h != nil {
		h.cancel(cause)
		<-h.done
		return h.wireBytes
	}
	return 0
}

func (a *GuestHTTPAdapter) CloseAll() {
	a.mu.Lock()
	ids := make([]string, 0, len(a.streams))
	for id := range a.streams {
		ids = append(ids, id)
	}
	a.mu.Unlock()
	for _, id := range ids {
		a.closeStream(id, context.Canceled)
	}
	confine.ForgetEgressAction(a.authority.Tool.Identity.SessionID, a.executionID)
}

// screenDestination uses the same URL projection and active matcher as durable records.
func (a *GuestHTTPAdapter) screenDestination(raw string) string {
	screened, _ := pythonevidence.ScreenURL(a.authority.DestinationScreener, raw)
	return screened
}

func evidenceURL(text string) string {
	return outboundhttp.RecordURL(text)
}

func (a *GuestHTTPAdapter) evidenceRedirects(hops []outboundhttp.Hop) []pythonadmission.HTTPRedirectHop {
	history := a.redirectHistory(hops)
	for i := range history {
		history[i].FromURL = evidenceURL(history[i].FromURL)
		history[i].ToURL = evidenceURL(history[i].ToURL)
	}
	return history
}
