package nativegen

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"time"

	"github.com/lycaon/lycaon/internal/inference"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
)

type beginRequest struct {
	RequestID        uint64          `json:"request_id"`
	PromptTokens     []uint32        `json:"prompt_tokens"`
	MaxNewTokens     int             `json:"max_new_tokens"`
	Temperature      float32         `json:"temperature"`
	TopP             float32         `json:"top_p"`
	TopK             uint32          `json:"top_k"`
	Seed             uint64          `json:"seed"`
	CheckpointTokens int             `json:"checkpoint_tokens"`
	OutputContract   outputContract  `json:"output_contract"`
	OutputSchema     json.RawMessage `json:"output_schema,omitempty"`
}

func (p *Provider) Complete(ctx context.Context, req modelcall.CompletionRequest) (*modelcall.Completion, error) {
	stream, err := p.Stream(ctx, req)
	if err != nil {
		return nil, err
	}
	completion, _, err := modelcall.CollectStream(stream)
	return completion, err
}

func (p *Provider) Stream(ctx context.Context, req modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	render, err := prepareRender(req)
	if err != nil {
		return nil, err
	}
	schema, err := outputSchema(req.ResponseFormat)
	if err != nil {
		return nil, err
	}
	contract, err := requestOutputContract(req)
	if err != nil {
		return nil, err
	}
	model := p.ResolveModel(req)
	if p.runtime == nil {
		return nil, errors.New("native generation: local runtime is not configured")
	}
	if _, ok := p.ModelEntry(model); !ok {
		return nil, errors.New("native generation: model is not configured")
	}
	timing := attemptTiming{started: time.Now()}
	admission := requestAdmission{maximum: p.requestedOutput(req), agentTools: req.AgentToolAttempt && req.ToolsCallable()}
	if target := req.RecoveryTarget; target != nil {
		if target.Provider != p.id || target.Model != model || target.Artifact == "" {
			return nil, ErrSelectionChanged
		}
		admission.requiredArtifact = target.Artifact
	}
	priority := requestPriority(req)
	begin := func(work context.Context, measured measuredResult) (*progressCursor, error) {
		return p.runtime.prepare(work, measured, schema, admission.maximum, req.Composition, priority, contract)
	}
	start := func() (context.Context, func(), *progressCursor, error) {
		return p.runtime.acquireGeneration(ctx, model, render, priority, &timing, &admission, begin)
	}
	work, release, cursor, err := start()
	if err != nil {
		return nil, terminalAdmissionError(ctx, req.Debug.CallID, priority, false, err)
	}
	req.RecordBudget(admission.maximum, nil, nil)
	timing.begun = time.Now()
	out := make(chan modelcall.StreamChunk, 8)
	go func() {
		defer close(out)
		for retried := false; ; retried = true {
			settlement := p.generate(work, req, contract, model, cursor, out, &timing)
			p.runtime.finishRequest(work, cursor)
			timing.log(work, req.Debug.CallID, cursor, settlement)
			if settlement.memory == nil {
				release()
				return
			}
			p.runtime.unload(work)
			err := error(settlement.memory)
			if retried || cursor.generated > 0 || priority != inference.Foreground {
				p.runtime.settleReadiness(err)
				release()
			} else {
				minimum := admission.prepared.measurement.InputTokens + admission.maximum
				warning := p.runtime.warningFor(admission.prepared.artifact, minimum)
				err = admission.wait(ctx, p.runtime, release, err, settlement.memory, warning)
				if err == nil {
					var next *progressCursor
					work, release, next, err = start()
					if err == nil {
						cursor = next
						timing.begun = time.Now()
						continue
					}
				}
			}
			err = terminalAdmissionError(ctx, req.Debug.CallID, priority, retried, err)
			chunk := modelcall.StreamChunk{ProviderID: p.id, Model: model, Done: true,
				Err: failure.InterruptedResponse(ctx, p.id, model, err), Usage: modelcall.TokenUsage{
					Present: true, PromptTokens: cursor.processed, CompletionTokens: cursor.generated, CacheReadInputTokens: cursor.reused}}
			sendGenerationChunk(ctx, out, chunk)
			return
		}
	}()
	return out, nil
}

