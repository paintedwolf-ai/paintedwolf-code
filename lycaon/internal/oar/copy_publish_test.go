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
			What:    "Blocked; run {{paintedwolf.command}}.",
			Fix:     "Or try {{extra_shells}}.",
			Instead: "{{paintedwolf.unused}}",
		},
	}

	gc := &GuardContext{
		ObservationData: map[string]any{
			"command": toolCall,
		},
		Published: map[string]any{
			"paintedwolf.command": toolCall.String(),
			"extra_shells":        shellCmd.String() + ", " + otherShell.String(),
		},
	}
	data := map[string]any{
		"extra_shells": []hostsyntax.Shell{shellCmd, otherShell},
	}

	// When observation is off, EmittedCopyValues stays empty.
	off := decisionFromRule(t.Context(), rule, gc, data)
	if len(off.EmittedCopyValues) != 0 {
		t.Fatalf("EmittedCopyValues without active observer = %#v, want empty", off.EmittedCopyValues)
	}

	// When observation is active, EmittedCopyValues attaches per-field hostsyntax.Encoded
	// values for emitted bindings and Render forwards them through guidance.RenderPolicyCopy.
	var seen []hostsyntax.Encoded
	rec := &pongoplain.BranchRecorder{
		ObserveOutput: func(_ string, _ string, encoded []hostsyntax.Encoded) {
			seen = append(seen, encoded...)
		},
	}
	pongoplain.ActiveBranchRecorder.Store(rec)
	defer pongoplain.ActiveBranchRecorder.Store(nil)

	on := decisionFromRule(t.Context(), rule, gc, data)
	if got := on.EmittedCopyValues["what"]; len(got) != 1 || got[0] != hostsyntax.Encoded(toolCall) {
		t.Fatalf("what EmittedCopyValues = %#v, want [%v]", got, toolCall)
	}
	if got := on.EmittedCopyValues["fix"]; len(got) != 2 || got[0] != hostsyntax.Encoded(shellCmd) || got[1] != hostsyntax.Encoded(otherShell) {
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
	resolved := resolveRuleEmittedValues(
		map[string][]string{"what": {NextStepsFact}},
		nil,
		map[string]any{api.ToolFeedbackNextCalls: []toolreach.Call{{Tool: "read"}}},
		[]toolreach.Call{{Tool: "read", Args: map[string]any{"path": "a.go"}}},
	)
	if got := resolved["what"]; len(got) != 1 || got[0].String() != stepCall.String() {
		t.Fatalf("resolved next_steps = %#v, want [%s]", got, stepCall.String())
	}

	// Empty sources return ok=false cleanly.
	if _, ok := lookupRawBinding(nil, "a", "a"); ok {
		t.Fatal("lookupRawBinding(nil, ...) = true, want false")
	}
}
