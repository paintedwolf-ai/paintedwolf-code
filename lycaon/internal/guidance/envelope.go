package guidance

import (
	"context"
	"maps"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/toolreach"
)

// NextStepsResolver resolves a hint code's checked next steps against the
// occurrence's frozen request. The host wires it where a RuleSet is available;
// a nil resolver or empty resolution leaves the fact unbound ([OAR-FACT-25]).
type NextStepsResolver func(ctx context.Context, code string, data map[string]any) string

// nextStepsFact is the host fact that carries an occurrence's reachable steps.
// Only copy may bind it; no condition reads it.
const nextStepsFact = "paintedwolf.next_steps"

// EnvelopeHintMessage renders the agent-facing hint line for a tool JSON envelope's
// hint_code, falling back to the code when the registry has no row.
func EnvelopeHintMessage(ctx context.Context, cfg *HintConfig, resolve NextStepsResolver, code string, data map[string]any) string {
	code = strings.TrimSpace(code)
	if code == "" {
		return ""
	}
	if cfg == nil {
		return code
	}
	entry, ok := cfg.HintCodes[code]
	if !ok {
		return code
	}
	return renderHintMessage(ctx, code, entry, data, resolve)
}

// ReasonCause renders the stock policy pack's cause sentence for code and data,
// returning "" when the code has no reason table or no matching reason.
func ReasonCause(code string, data map[string]any) string {
	cfg, err := LoadHintConfigStock()
	if err != nil || cfg == nil {
		return ""
	}
	entry, ok := cfg.HintCodes[strings.TrimSpace(code)]
	if !ok || entry.Reasons == nil {
		return ""
	}
	cause, _ := oarcopy.BindWords(entry.Reasons, oarcopy.FactsFromData(data))[oarcopy.ReasonCauseFact].(string)
	return strings.TrimSpace(cause)
}

func renderHintMessage(ctx context.Context, code string, entry HintEntry, data map[string]any, resolve NextStepsResolver) string {
	view := NormalizeRejectCodeView(code, entry)
	data = withPackWords(entry, view, withHintNextSteps(ctx, code, view, data, resolve))
	var parts []string
	seen := map[string]bool{}
	for _, field := range []string{view.What, view.Cause, view.Why, view.Fix, view.Instead} {
		text := strings.TrimSpace(renderFieldTemplate(field, data))
		if text != "" && !seen[text] {
			parts = append(parts, text)
			seen[text] = true
		}
	}
	if len(parts) == 0 {
		return code
	}
	return strings.Join(parts, "\n")
}

// withHintNextSteps resolves the checked next-steps fact for copy that binds
// it, without mutating the caller's data.
func withHintNextSteps(ctx context.Context, code string, view RejectCodeView, data map[string]any, resolve NextStepsResolver) map[string]any {
	return withNextSteps(ctx, code, view, withHintReachFacts(ctx, data), resolve)
}

// withNextSteps binds the steps that the request on ctx can reach.
func withNextSteps(ctx context.Context, code string, view RejectCodeView, data map[string]any, resolve NextStepsResolver) map[string]any {
	if resolve == nil || !viewBindsFact(view, nextStepsFact) {
		return data
	}
	next := resolve(ctx, code, data)
	out := maps.Clone(data)
	if out == nil {
		out = map[string]any{}
	}
	out[nextStepsFact] = next
	return out
}

// withPackWords binds the pack's words for this occurrence: those the entry
// gives its reason and the shared passages its copy shows.
func withPackWords(entry HintEntry, view RejectCodeView, data map[string]any) map[string]any {
	passages, _ := oarcopy.LoadPassages()
	bound := slices.DeleteFunc(slices.Collect(maps.Keys(passages)), func(fact string) bool { return !viewBindsFact(view, fact) })
	if entry.Reasons != nil {
		bound = append(bound, oarcopy.ReasonCauseFact, oarcopy.ReasonFixFact)
	}
	if len(bound) == 0 {
		return data
	}
	words := oarcopy.BindWords(entry.Reasons, oarcopy.FactsFromData(data))
	out := maps.Clone(data)
	if out == nil {
		out = map[string]any{}
	}
	for _, fact := range bound {
		out[fact] = words[fact]
	}
	return out
}

// withHintReachFacts binds current-turn tool and program reach onto banner copy data.
func withHintReachFacts(ctx context.Context, data map[string]any) map[string]any {
	reach := toolreach.FromContext(ctx)
	if !reach.Known() {
		return data
	}
	out := maps.Clone(data)
	if out == nil {
		out = map[string]any{}
	}
	for _, name := range reach.OfferedNames() {
		out["can_"+name] = true
	}
	cmdCallable := reach.Status(toolreach.ProgramTool) == toolreach.Callable
	out["can_command"] = cmdCallable
	out["command_sed_reachable"] = cmdCallable && reach.ProgramInvocation(ctx, "sed", "-n", "1,10p", "FILE")
	return out
}

// viewBindsFact reports whether the rendered hint copy displays the fact.
func viewBindsFact(view RejectCodeView, fact string) bool {
	for _, text := range []string{view.What, view.Cause, view.Why, view.Fix, view.Instead} {
		if copyBindsFact(text, fact) {
			return true
		}
	}
	return false
}

func copyBindsFact(text string, fact string) bool {
	bindings, err := oarcore.ParseCopy(text)
	if err != nil {
		return false
	}
	for _, binding := range bindings {
		if binding.Name == fact {
			return true
		}
	}
	return false
}
