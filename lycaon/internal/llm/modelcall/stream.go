package modelcall

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// CollectStream assembles a stream and returns partial usage on failure.
func CollectStream(ch <-chan StreamChunk) (*Completion, []string, error) {
	var content strings.Builder
	var reasoning strings.Builder
	var tokens []string
	var toolCalls []api.ToolCall
	var finalizedToolCalls []api.ToolCall
	var toolArgsDiags map[string]toolcontract.ToolCallArgsDiagnostic
	var reasoningDetails []json.RawMessage
	var usage TokenUsage
	var attemptUsage *TokenUsage
	var providerID, model, routeProvider, generationID, finishReason string
	var fallback, scripted bool
	for chunk := range ch {
		if chunk.ResetAttempt() {
			content.Reset()
			tokens = nil
			reasoning.Reset()
			reasoningDetails = nil
			toolCalls = nil
			finalizedToolCalls = nil
			toolArgsDiags = nil
			attemptUsage = &TokenUsage{}
			routeProvider = ""
			generationID = ""
			finishReason = ""
		}
		if chunk.ProviderID != "" {
			providerID = chunk.ProviderID
			model = chunk.Model
		}
		if routeProvider == "" && chunk.RouteProvider != "" {
			routeProvider = chunk.RouteProvider
		}
		if generationID == "" && chunk.GenerationID != "" {
			generationID = chunk.GenerationID
		}
		if chunk.FinishReason != "" {
			finishReason = chunk.FinishReason
		}
		fallback = fallback || chunk.Fallback
		scripted = scripted || chunk.Scripted
		if chunk.Content != "" {
			content.WriteString(chunk.Content)
			tokens = append(tokens, chunk.Content)
		}
		if chunk.Reasoning != "" {
			reasoning.WriteString(chunk.Reasoning)
		}
		if len(chunk.ReasoningDetails) > 0 {
			reasoningDetails = chunk.ReasoningDetails
		}
		if len(chunk.ToolCalls) > 0 {
			toolCalls = chunk.ToolCalls
			if !chunk.Progress {
				finalizedToolCalls = chunk.ToolCalls
			}
		}
		if len(chunk.ToolArgsDiagnostics) > 0 {
			toolArgsDiags = chunk.ToolArgsDiagnostics
		}
		if chunk.Usage.Reported() {
			usage = chunk.Usage
		}
		if chunk.AttemptUsage != nil {
			copied := *chunk.AttemptUsage
			attemptUsage = &copied
		}
		if chunk.Err != nil {
			return &Completion{
				Content:             content.String(),
				Reasoning:           reasoning.String(),
				ReasoningDetails:    reasoningDetails,
				ToolCalls:           finalizedToolCalls,
				ToolArgsDiagnostics: toolArgsDiags,
				Usage:               usage,
				AttemptUsage:        attemptUsage,
				ProviderID:          providerID,
				Model:               model,
				RouteProvider:       routeProvider,
				GenerationID:        generationID,
				FinishReason:        finishReason,
				Fallback:            fallback,
				Scripted:            scripted,
			}, tokens, chunk.Err
		}
		if chunk.Done {
			break
		}
	}
	return &Completion{
		Content:             content.String(),
		Reasoning:           reasoning.String(),
		ReasoningDetails:    reasoningDetails,
		ToolCalls:           toolCalls,
		ToolArgsDiagnostics: toolArgsDiags,
		Usage:               usage,
		AttemptUsage:        attemptUsage,
		ProviderID:          providerID,
		Model:               model,
		RouteProvider:       routeProvider,
		GenerationID:        generationID,
		FinishReason:        finishReason,
		Fallback:            fallback,
		Scripted:            scripted,
	}, tokens, nil
}

