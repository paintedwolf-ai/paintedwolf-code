package oar

import (
	"maps"

	"github.com/lycaon/lycaon/internal/oarcopy"
)

// occurrenceFacts lends one map to synchronous readers of the current rule.
// Only Published can add arbitrary keys. Remember what it displaced so that
// a detector's temporary publications disappear again on the next read.
type occurrenceFacts struct {
	providerCalls uint64
	values        map[string]any
	observed      map[string]any
	recovery      map[string]any
	displaced     []displacedFact
}

type displacedFact struct {
	name    string
	value   any
	present bool
}

func (h *evalHolder) ruleFacts(gc *GuardContext) map[string]any {
	if h.currentRule == nil {
		return activation(gc)
	}
	gc.lazy.mu.Lock()
	calls := gc.lazy.providerCalls
	gc.lazy.mu.Unlock()
	f := &h.facts
	if f.values == nil || f.providerCalls != calls {
		f.providerCalls = calls
		f.values, f.observed = projectOccurrence(gc)
		f.recovery = make(map[string]any)
		publishRecovery(f.recovery, gc)
		maps.Copy(f.values, f.recovery)
	} else {
		f.refresh(gc)
	}
	f.displaced = f.displaced[:0]
	for name, value := range gc.Published {
		if _, protected := f.recovery[name]; protected {
			continue
		}
		prior, present := f.values[name]
		f.displaced = append(f.displaced, displacedFact{name, prior, present})
		f.values[name] = value
	}
	// These derivations depend on the effective publications of this rule.
	if _, alreadyDisplaced := gc.Published["paintedwolf.source_nav_policy"]; !alreadyDisplaced {
		prior, present := f.values["paintedwolf.source_nav_policy"]
		f.displaced = append(f.displaced, displacedFact{"paintedwolf.source_nav_policy", prior, present})
	}
	oarcopy.PublishArgumentSchemaMatch(f.values, gc.Invocation.Tool)
	publishRuleIdentity(f.values, gc)
	return f.values
}

func (f *occurrenceFacts) refresh(gc *GuardContext) {
	for _, prior := range f.displaced {
		if prior.present {
			f.values[prior.name] = prior.value
		} else {
			delete(f.values, prior.name)
		}
	}
	for bare, value := range ruleActivation(gc) {
		name := publishedName(bare, bareFactTiers[bare])
		if _, observed := f.observed[name]; !observed {
			f.values[name] = value
		}
	}
}

func publishRuleIdentity(out map[string]any, gc *GuardContext) {
	// Enforce the coupled nonblank-summary invariant on the final effective
	// source-navigation pair after ObservationData and Published overlays.
	effPolicy, _ := out["paintedwolf.source_nav_policy"].(string)
	effSummary, _ := out["paintedwolf.source_nav_summary"].(string)
	out["paintedwolf.source_nav_policy"] = projectedSourceNavPolicy(effPolicy, effSummary)
	// The operation is the reached native operation beneath command, otherwise
	// the actual tool. Selectors name it without impersonating a tool call.
	operation, _ := out["paintedwolf.native_operation"].(string)
	if operation == "" {
		operation = gc.Invocation.Tool
	}
	out["paintedwolf.operation"] = operation
	// The canonical command spelling follows the observed native operation,
	// never diagnostic data; tool legs have no single command form.
	nativeOperation, _ := out["paintedwolf.native_operation"].(string)
	if form := oarcopy.CommandFormOf(nativeOperation); form != "" {
		out["paintedwolf.command_form"] = form
	} else {
		delete(out, "paintedwolf.command_form")
	}
	// Occurrence data never replaces the counts the engine maintains.
	out["fire_count"], out["breaker_count"], out["paintedwolf.anchor"] = gc.Counters.FireCount, gc.Counters.BreakerCount, gc.Anchor
	out["same_code_reject_run"], out["same_call_run"] = gc.Counters.SameCodeRejectRun, gc.Counters.SameCallRun
	out["paintedwolf.credential_decisions"] = gc.Counters.CredentialDecisions
}

// ruleActivation includes the bare fields changed by counters, detectors and lazy MCP bindings.
func ruleActivation(gc *GuardContext) map[string]any {
	out := counterActivation(gc)
	out["repeated_rejection_code"] = gc.Counters.RepeatedRejectCode
	out["prompt_injection_score"] = gc.Content.PromptInjectionScore
	out["jailbreak_score"] = gc.Content.JailbreakScore
	out["pii_entities"] = mapList(gc.Content.PIIEntities)
	out["secret_matches"] = mapList(gc.Content.SecretMatches)
	out["mcp_result"] = mapOrEmpty(gc.MCP.MCPFields)
	out["mcp_schema_matched"] = gc.MCP.MCPSchemaMatched
	return out
}
