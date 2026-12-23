package anthropic

import (
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/turnclass"
)

func (p *Provider) resolveRequestControls(req modelcall.CompletionRequest, model string) (out Request) {
	return p.resolveRequestControlsWith(providerprofile.ActiveCatalogRules(), req, model)
}

func (p *Provider) resolveRequestControlsWith(rules *providerprofile.CatalogRules, req modelcall.CompletionRequest, model string) (out Request) {
	defer func() {
		if req.AttemptBudget == nil {
			return
		}
		reducedReq := req
		reducedReq.AttemptBudget = nil
		reducedReq.ReasoningRecovery = true
		reduced := p.resolveRequestControlsWith(rules, reducedReq, model)
		req.RecordBudget(out.MaxTokens, []any{out.Thinking, out.OutputConfig}, []any{reduced.Thinking, reduced.OutputConfig})
	}()

	entry, _ := p.ModelEntry(model)

	mt := modelcall.ResolveModelThinkingWith(rules, p.profile, entry, model)
	strict := req.ReduceReasoning()
	level := modelcall.ResolveThinkLevel(req, entry.ReasoningEffort, strict)
	maxTokens := modelcall.CompletionTokenLimit(req, entry.MaxTokens, providerprofile.DefaultAnthropicMaxTokens, level, mt.Style != modelinfo.ThinkStyleNone)

	out = Request{
		Model:       model,
		MaxTokens:   maxTokens,
		Temperature: entry.Temperature,
	}

	if req.ThinkingOverride != nil {
		if req.ThinkingOverrideStyle != "" {
			mt.Style = req.ThinkingOverrideStyle
		}
		applyFixedAnthropicThinking(&out, mt, *req.ThinkingOverride)
		out.MaxTokens = modelcall.CapOutputTokens(out.MaxTokens, req.MaxTokens, entry.MaxTokens)
		return out
	}
	switch mt.Style {
	case modelinfo.ThinkStyleBudgetTokens:
		if budget, on := level.AnthropicBudget(); on {
			budget, on = modelcall.BoundedThinkingBudget(budget, modelcall.CompletionRequest{MaxTokens: maxTokens})
			if on {
				// Thinking needs output headroom and no custom temperature.
				out.Thinking = &anthropicThinking{Type: "enabled", BudgetTokens: budget}
				out.Temperature = nil
			}
		}
	case modelinfo.ThinkStyleAdaptive:
		if entry.ReasoningEffort == "" && req.Composition == modelcall.CompositionConversation && req.ToolsCallable() && modelcall.ClassifyTurn(req) == turnclass.Orchestration {
			level = modelcall.ResolveThinkLevel(req, p.adaptiveOrchestrationEffort, strict)
		}
		if level == modelcall.ThinkOff && mt.AlwaysOn && strict {
			level = modelcall.ThinkLow
		}
		if level == modelcall.ThinkOff && mt.DefaultOn && !mt.AlwaysOn {
			out.Thinking = &anthropicThinking{Type: "disabled"}
		} else if effort, on := mt.EffortString(level); on && level != modelcall.ThinkOff {
			out.Thinking = &anthropicThinking{Type: "adaptive", Display: "summarized"}
			out.OutputConfig = &anthropicOutputConfig{Effort: effort}
			out.Temperature = nil
		}
	case modelinfo.ThinkStyleNone, modelinfo.ThinkStyleEffortLevels, modelinfo.ThinkStyleThinkingType,
		modelinfo.ThinkStyleBooleanThink, modelinfo.ThinkStyleReasoningObject, modelinfo.ThinkStyleReasoningToggle:
	}
	return out
}

func applyFixedAnthropicThinking(out *Request, mt modelcall.ModelThinking, override modelcall.ThinkingOverride) {
	if override.Enabled != nil && !*override.Enabled {
		out.Thinking = &anthropicThinking{Type: "disabled"}
		out.OutputConfig = nil
		return
	}
	out.Temperature = nil
	if mt.Style == modelinfo.ThinkStyleAdaptive {
		out.Thinking = &anthropicThinking{Type: "adaptive", Display: "summarized"}
		if override.Effort != "" {
			out.OutputConfig = &anthropicOutputConfig{Effort: override.Effort}
		}
		return
	}
	if override.BudgetTokens != nil {
		budget := *override.BudgetTokens
		if out.MaxTokens <= budget {
			out.MaxTokens = budget + providerprofile.DefaultAnthropicMaxTokens
		}
		out.Thinking = &anthropicThinking{Type: "enabled", BudgetTokens: budget}
	}
}
