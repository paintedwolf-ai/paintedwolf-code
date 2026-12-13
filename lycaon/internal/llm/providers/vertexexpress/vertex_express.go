// Package vertexexpress implements the native Vertex express content protocol and stream decoder.
package vertexexpress

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerhttp"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// vertexExpressDefaultMaxTokens is the fallback completion cap.
const vertexExpressDefaultMaxTokens = 8192

// vertexExpressPublisherPath scopes requests to first-party publisher models.
const vertexExpressPublisherPath = "/publishers/google/models/"

// Provider calls the native express-mode content API.
// It uses API-key authentication and a global publisher-model endpoint.
type Provider struct {
	id        string
	baseURL   string
	apiKey    string
	profile   providerprofile.Profile
	client    *http.Client
	httpRetry providerretry.ProviderHTTPRetry
	modelcall.Catalog
}

// New constructs the native Vertex express AI provider.
func New(id, baseURL, apiKey string, models []modelinfo.Entry) *Provider {
	return &Provider{
		id:      id,
		baseURL: strings.TrimRight(baseURL, "/"),
		apiKey:  apiKey,
		Catalog: modelcall.NewCatalog("vertex-express", models),
		profile: providerprofile.VertexExpress(),
		client:  providerhttp.RequestClient(),
	}
}

// WithEffectiveModels replaces the model catalog with the merged model list.
func (p *Provider) WithEffectiveModels(models []modelinfo.Entry) *Provider {
	next := *p
	next.Catalog = p.WithModels(models)
	return &next
}

// WithHTTPRetry sets the per-provider chat HTTP retry policy.
func (p *Provider) WithHTTPRetry(policy providerretry.ProviderHTTPRetry) *Provider {
	p.httpRetry = policy.Clone()
	return p
}

// WithPromptCache sets the provider's prompt-cache policy.
func (p *Provider) WithPromptCache(policy providerprofile.PromptCachePolicy) *Provider {
	p.profile.PromptCache = policy
	return p
}

func (p *Provider) ID() string                       { return p.id }
func (p *Provider) Profile() providerprofile.Profile { return p.profile }

// Prepare projects a completion onto the native content wire.
func (p *Provider) Prepare(req modelcall.CompletionRequest) Request {
	return p.prepareWithProvenance(&req)
}

func (p *Provider) prepareWithProvenance(req *modelcall.CompletionRequest) Request {
	model := p.ResolveModel(*req)
	entry, _ := p.ModelEntry(model)
	vision := modelinfo.Supported(entry.EffectiveCapabilities().Vision)
	msgs := providerwire.PrepareMessagesForVision(req.Messages, vision, req.Debug.SessionID)
	var system *vertexExpressContent
	var contents []vertexExpressContent
	if req.Provenance != nil {
		var sysOrigins []int
		var msgOrigins []vertexPartOrigin
		system, contents, sysOrigins, msgOrigins = projectMessagesWithOrigins(msgs, vision, req.Debug.SessionID)
		attachWireProvenanceFromOrigins(req, sysOrigins, msgOrigins)
	} else {
		system, contents = ProjectMessages(msgs, vision, req.Debug.SessionID)
	}

	cfg := p.resolveRequestControls(*req, model)
	out := Request{Contents: contents, SystemInstruction: system, Tools: ProjectTools(req.Tools), GenerationConfig: &cfg}
	if len(req.Tools) > 0 && !req.ToolsCallable() {
		out.ToolConfig = &vertexExpressToolConfig{FunctionCallingConfig: vertexExpressFunctionCallingConfig{Mode: "NONE"}}
	}
	return out
}

// modelURL builds a global endpoint with optional SSE framing.
func (p *Provider) modelURL(model, method string, stream bool) string {
	url := p.baseURL + vertexExpressPublisherPath + model + ":" + method
	if stream {
		url += "?alt=sse"
	}
	return url
}

func (p *Provider) newHTTPRequest(ctx context.Context, url string, body []byte) (*http.Request, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	// Keep the key out of request URLs and URL logs.
	httpReq.Header.Set("x-goog-api-key", p.apiKey)
	httpReq.Header.Set("content-type", "application/json")
	httpReq.Header.Set("accept", "application/json")
	return httpReq, nil
}

