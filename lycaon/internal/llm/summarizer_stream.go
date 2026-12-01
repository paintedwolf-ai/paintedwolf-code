package llm

import (
	"context"
	"errors"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/compaction"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/transcript"
	"github.com/lycaon/lycaon/pkg/api"
)

// StreamingSummarizer delivers completion fragments incrementally.
type StreamingSummarizer interface {
	compaction.Summarizer
	// SummarizeStream delivers fragments and returns the full content.
	SummarizeStream(ctx context.Context, systemPrompt, userPrompt string, maxTokens int, onDelta func(delta string)) (string, error)
}

// SummarizeStream streams a lite-model completion with blocking fallback.
func (r *RegistrySummarizer) SummarizeStream(ctx context.Context, systemPrompt, userPrompt string, maxTokens int, onDelta func(delta string)) (string, error) {
	return r.summarizeStream(ctx, systemPrompt, userPrompt, maxTokens, onDelta, true)
}

// SummarizeStreamOnce performs one streaming lite-model attempt.
func (r *RegistrySummarizer) SummarizeStreamOnce(ctx context.Context, systemPrompt, userPrompt string, maxTokens int, onDelta func(delta string)) (string, error) {
	return r.summarizeStream(ctx, systemPrompt, userPrompt, maxTokens, onDelta, false)
}

func (r *RegistrySummarizer) summarizeStream(ctx context.Context, systemPrompt, userPrompt string, maxTokens int, onDelta func(delta string), allowFallback bool) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	p, model, err := r.liteProvider(ctx)
	if err != nil || p == nil {
		if allowFallback && ctx.Err() == nil && !SecretScreenBlocked(err) {
			return r.Summarize(ctx, systemPrompt, userPrompt, maxTokens)
		}
		if err != nil {
			return "", preserveCallerContextError(err, ctx.Err())
		}
		return "", newUnconfiguredUtilityError("no configured provider")
	}
	if r.Plane != nil && !r.Plane.allowLite() {
		if allowFallback && ctx.Err() == nil {
			return r.Summarize(ctx, systemPrompt, userPrompt, maxTokens)
		}
		return "", ErrLiteUnavailable
	}
	out := r.streamLite(ctx, p, model, systemPrompt, userPrompt, maxTokens, onDelta)
	if out.preemptErr != nil {
		return out.content, preserveCallerContextError(out.preemptErr, ctx.Err())
	}
	if out.setupErr != nil {
		if ctx.Err() != nil || SecretScreenBlocked(out.setupErr) || !allowFallback {
			return out.content, preserveCallerContextError(out.setupErr, ctx.Err())
		}
		return r.Summarize(ctx, systemPrompt, userPrompt, maxTokens)
	}
	if ctx.Err() != nil {
		return out.content, preserveCallerContextError(out.streamErr, ctx.Err())
	}
	if out.streamErr != nil {
		return out.content, out.streamErr
	}
	return out.content, nil
}

type streamLiteResult struct {
	content    string
	setupErr   error
	streamErr  error
	preemptErr error
}

