package openaicompat

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerhttp"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
	openai "github.com/sashabaranov/go-openai"
)

func (p *Provider) postChatCompletion(ctx context.Context, model string, body []byte, reqHeaders map[string]string) (*chatCompletionResponseWire, error) {
	resp, err := p.postChatWithHTTPRetry(ctx, model, body, p.completeClient, reqHeaders)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	respBody, err := providerhttp.ReadCompletionResponse("openai", resp)
	if err != nil {
		return nil, failure.InterruptedResponse(ctx, p.id, model, err)
	}
	var wire chatCompletionResponseWire
	if err := json.Unmarshal(respBody, &wire); err != nil {
		return nil, fmt.Errorf("openai: decode response: %w", err)
	}
	return &wire, nil
}

// postChatWithHTTPRetry POSTs until a 2xx response or the http_retry budget is spent.
func (p *Provider) postChatWithHTTPRetry(ctx context.Context, model string, body []byte, client *http.Client, reqHeaders map[string]string) (*http.Response, error) {
	resp, err := providerretry.RunProviderAttempts(ctx, providerretry.ProviderAttempt{
		ProviderID:   p.id,
		Model:        model,
		RefusalCodes: providerprofile.ModelRefusalCodesFor(p.Profile()),
		Policy:       p.httpRetry,
		Send: func(attemptCtx context.Context) (*http.Response, error) {
			return p.postChat(attemptCtx, model, body, client, reqHeaders)
		},
		Describe: func(status int, respBody []byte) error {
			return providerretry.FormatOpenAIProviderError(&openai.RequestError{
				HTTPStatusCode: status,
				Body:           respBody,
			})
		},
	})
	if err != nil {
		if tooSmall, ok := failure.AsProviderContextTooSmall(err); ok && tooSmall != nil && tooSmall.MaxContext > 0 {
			p.RecordContextWindow(model, tooSmall.MaxContext, tooSmall.Source, true)
		}
	}
	return resp, err
}

