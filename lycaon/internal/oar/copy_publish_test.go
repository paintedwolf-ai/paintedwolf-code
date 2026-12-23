package oar

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/hostsyntax"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestDecisionFromRuleAndRenderTrackEmittedCopyValues(t *testing.T) {
	setupAuthorCheckRenderer(t)
	toolCall := hostsyntax.NewToolCall("recall", map[string]any{"query": "handle:1"}, false)
	shellCmd := hostsyntax.ShellCommand("git", "status")
	otherShell := hostsyntax.ShellCommand("git", "diff")

	rule := &Rule{
		ID:       "TEST_EMITTED_COPY",
		Category: "test",
		Effect:   oarcore.EffectBlock,
		Copy: Copy{
			What:    "Blocked; run {{paintedwolf.command_loader_call}}.",
			Fix:     "Or try {{paintedwolf.admitted_mutation_forms}}.",
			Instead: "{{paintedwolf.unused}}",
		},
	}

	gc := NewGuardContext()
	PublishRecoveryCall(gc.RecoveryFacts(), KeyCommandLoaderCall, toolCall)
	PublishRecoveryCalls(gc.RecoveryFacts(), KeyAdmittedMutationForms, []hostsyntax.Shell{shellCmd, otherShell})
	data := map[string]any{}

	// When observation is off, EmittedCopyValues stays empty.
	off, err := decisionFromRule(t.Context(), rule, gc, data)
	if err != nil {
		t.Fatalf("decisionFromRule(off): %v", err)
	}
	if len(off.EmittedCopyValues) != 0 {
		t.Fatalf("EmittedCopyValues without active observer = %#v, want empty", off.EmittedCopyValues)
	}

	// When observation is active, EmittedCopyValues attaches per-field hostsyntax.Encoded
	// spans for emitted bindings and Render forwards them through guidance.RenderPolicyCopy.
	var seen []hostsyntax.Encoded
	rec := &pongoplain.BranchRecorder{
		ObserveOutput: func(_ string, out string, obs pongoplain.OutputObservation) {
			if !obs.Observed {
				t.Errorf("ObserveOutput reported Observed=false: %s", obs.ObserveErr)
			}
			for _, ev := range obs.Emitted {
				if out[ev.Start:ev.End] != ev.Value.String() {
					t.Errorf("emitted span [%d:%d]=%q != %q", ev.Start, ev.End, out[ev.Start:ev.End], ev.Value.String())
				}
				seen = append(seen, ev.Value)
			}
		},
	}
	pongoplain.ActiveBranchRecorder.Store(rec)
	defer pongoplain.ActiveBranchRecorder.Store(nil)

	on, err := decisionFromRule(t.Context(), rule, gc, data)
	if err != nil {
		t.Fatalf("decisionFromRule(on): %v", err)
	}
	if got := on.EmittedCopyValues["what"]; len(got) != 1 || got[0].Value != hostsyntax.Encoded(toolCall) {
		t.Fatalf("what EmittedCopyValues = %#v, want [%v]", got, toolCall)
	}
	if got := on.EmittedCopyValues["fix"]; len(got) != 2 || got[0].Value != hostsyntax.Encoded(shellCmd) || got[1].Value != hostsyntax.Encoded(otherShell) {
		t.Fatalf("fix EmittedCopyValues = %#v, want [%v %v]", got, shellCmd, otherShell)
	}
	if _, ok := on.EmittedCopyValues["instead"]; ok {
		t.Fatalf("unbound instead field should not record EmittedCopyValues: %#v", on.EmittedCopyValues["instead"])
	}

	var renderer Renderer
	rendered, err := renderer.Render(t.Context(), StagePreInvoke, &on)
	if err != nil {
		t.Fatalf("Render: %v", err)
	}
	if len(rendered) != 1 || rendered[0].Text == "" {
		t.Fatalf("Render returned %#v, want 1 non-empty decision", rendered)
	}
	for _, want := range []hostsyntax.Encoded{toolCall, shellCmd, otherShell} {
		if !slices.Contains(seen, want) {
			t.Errorf("Render ObserveOutput missing %v (got %#v)", want, seen)
		}
	}
}