func (p *Provider) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	body, err := literaljson.Marshal(p.prepareWithProvenance(&req))
	if err != nil {
		return nil, err
	}
	model := p.ResolveModel(req)
	url := p.modelURL(model, "generateContent", false)
	req.ControlCapture.RecordDispatchWithDialect(req, modelcall.WireDialectVertexExpress, body)
	ctx = modelcall.WithAttemptCapture(ctx, req.ControlCapture)
	ctx, attemptSlot := modelcall.WithAttemptSeqSlot(ctx)
	resp, err := p.doGenerateContentWithHTTPRetry(ctx, model, url, body)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	respBody, err := providerhttp.ReadCompletionResponse("vertex express", resp)
	if err != nil {
		return nil, failure.InterruptedResponse(ctx, p.id, model, err)
	}
	var wire vertexExpressResponse
	if err := json.Unmarshal(respBody, &wire); err != nil {
		return nil, fmt.Errorf("vertex express: decode response: %w", err)
	}
	if len(wire.Candidates) == 0 {
		reason := ""
		retryable := true
		if wire.PromptFeedback != nil {
			reason = strings.TrimSpace(wire.PromptFeedback.BlockReason)
			retryable = reason == ""
		}
		return nil, &failure.ProviderEmptyCompletionError{
			ProviderID: p.id,
			Model:      model,
			Retryable:  retryable,
			Reason:     reason,
		}
	}
	out := mapVertexExpressResponse(&wire)
	if out == nil {
		return nil, &failure.ProviderEmptyCompletionError{ProviderID: p.id, Model: model, Retryable: true}
	}
	if seq := int(attemptSlot.Load()); seq > 0 {
		req.ControlCapture.BindPhysicalAttemptUsage(seq, modelcall.AttemptOutcomeSucceeded, &out.Usage)
	}
	// Reasoning alone does not make a transcript turn nonempty.
	hasOutput := out.Content != "" || len(out.ToolCalls) > 0
	if !hasOutput && failure.IsOutputLimitFinishReason(wire.Candidates[0].FinishReason) {
		entry, _ := p.ModelEntry(model)
		return out, modelcall.NewOutputTruncatedError(p.id, model, wire.Candidates[0].FinishReason, out.Usage, modelcall.EffectiveOutputMaxTokens(req, entry), entry, out.ToolCalls)
	}
	if err := vertexExpressEmptyOutputErr(p.id, model, wire.Candidates[0].FinishReason, hasOutput); err != nil {
		return out, err
	}
	return out, modelcall.OutputTruncation(req, p.id, model, wire.Candidates[0].FinishReason, out.Usage, len(out.ToolCalls) > 0)
}

func (p *Provider) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	body, err := literaljson.Marshal(p.prepareWithProvenance(&req))
	if err != nil {
		return nil, err
	}
	model := p.ResolveModel(req)
	url := p.modelURL(model, "streamGenerateContent", true)
	req.ControlCapture.RecordDispatchWithDialect(req, modelcall.WireDialectVertexExpress, body)
	ctx = modelcall.WithAttemptCapture(ctx, req.ControlCapture)
	ctx, attemptSlot := modelcall.WithAttemptSeqSlot(ctx)
	resp, err := p.doGenerateContentWithHTTPRetry(ctx, model, url, body) //nolint:bodyclose // The reader goroutine closes the body.
	if err != nil {
		return nil, err
	}
	return p.streamFromResponse(ctx, req, resp, int(attemptSlot.Load())), nil
}

func (p *Provider) doGenerateContentWithHTTPRetry(ctx context.Context, model, url string, body []byte) (*http.Response, error) {
	return providerretry.RunProviderAttempts(ctx, providerretry.ProviderAttempt{
		ProviderID:   p.id,
		Model:        model,
		RefusalCodes: providerprofile.ModelRefusalCodesFor(p.Profile()),
		Policy:       p.httpRetry,
		Send: func(attemptCtx context.Context) (*http.Response, error) {
			httpReq, err := p.newHTTPRequest(attemptCtx, url, body)
			if err != nil {
				return nil, err
			}
			resp, _, err := providerwire.RecordHTTPAttempt(attemptCtx, modelcall.AttemptCaptureFromContext(attemptCtx), modelcall.WireDialectVertexExpress, httpReq, body, p.client.Do)
			return resp, err
		},
		Describe: vertexExpressHTTPError,
	})
}