func (r *RegistrySummarizer) streamLite(ctx context.Context, p modelcall.Provider, model, systemPrompt, userPrompt string, maxTokens int, onDelta func(delta string)) streamLiteResult {
	observe := r.observingLiteSlot(ctx, p)
	today, todayErr := guidance.RenderTodayLine(ctx, time.Now(), ResolveModelCutoff(model))
	if todayErr != nil {
		return streamLiteResult{setupErr: todayErr}
	}
	req := modelcall.CompletionRequest{
		Model: model,
		Messages: transcript.Project([]api.Message{
			{Role: api.MessageRoleSystem, Content: today + "\n\n" + systemPrompt, Origin: api.MessageOriginHost, Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted},
			{Role: api.MessageRoleUser, Content: userPrompt, Origin: api.MessageOriginHost, Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted},
		}),
		Debug:     modelcall.RequestDebug{Purpose: r.Purpose},
		Think:     modelcall.ThinkOff,
		MaxTokens: r.answerTokens(ctx, p, model, maxTokens),
	}
	req = r.utilityRequest(ctx, req)
	adm := r.newUtilityAdmission(p, r.utilityClass())
	ctx = modelcall.WithoutResidentPreparation(ctx)
	callCtx := ctx
	var undecoratedRelease func()
	if !isRegistryDecorated(p) {
		var laneErr error
		callCtx, undecoratedRelease, laneErr = r.planeAcquire(ctx, p, r.utilityClass())
		if laneErr != nil {
			return streamLiteResult{setupErr: laneErr}
		}
		adm.markDispatched()
	}
	attempt := r.beginUtilityCall(callCtx, p, model)
	attempt.ctx = withCallAdmission(attempt.ctx, adm)
	defer attempt.close()
	callID, occupy := r.beginLaneCall(ctx, attempt.callID, attempt.provider, model)
	chunks, err := p.Stream(attempt.ctx, req) //nolint:contextcheck // attempt.ctx is ctx plus admission and this provider's budget
	if err != nil {
		if undecoratedRelease != nil {
			undecoratedRelease()
		}
		attempt.void()
		if pErr := adm.PreemptErr(); pErr != nil {
			pErr = preserveCallerContextError(err, pErr)
			r.endLaneCall(ctx, occupy, callID, attempt.provider, model, &pErr)
			return streamLiteResult{preemptErr: pErr}
		}
		if callCtx.Err() != nil && ctx.Err() == nil {
			callErr := preserveCallerContextError(err, callCtx.Err())
			r.endLaneCall(ctx, occupy, callID, attempt.provider, model, &callErr)
			return streamLiteResult{preemptErr: callErr}
		}
		if adm.Dispatched() {
			if errors.Is(attempt.ctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
				err = &utilityBudgetExceededError{cause: err}
			}
			r.noteCallOutcome(observe, providerIDOf(p), model, err)
		}
		r.endLaneCall(ctx, occupy, callID, attempt.provider, model, &err)
		return streamLiteResult{setupErr: err}
	}
	if undecoratedRelease != nil {
		chunks = releaseAfterStream(ctx, chunks, undecoratedRelease)
	}
	collected := &modelcall.Completion{}
	var content []byte
	var streamErr error
	for chunk := range chunks {
		if chunk.ResetAttempt() {
			content = nil
		}
		if chunk.Usage.PromptTokens > 0 || chunk.Usage.CompletionTokens > 0 {
			collected.Usage = chunk.Usage
		}
		if chunk.Err != nil {
			streamErr = chunk.Err
			break
		}
		if chunk.Content != "" {
			content = append(content, chunk.Content...)
			if onDelta != nil {
				onDelta(chunk.Content)
			}
		}
		if chunk.Done {
			break
		}
	}
	collected.Content = string(content)
	if pErr := adm.PreemptErr(); pErr != nil {
		pErr = preserveCallerContextError(streamErr, pErr)
		attempt.finish(req, collected)
		r.endLaneCall(ctx, occupy, callID, attempt.provider, model, &pErr)
		return streamLiteResult{content: collected.Content, preemptErr: pErr}
	}
	if callCtx.Err() != nil && ctx.Err() == nil {
		callErr := preserveCallerContextError(streamErr, callCtx.Err())
		attempt.finish(req, collected)
		r.endLaneCall(ctx, occupy, callID, attempt.provider, model, &callErr)
		return streamLiteResult{content: collected.Content, preemptErr: callErr}
	}
	attempt.finish(req, collected)
	if streamErr == nil {
		streamErr = attempt.ctx.Err()
	}
	if streamErr != nil && errors.Is(attempt.ctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		streamErr = &utilityBudgetExceededError{cause: streamErr}
	}
	r.noteCallOutcome(observe, providerIDOf(p), model, streamErr)
	r.endLaneCall(ctx, occupy, callID, attempt.provider, model, &streamErr)
	return streamLiteResult{content: collected.Content, streamErr: streamErr}
}

var _ StreamingSummarizer = (*RegistrySummarizer)(nil)