// Once the native foreground wait or its one prefill replay has finished,
// transport retry must not start the same allocation and wait cycle again.
func terminalAdmissionError(ctx context.Context, callID string, priority inference.Priority, replayed bool, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var capacity *liveLoadError
	if priority == inference.Foreground && (errors.Is(err, ErrMemoryPressureTimeout) || replayed && errors.As(err, &capacity)) {
		return &failure.LocalAdmissionExhaustedError{CallID: callID, Cause: err}
	}
	return err
}

// requestPriority places background requests behind those someone waits on.
func requestPriority(req modelcall.CompletionRequest) inference.Priority {
	if req.Urgency == modelcall.UrgencyBackground {
		return inference.Background
	}
	return inference.Foreground
}

func (p *Runtime) prepare(ctx context.Context, measured measuredResult, schema json.RawMessage, maximum int, composition modelcall.RequestComposition, priority inference.Priority, contract outputContract) (*progressCursor, error) {
	child := p.loaded.process
	if measured.InputTokens+maximum > p.ContextWindow() {
		return nil, ErrContextCapacityExceeded
	}
	rendered := measured.renderedResult
	// Utility calls preserve the retained conversation prefix.
	if composition == modelcall.CompositionHostUtility {
		rendered.CheckpointTokens = 0
	}
	var entropy [8]byte
	if _, err := rand.Read(entropy[:]); err != nil {
		return nil, err
	}
	p.loaded.request++
	sampling := p.loaded.sampling
	request := beginRequest{RequestID: p.loaded.request, PromptTokens: rendered.PromptTokens, MaxNewTokens: maximum, Temperature: sampling.Temperature, TopP: sampling.TopP, TopK: sampling.TopK, Seed: binary.LittleEndian.Uint64(entropy[:]), CheckpointTokens: rendered.CheckpointTokens, OutputSchema: schema, OutputContract: contract}
	var begun begunResult
	if err := child.call(ctx, command{Method: "begin", Request: request}, "begun", priority, true, &begun); err != nil {
		return nil, err
	}
	if begun.RequestID != request.RequestID || begun.ReusedPrefixTokens < 0 || begun.ReusedPrefixTokens >= len(rendered.PromptTokens) {
		child.close()
		return nil, errors.New("native generation: invalid prefix acknowledgement")
	}
	return &progressCursor{requestID: request.RequestID, prompt: len(rendered.PromptTokens), processed: begun.ReusedPrefixTokens, reused: begun.ReusedPrefixTokens, maximum: maximum, chunk: p.config.PrefillChunk, schema: len(schema) > 0}, nil
}