// streamFromResponse folds full SSE frames into incremental host chunks.
// Usage totals replace earlier values.
func (p *Provider) streamFromResponse(ctx context.Context, req modelcall.CompletionRequest, resp *http.Response, attemptSeq int) <-chan modelcall.StreamChunk {
	model := p.ResolveModel(req)
	ch := make(chan modelcall.StreamChunk)
	binder := modelcall.NewStreamAttemptBinder(req.ControlCapture, attemptSeq)
	go func() {
		defer close(ch)
		defer func() { _ = resp.Body.Close() }()

		var usage modelcall.TokenUsage
		streamOutcome := modelcall.AttemptOutcomeUnknown
		defer func() {
			binder.ObserveUsage(usage)
			if streamOutcome == modelcall.AttemptOutcomeUnknown && ctx.Err() != nil {
				streamOutcome = modelcall.AttemptOutcomeCanceled
			}
			binder.Finish(streamOutcome)
		}()
		var toolCalls []api.ToolCall
		var finishReason string
		var promptBlockReason string
		sawOutput := false
		sawTerminal := false

		scanner := bufio.NewScanner(resp.Body)
		scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if !strings.HasPrefix(line, "data:") {
				continue
			}
			payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if payload == "" {
				continue
			}
			var frame vertexExpressResponse
			if err := json.Unmarshal([]byte(payload), &frame); err != nil {
				modelcall.SendChunk(ctx, ch, modelcall.StreamChunk{Err: fmt.Errorf("vertex express: malformed SSE payload: %w", err), Done: true})
				return
			}
			if frame.UsageMetadata != nil {
				usage = tokenUsageFromVertexExpress(frame.UsageMetadata)
			}
			if frame.PromptFeedback != nil && strings.TrimSpace(frame.PromptFeedback.BlockReason) != "" {
				promptBlockReason = strings.TrimSpace(frame.PromptFeedback.BlockReason)
			}
			if len(frame.Candidates) == 0 {
				continue
			}
			if r := strings.TrimSpace(frame.Candidates[0].FinishReason); r != "" {
				finishReason = r
				sawTerminal = true
			}
			for _, part := range frame.Candidates[0].Content.Parts {
				switch {
				case part.FunctionCall != nil:
					sawOutput = true
					toolCalls = append(toolCalls, api.ToolCall{
						ID:   providerwire.NewToolCallID(),
						Name: part.FunctionCall.Name,
						Args: part.FunctionCall.Args,
					})
					if !modelcall.SendChunk(ctx, ch, modelcall.StreamChunk{ToolCalls: toolCalls, Progress: true}) {
						return
					}
				case part.Thought:
					// Reasoning alone does not make a transcript turn nonempty.
					if part.Text != "" {
						if !modelcall.SendChunk(ctx, ch, modelcall.StreamChunk{Reasoning: part.Text}) {
							return
						}
					}
				default:
					if part.Text != "" {
						sawOutput = true
						if !modelcall.SendChunk(ctx, ch, modelcall.StreamChunk{Content: part.Text}) {
							return
						}
					}
				}
			}
		}
		if err := failure.ClassifyStreamEnd(ctx, p.id, model, scanner.Err(), sawTerminal, sawOutput || len(toolCalls) > 0, promptBlockReason, promptBlockReason == ""); err != nil {
			if ctx.Err() != nil {
				streamOutcome = modelcall.AttemptOutcomeCanceled
			} else {
				streamOutcome = modelcall.AttemptOutcomeFailed
			}
			modelcall.SendChunk(ctx, ch, modelcall.StreamChunk{Err: err, Usage: usage, Done: true})
			return
		}
		// Preserve the finish reason for an empty filtered stream.
		if !sawOutput && failure.IsOutputLimitFinishReason(finishReason) {
			entry, _ := p.ModelEntry(model)
			modelcall.SendChunk(ctx, ch, modelcall.StreamChunk{
				Err:          modelcall.NewOutputTruncatedError(p.id, model, finishReason, usage, modelcall.EffectiveOutputMaxTokens(req, entry), entry, toolCalls),
				Usage:        usage,
				FinishReason: finishReason,
				Done:         true,
			})
			return
		}
		if err := vertexExpressEmptyOutputErr(p.id, model, finishReason, sawOutput); err != nil {
			modelcall.SendChunk(ctx, ch, modelcall.StreamChunk{Err: err, Usage: usage, FinishReason: finishReason, Done: true})
			return
		}
		streamOutcome = modelcall.AttemptOutcomeSucceeded
		modelcall.SendChunk(ctx, ch, modelcall.StreamChunk{ToolCalls: toolCalls, Usage: usage, FinishReason: finishReason, Done: true, Err: modelcall.OutputTruncation(req, p.id, model, finishReason, usage, len(toolCalls) > 0)})
	}()
	return ch
}

func vertexExpressHTTPError(status int, body []byte) error {
	msg := strings.TrimSpace(string(body))
	// Error bodies may be wrapped in a single-element array.
	var single struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &single) == nil && single.Error.Message != "" {
		msg = single.Error.Message
	} else {
		var batch []struct {
			Error struct {
				Message string `json:"message"`
			} `json:"error"`
		}
		if json.Unmarshal(body, &batch) == nil && len(batch) > 0 && batch[0].Error.Message != "" {
			msg = batch[0].Error.Message
		}
	}
	return fmt.Errorf("vertex express: HTTP %d: %s", status, msg)
}

var _ modelcall.Provider = (*Provider)(nil)

// CloseIdleConnections releases cached connections without interrupting active requests.
func (p *Provider) CloseIdleConnections() {
	providerhttp.Retire(p.client)
}
