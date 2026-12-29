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

// StreamEvent describes one incremental update from a streaming lite-model call.
// When Reset is true, a retry discarded the prior attempt's partial output and
// the caller must clear any text accumulated from earlier deltas.
type StreamEvent struct {
	Delta string
	Reset bool
}

// StreamingSummarizer delivers completion fragments incrementally.
type StreamingSummarizer interface {
	compaction.Summarizer
	// SummarizeStream delivers stream events and returns the full content.
	SummarizeStream(ctx context.Context, systemPrompt, userPrompt string, maxTokens int, onEvent func(StreamEvent)) (string, error)
}

// SummarizeStream streams a lite-model completion with blocking fallback.
func (r *RegistrySummarizer) SummarizeStream(ctx context.Context, systemPrompt, userPrompt string, maxTokens int, onEvent func(StreamEvent)) (string, error) {
	return r.summarizeStream(ctx, systemPrompt, userPrompt, maxTokens, onEvent, true)
}

// SummarizeStreamOnce performs one streaming lite-model attempt.
func (r *RegistrySummarizer) SummarizeStreamOnce(ctx context.Context, systemPrompt, userPrompt string, maxTokens int, onEvent func(StreamEvent)) (string, error) {
	return r.summarizeStream(ctx, systemPrompt, userPrompt, maxTokens, onEvent, false)
}

func (r *RegistrySummarizer) summarizeStream(ctx context.Context, systemPrompt, userPrompt string, maxTokens int, onEvent func(StreamEvent), allowFallback bool) (string, error) {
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
	out := r.streamLite(ctx, p, model, systemPrompt, userPrompt, maxTokens, onEvent)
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

func (r *RegistrySummarizer) streamLite(ctx context.Context, p modelcall.Provider, model, systemPrompt, userPrompt string, maxTokens int, onEvent func(StreamEvent)) streamLiteResult {
	observe := r.observingLiteSlot(ctx, p)
	rules := r.catalogRules()
	today, todayErr := guidance.RenderTodayLine(ctx, time.Now(), rules.ResolveModelCutoffFor(p.Profile().ModelIDNamespace, model))
	if todayErr != nil {
		return streamLiteResult{setupErr: todayErr}
	}
	req := modelcall.CompletionRequest{
		Model: model,
		Messages: transcript.Project([]api.Message{
			{Role: api.MessageRoleSystem, Content: today + "\n\n" + systemPrompt, Origin: api.MessageOriginHost, Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted},
			{Role: api.MessageRoleUser, Content: userPrompt, Origin: api.MessageOriginHost, Authority: api.ContentAuthoritySystem, TrustTier: api.ContentTrustTierTrusted},
		}),
		Debug:        modelcall.RequestDebug{Purpose: r.Purpose},
		CatalogRules: rules,
		Think:        modelcall.ThinkOff,
		MaxTokens:    r.answerTokensWith(ctx, rules, p, model, maxTokens),
	}
	req = r.utilityRequest(ctx, req)
	if budgetErr := r.checkUtilityRequestBudget(ctx, p, model, req); budgetErr != nil {
		return streamLiteResult{setupErr: budgetErr}
	}
	adm := r.newUtilityAdmission(p, r.utilityClass())
	attempt, err := r.beginUtilityCall(ctx, p, model)
	defer attempt.close()
	if err != nil {
		return streamLiteResult{streamErr: err}
	}
	callID, occupy := r.beginLaneCall(ctx, attempt.callID, attempt.provider, model)
	chunks, err := streamWithAdmission(attempt.ctx, p, req, adm) //nolint:contextcheck // attempt.ctx carries this provider's budget
	if err != nil {
		attempt.void()
		if pErr := adm.PreemptErr(); pErr != nil {
			pErr = preserveCallerContextError(err, pErr)
			r.endLaneCall(ctx, occupy, callID, attempt.provider, model, &pErr)
			return streamLiteResult{preemptErr: pErr}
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
	collected := &modelcall.Completion{}
	var content []byte
	var streamErr error
	for chunk := range chunks {
		if chunk.ResetAttempt() {
			content = nil
			collected.Usage = modelcall.TokenUsage{}
			if onEvent != nil {
				onEvent(StreamEvent{Reset: true})
			}
		}
		if chunk.Usage.Reported() {
			collected.Usage = chunk.Usage
		}
		if chunk.Err != nil {
			streamErr = chunk.Err
			break
		}
		if chunk.Content != "" {
			content = append(content, chunk.Content...)
			if onEvent != nil {
				onEvent(StreamEvent{Delta: chunk.Content})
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