func (p *Runtime) finishRequest(ctx context.Context, cursor *progressCursor) {
	if cursor.terminal {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	cursor.cancel = true
	result := progressResult{expected: cursor}
	if err := p.loaded.process.call(ctx, command{Method: "cancel", RequestID: cursor.requestID}, "progress", inference.Foreground, true, &result); err != nil {
		p.loaded.process.close()
	}
}

func (p *Provider) generate(ctx context.Context, req modelcall.CompletionRequest, contract outputContract, model string, cursor *progressCursor, out chan modelcall.StreamChunk, timing *attemptTiming) attemptSettlement {
	decoder := newOutputDecoder(req)
	decoder.provider, decoder.model = p.id, model
	decoder.allowThought = contract.AllowThought
	sawOutput := false
	send := func(chunk modelcall.StreamChunk) bool {
		chunk.ProviderID, chunk.Model = p.id, model
		return sendGenerationChunk(ctx, out, chunk)
	}
	priority := requestPriority(req)
	var settlement attemptSettlement
	for {
		result := progressResult{expected: cursor}
		err := p.runtime.loaded.process.call(ctx, command{Method: "advance", RequestID: cursor.requestID}, "progress", priority, true, &result)
		if cursor.generated == 1 && timing.firstSample.IsZero() {
			timing.firstSample = time.Now()
		}
		if cursor.terminal {
			settlement.stopReason = *result.Progress.StopReason
		}
		usage := modelcall.TokenUsage{Present: true, PromptTokens: cursor.processed, CompletionTokens: cursor.generated, CacheReadInputTokens: cursor.reused}
		if err != nil {
			if errors.As(err, &settlement.memory) {
				settlement.outcome = "memory_pressure"
				return settlement
			}
			send(modelcall.StreamChunk{Err: failure.InterruptedResponse(ctx, p.id, model, err), Done: true, Usage: usage})
			settlement.outcome = "interrupted"
			if ctx.Err() != nil {
				settlement.outcome = "canceled"
			}
			return settlement
		}
		if token := result.Progress.Token; token != nil && *token == 100 {
			timing.thoughtOpeners++
		}
		text, err := decoder.step(result.Progress.Token, result.Text)
		if err != nil {
			reason := settlement.stopReason
			if reason == "" {
				reason = "invalid_output"
			}
			send(modelcall.StreamChunk{Err: err, Done: true, FinishReason: reason, Usage: usage})
			settlement.outcome = "invalid_output"
			return settlement
		}
		sawOutput = sawOutput || text != ""
		chunk := modelcall.StreamChunk{Content: text, Reasoning: decoder.reasoning, Usage: usage, Done: cursor.terminal}
		decoder.reasoning = ""
		if !cursor.terminal && (decoder.inCall || len(decoder.calls) > 0) {
			chunk.ComposingTokens = cursor.generated
		}
		if cursor.terminal {
			chunk.FinishReason = settlement.stopReason
			capped := settlement.stopReason == "max_tokens"
			incomplete := decoder.channel || decoder.inCall
			var truncation *failure.ProviderOutputTruncatedError
			if capped {
				truncation = &failure.ProviderOutputTruncatedError{ProviderID: p.id, Model: model, FinishReason: settlement.stopReason, MaxTokens: cursor.maximum, PromptTokens: usage.PromptTokens, CompletionTokens: usage.CompletionTokens}
				settlement.truncatedToolState = decoder.describeTruncatedTool(truncation)
				if req.AgentToolAttempt && req.ToolsCallable() && cursor.artifact == stock12BManifest {
					truncation.ModelTier = "stock_gemma4_12b"
					truncation.Artifact = cursor.artifact
				}
			}
			chunk.ToolCalls, chunk.Err = decoder.finish(capped)
			if chunk.Err == nil && capped && (incomplete || len(chunk.ToolCalls) == 0) {
				chunk.ToolCalls = nil
				chunk.Err = truncation
			}
			if chunk.Err == nil && !capped && !sawOutput && len(chunk.ToolCalls) == 0 {
				chunk.Err = &failure.ProviderEmptyCompletionError{ProviderID: p.id, Model: model, Reason: "native_eos_without_output", Retryable: false}
			}
		}
		if !send(chunk) {
			settlement.outcome = "canceled"
			return settlement
		}
		timing.visibleBytes += len(chunk.Content)
		if chunk.Content != "" && timing.firstVisible.IsZero() {
			timing.firstVisible = time.Now()
		}
		timing.toolCalls += len(chunk.ToolCalls)
		if chunk.Done {
			settlement.outcome = terminalOutputOutcome(chunk.Err)
			return settlement
		}
	}
}

func sendGenerationChunk(ctx context.Context, out chan modelcall.StreamChunk, chunk modelcall.StreamChunk) bool {
	select {
	case out <- chunk:
		return true
	case <-ctx.Done():
		for {
			select {
			case <-out:
			default:
				out <- modelcall.StreamChunk{ProviderID: chunk.ProviderID, Model: chunk.Model, Err: ctx.Err(), Done: true, Usage: chunk.Usage}
				return false
			}
		}
	}
}