func (p *Provider) postChat(ctx context.Context, model string, body []byte, client *http.Client, reqHeaders map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.chatCompletionURL(model), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	credential := p.apiKey
	if p.tokenSource != nil {
		tok, tokErr := p.tokenSource(ctx)
		if tokErr != nil {
			return nil, tokErr
		}
		credential = tok
	}
	if strings.TrimSpace(credential) != "" {
		req.Header.Set(p.http.authHeader, p.http.authScheme+credential)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	for k, v := range p.extraHeaders {
		req.Header.Set(k, v)
	}
	for k, v := range reqHeaders {
		if strings.TrimSpace(k) == "" || strings.TrimSpace(v) == "" {
			continue
		}
		req.Header.Set(k, v)
	}
	if client == nil {
		client = providerhttp.RequestClient()
	}
	resp, err := providerwire.RecordHTTPAttempt(modelcall.AttemptCaptureFromContext(ctx), req, client.Do)
	if err != nil {
		return nil, err
	}
	return resp, nil
}

// promptCacheRequestHeaders returns projected prompt-cache headers.
func (p *Provider) promptCacheRequestHeaders(req modelcall.CompletionRequest) map[string]string {
	req.Model = p.ResolveModel(req)
	entry, _ := p.ModelEntry(req.Model)
	proj := providerwire.ProjectPromptCacheForRoute(p.id, req, p.profile.PromptCache, entry.EffectiveCapabilities())
	if proj.SessionAffinityHeader == "" || proj.SessionAffinityValue == "" {
		return nil
	}
	return map[string]string{proj.SessionAffinityHeader: proj.SessionAffinityValue}
}

// chatCompletionURL builds the configured chat-completion endpoint.
func (p *Provider) chatCompletionURL(_ string) string {
	base := strings.TrimRight(p.baseURL, "/")
	return base + "/chat/completions"
}

func (p *Provider) streamChatCompletionFromResponse(ctx context.Context, req modelcall.CompletionRequest, resp *http.Response) (<-chan modelcall.StreamChunk, error) {
	ch := make(chan modelcall.StreamChunk)
	go func() {
		defer close(ch)
		defer func() { _ = resp.Body.Close() }()

		var sawOutput bool
		var sawTerminal bool
		var end modelcall.StreamEnd
		toolAcc := make(map[int]*providerwire.StreamTool)
		reasoningAcc := newReasoningDetailAccumulator()
		var lastToolProgress time.Time

		scanner := newSSEScanner(resp.Body)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			if line == "" || !strings.HasPrefix(line, "data:") {
				continue
			}
			payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			if payload == "[DONE]" {
				sawTerminal = true
				break
			}
			var chunk chatCompletionStreamChunkWire
			if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
				end.Send(ctx, ch, modelcall.StreamChunk{Err: fmt.Errorf("openai-compatible: malformed SSE payload: %w", err)})
				return
			}
			if end.RouteProvider == "" {
				end.RouteProvider = boundedRouteField(chunk.Provider)
			}
			if end.GenerationID == "" {
				end.GenerationID = boundedRouteField(chunk.ID)
			}
			if chunk.Usage != nil {
				end.Usage = NormalizeUsage(chunk.Usage)
			}
			if envErr, chunkFinish := chunk.envelopeError(); envErr != nil {
				if chunkFinish != "" {
					end.FinishReason = chunkFinish
				}
				end.Send(ctx, ch, modelcall.StreamChunk{
					Err: failure.InterruptedResponse(ctx, p.id, p.ResolveModel(req), envErr),
				})
				return
			}
			if len(chunk.Choices) == 0 {
				continue
			}
			choice := chunk.Choices[0]
			if choice.FinishReason != "" {
				end.FinishReason = string(choice.FinishReason)
				sawTerminal = true
			}
			delta := choice.Delta
			output := modelcall.StreamChunk{
				Content:          delta.Content,
				Reasoning:        reasoningWireText(delta.Reasoning, delta.ReasoningContent),
				ReasoningPresent: len(delta.ReasoningDetails) > 0,
				RouteProvider:    end.RouteProvider,
				GenerationID:     end.GenerationID,
			}
			if len(delta.ReasoningDetails) > 0 {
				before := reasoningAcc.reasoningText()
				reasoningAcc.merge(delta.ReasoningDetails)
				if output.Reasoning == "" {
					output.Reasoning = strings.TrimPrefix(reasoningAcc.reasoningText(), before)
				}
			}
			if output.Content != "" {
				sawOutput = true
			}
			// A wire delta's channels must reach classification together.
			if output.Content != "" || output.Reasoning != "" || output.ReasoningPresent {
				if !modelcall.SendChunk(ctx, ch, output) {
					return
				}
			}
			if len(delta.ToolCalls) > 0 {
				if err := mergeStreamToolDeltas(toolAcc, delta.ToolCalls); err != nil {
					end.Send(ctx, ch, modelcall.StreamChunk{Err: fmt.Errorf("openai-compatible: malformed tool stream: %w", err)})
					return
				}
				sawOutput = true
				if partial := providerwire.CollectToolCalls(toolAcc, false, false); len(partial) > 0 {
					now := time.Now()
					if lastToolProgress.IsZero() || now.Sub(lastToolProgress) >= 500*time.Millisecond {
						lastToolProgress = now
						if !modelcall.SendChunk(ctx, ch, modelcall.StreamChunk{ToolCalls: partial, Progress: true, RouteProvider: end.RouteProvider, GenerationID: end.GenerationID}) {
							return
						}
					}
				}
			}
		}
		if err := failure.ClassifyStreamEnd(ctx, p.id, p.ResolveModel(req), scanner.Err(), sawTerminal, sawOutput || len(toolAcc) > 0, "stream ended before a terminal event", true); err != nil {
			end.Send(ctx, ch, modelcall.StreamChunk{Err: err})
			return
		}
		// Reasoning details are complete only at stream end.
		var reasoningDetails []json.RawMessage
		if !reasoningAcc.empty() {
			reasoningDetails = reasoningAcc.details()
		}
		model := p.ResolveModel(req)
		entry, _ := p.ModelEntry(model)
		maxTokens := p.resolveRequestControls(req, model, controlOpts{}).MaxTokens
		if len(toolAcc) > 0 {
			toolCalls, toolDiags := providerwire.CollectToolCallsWithDiagnostics(toolAcc, failure.IsOutputLimitFinishReason(end.FinishReason), true)
			var truncErr error
			if failure.IsOutputLimitFinishReason(end.FinishReason) && modelcall.HasTruncatedToolCall(toolCalls) {
				truncErr = modelcall.NewOutputTruncatedError(p.id, model, end.FinishReason, end.Usage, maxTokens, entry, toolCalls)
			}
			end.Send(ctx, ch, modelcall.StreamChunk{
				ToolCalls:           toolCalls,
				ToolArgsDiagnostics: toolDiags,
				ReasoningDetails:    reasoningDetails,
				Err:                 truncErr,
			})
			return
		}
		if !sawOutput {
			end.Send(ctx, ch, modelcall.StreamChunk{
				Err: modelcall.EmptyOrTruncatedOutputError(p.id, model, end.FinishReason, EmptyCompletionRetryable(end.FinishReason), end.FinishReason != "", end.Usage, maxTokens, entry, nil),
			})
			return
		}
		end.Send(ctx, ch, modelcall.StreamChunk{ReasoningDetails: reasoningDetails, Err: modelcall.OutputTruncation(req, p.id, model, end.FinishReason, end.Usage, false)})
	}()
	return ch, nil
}

func newSSEScanner(r io.Reader) *bufio.Scanner {
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	return scanner
}