// A recovery fact that holds a call takes only a value of its own grammar.
func TestRecoveryCallFactsRefuseTextNoEncoderBuilt(t *testing.T) {
	refused := func(name string, publish func(RecoveryFactPublisher)) {
		t.Helper()
		gc := NewGuardContext()
		defer func() {
			if recover() == nil {
				t.Errorf("%s was published", name)
			}
			if len(gc.snapshotLazyObservations()) != 0 {
				t.Errorf("%s left an observation", name)
			}
		}()
		publish(gc.RecoveryFacts())
	}
	refused("plain call text", func(p RecoveryFactPublisher) { PublishRecoveryFact(p, KeyCommandLoaderCall, "request_tools()") })
	refused("plain command list", func(p RecoveryFactPublisher) {
		PublishRecoveryFact(p, KeyAdmittedMutationForms, []string{"tee FILE"})
	})
	refused("shell command as a tool call", func(p RecoveryFactPublisher) {
		PublishRecoveryCall(p, KeyCommandLoaderCall, hostsyntax.ShellCommand("ls"))
	})
	refused("call in a fact that holds none", func(p RecoveryFactPublisher) {
		PublishRecoveryCalls(p, KeyAdmittedCommandForms, []hostsyntax.Shell{hostsyntax.ShellCommand("ls")})
	})
}

func TestResolveRuleEmittedValuesHandlesNextStepsAndDocumentCopy(t *testing.T) {
	ensureCatalog(t)
	loader, err := NewLoader(schemaDir(t))
	if err != nil {
		t.Fatalf("NewLoader: %v", err)
	}
	rs, err := loader.LoadDir(hintsDir(t))
	if err != nil {
		t.Fatalf("LoadDir: %v", err)
	}
	var docRule *Rule
	for _, r := range rs.ordered {
		if r.document != nil {
			docRule = r
			break
		}
	}
	if docRule == nil {
		t.Fatal("no document-backed rule loaded")
	}
	if out, _ := renderRuleCopy(docRule, map[string]any{}, true); len(out) == 0 {
		t.Fatalf("document-backed renderRuleCopy returned empty map for %s", docRule.ID)
	}

	stepCall := hostsyntax.NewToolCall("read", map[string]any{"path": "a.go"}, false)
	renderedStep := "Run " + stepCall.String()
	resolved := resolveRuleEmittedValues(
		map[string]string{"what": renderedStep},
		map[string][]oarcore.EmittedBinding{"what": {{Name: NextStepsFact, Start: 4, End: 4 + len(stepCall.String())}}},
		map[string]any{NextStepsFact: stepCall.String()},
		nil,
		map[string]any{api.ToolFeedbackNextCalls: []toolreach.Call{{Tool: "read"}}},
		[]pongoplain.EmittedValue{{Start: 0, End: len(stepCall.String()), Value: stepCall}},
	)
	if got := resolved["what"]; len(got) != 1 || got[0].Value.String() != stepCall.String() || got[0].Start != 4 || got[0].End != 4+len(stepCall.String()) {
		t.Fatalf("resolved next_steps = %#v, want [%s] at [4:%d]", got, stepCall.String(), 4+len(stepCall.String()))
	}

	// Item 44: raw Published and typed-fact overwrites cannot confer executable
	// provenance even when ObservationData or reject data carries a matching sealed call.
	sealed := hostsyntax.NewToolCall("recall", map[string]any{"query": "handle:1"}, false)
	gcPublished := NewGuardContext()
	gcPublished.ObservationData = map[string]any{"tool_call": sealed}
	gcPublished.Published = map[string]any{"paintedwolf.tool_call": sealed.String()}
	pubResolved := resolveRuleEmittedValues(
		map[string]string{"what": sealed.String()},
		map[string][]oarcore.EmittedBinding{"what": {{Name: "paintedwolf.tool_call", Start: 0, End: len(sealed.String())}}},
		map[string]any{"paintedwolf.tool_call": sealed.String()},
		gcPublished,
		map[string]any{"tool_call": sealed},
		nil,
	)
	if len(pubResolved) != 0 {
		t.Fatalf("raw Published key must never confer executable provenance, got %#v", pubResolved)
	}

	// When a typed fact overwrites facts[key] with a different string than the
	// sealed ObservationData value, provenance is not transferred across the collision.
	gcCollision := NewGuardContext()
	gcCollision.ObservationData = map[string]any{"tool_call": sealed}
	colResolved := resolveRuleEmittedValues(
		map[string]string{"what": "overwritten-plain"},
		map[string][]oarcore.EmittedBinding{"what": {{Name: "paintedwolf.tool_call", Start: 0, End: len("overwritten-plain")}}},
		map[string]any{"paintedwolf.tool_call": "overwritten-plain"},
		gcCollision,
		nil,
		nil,
	)
	if len(colResolved) != 0 {
		t.Fatalf("overwritten typed-fact key must never confer provenance, got %#v", colResolved)
	}

	// Empty sources return ok=false cleanly.
	if _, ok := lookupRawBinding(nil, "a", "a"); ok {
		t.Fatal("lookupRawBinding(nil, ...) = true, want false")
	}
}