// CollectStreamWithProgress publishes accumulated stream snapshots.
func CollectStreamWithProgress(ch <-chan StreamChunk, onProgress func(*Completion)) (*Completion, []string, error) {
	var content strings.Builder
	var reasoning strings.Builder
	var tokens []string
	var toolCalls []api.ToolCall
	var finalizedToolCalls []api.ToolCall
	var toolArgsDiags map[string]toolcontract.ToolCallArgsDiagnostic
	var reasoningDetails []json.RawMessage
	var usage TokenUsage
	var attemptUsage *TokenUsage
	var providerID, model, routeProvider, generationID, finishReason string
	var fallback, scripted bool
	var composingTokens int
	snapshot := func(calls []api.ToolCall) *Completion {
		return &Completion{
			ComposingTokens:     composingTokens,
			Content:             content.String(),
			Reasoning:           reasoning.String(),
			ReasoningDetails:    reasoningDetails,
			ToolCalls:           append([]api.ToolCall(nil), calls...),
			ToolArgsDiagnostics: toolArgsDiags,
			Usage:               usage,
			AttemptUsage:        attemptUsage,
			ProviderID:          providerID,
			Model:               model,
			RouteProvider:       routeProvider,
			GenerationID:        generationID,
			FinishReason:        finishReason,
			Fallback:            fallback,
			Scripted:            scripted,
		}
	}
	for chunk := range ch {
		if chunk.ResetAttempt() {
			content.Reset()
			tokens = nil
			reasoning.Reset()
			reasoningDetails = nil
			toolCalls = nil
			finalizedToolCalls = nil
			toolArgsDiags = nil
			attemptUsage = &TokenUsage{}
			routeProvider = ""
			generationID = ""
			finishReason = ""
		}
		if chunk.ProviderID != "" {
			providerID = chunk.ProviderID
			model = chunk.Model
		}
		if routeProvider == "" && chunk.RouteProvider != "" {
			routeProvider = chunk.RouteProvider
		}
		if generationID == "" && chunk.GenerationID != "" {
			generationID = chunk.GenerationID
		}
		if chunk.FinishReason != "" {
			finishReason = chunk.FinishReason
		}
		fallback = fallback || chunk.Fallback
		scripted = scripted || chunk.Scripted
		if chunk.Content != "" {
			content.WriteString(chunk.Content)
			tokens = append(tokens, chunk.Content)
		}
		if chunk.Reasoning != "" {
			reasoning.WriteString(chunk.Reasoning)
		}
		if len(chunk.ReasoningDetails) > 0 {
			reasoningDetails = chunk.ReasoningDetails
		}
		if len(chunk.ToolCalls) > 0 {
			toolCalls = chunk.ToolCalls
			if !chunk.Progress {
				finalizedToolCalls = chunk.ToolCalls
			}
		}
		if len(chunk.ToolArgsDiagnostics) > 0 {
			toolArgsDiags = chunk.ToolArgsDiagnostics
		}
		if chunk.Usage.Reported() {
			usage = chunk.Usage
		}
		if chunk.AttemptUsage != nil {
			copied := *chunk.AttemptUsage
			attemptUsage = &copied
		}
		changed := composingTokens != chunk.ComposingTokens
		composingTokens = chunk.ComposingTokens
		if chunk.Err != nil {
			return snapshot(finalizedToolCalls), tokens, chunk.Err
		}
		if onProgress != nil && (changed || chunk.ResetAttempt() || chunk.Content != "" || chunk.Reasoning != "" || len(chunk.ToolCalls) > 0) {
			onProgress(snapshot(toolCalls))
		}
		if chunk.Done {
			break
		}
	}
	out := snapshot(toolCalls)
	if onProgress != nil {
		onProgress(out)
	}
	return out, tokens, nil
}

// SendChunk delivers chunk to ch, returning false if ctx is canceled.
func SendChunk(ctx context.Context, ch chan<- StreamChunk, chunk StreamChunk) bool {
	select {
	case ch <- chunk:
		return true
	default:
	}
	select {
	case ch <- chunk:
		return true
	case <-ctx.Done():
		return false
	}
}

// StreamEnd is what a provider has stated about its answer so far. Every end of
// a stream goes through Send, so none of it is lost when the stream fails.
type StreamEnd struct {
	Usage         TokenUsage
	FinishReason  string
	RouteProvider string
	GenerationID  string
}

// Send delivers last as the terminal chunk together with the stated facts.
func (e *StreamEnd) Send(ctx context.Context, ch chan<- StreamChunk, last StreamChunk) bool {
	last.Usage = e.Usage
	last.FinishReason = e.FinishReason
	last.RouteProvider = e.RouteProvider
	last.GenerationID = e.GenerationID
	last.Done = true
	return SendChunk(ctx, ch, last)
}

// ErrStreamStall indicates no chunk arrived within the stall timeout.
var ErrStreamStall = errors.New("llm stream stalled: no activity within the stall timeout")

// GuardStreamStall forwards chunks from ch and invokes onStall if no chunk arrives within stall.
func GuardStreamStall(ctx context.Context, ch <-chan StreamChunk, stall time.Duration, onStall func()) <-chan StreamChunk {
	if ch == nil || stall <= 0 {
		return ch
	}
	out := make(chan StreamChunk)
	go func() {
		defer close(out)
		timer := time.NewTimer(stall)
		defer timer.Stop()
		for {
			select {
			case chunk, ok := <-ch:
				if !ok {
					return
				}
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				timer.Reset(stall)
				select {
				case out <- chunk:
				case <-ctx.Done():
					DrainStream(ch)
					return
				}
			case <-timer.C:
				if onStall != nil {
					onStall()
				}
				DrainStream(ch)
				return
			}
		}
	}()
	return out
}

// DrainStream reads ch to close so the provider goroutine behind it — already
// unblocked by the canceled stream context — can run its deferred cleanup.
func DrainStream(ch <-chan StreamChunk) {
	for range ch {
	}
}
