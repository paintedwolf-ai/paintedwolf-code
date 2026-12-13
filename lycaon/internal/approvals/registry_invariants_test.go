package approvals

import (
	"regexp"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRegistryRequiresCatalogFallback(t *testing.T) {
	cfg, err := LoadConfigStock()
	testutil.FailErr(t, "load explanation catalog", err)
	delete(cfg.Explanations, FallbackExplanationKey)
	if registry, err := newRegistry(cfg); err == nil || registry != nil {
		t.Fatal("registry accepted a missing fallback entry")
	}
}

func TestUnknownActionsUseCatalogCopy(t *testing.T) {
	cfg, err := LoadConfigStock()
	testutil.FailErr(t, "load explanation catalog", err)
	entry := cfg.Explanations[FallbackExplanationKey]
	entry.WhatChanges = "catalog-marker {{ tool }}"
	cfg.Explanations[FallbackExplanationKey] = entry
	registry, err := newRegistry(cfg)
	testutil.FailErr(t, "construct explanation registry", err)
	action := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: "unknown_fixture_action",
		},
	}
	got := registry.ExplainAction(action, settings.TierIrreversible)
	want := RenderEntry(entry, ActionTemplateVars(action))
	if !got.UsedFallback || got.Copy != want {
		t.Fatalf("unknown action bypassed catalog copy: got=%+v want=%+v", got, want)
	}
}

// A known action renders its own catalog entry, never the fallback.
func TestKnownActionsUseTheirCatalogEntry(t *testing.T) {
	cfg, err := LoadConfigStock()
	testutil.FailErr(t, "load explanation catalog", err)
	entry := cfg.Explanations[KeyCommandDestructive]
	entry.WhatChanges = "destructive-what {{ tool }}"
	entry.IfWrong = "destructive-if-wrong"
	cfg.Explanations[KeyCommandDestructive] = entry
	registry, err := newRegistry(cfg)
	testutil.FailErr(t, "construct explanation registry", err)
	got := registry.ExplainAction(hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: "command",
			Args: map[string]any{"command": "git push origin main"},
		},
		Scope: hitl.ActionScope{ProjectDir: "/proj"},
	}, settings.TierIrreversible)
	if got.Key != KeyCommandDestructive || got.UsedFallback {
		t.Fatalf("destructive command explanation = key %q fallback %v", got.Key, got.UsedFallback)
	}
	if got.Copy.What != "destructive-what command" || got.Copy.IfWrong != "destructive-if-wrong" {
		t.Fatalf("destructive command copy = %+v, want the catalog entry", got.Copy)
	}
}

var templateVar = regexp.MustCompile(`{{\s*([a-z_]+)\s*}}`)

// Every variable a stock explanation names renders from the same-named
// invocation argument, except the host's own keys, which no argument replaces.
func TestExplanationVariablesRenderFromArguments(t *testing.T) {
	cfg, err := LoadConfigStock()
	testutil.FailErr(t, "load explanation catalog", err)
	host := ActionTemplateVars(hitl.ProposedAction{})
	for key, entry := range cfg.Explanations {
		text := entry.WhatChanges + entry.WhoAffected + entry.IfWrong + entry.AllowLine
		for _, m := range templateVar.FindAllStringSubmatch(text, -1) {
			name := m[1]
			probe := "probe-" + name
			vars := ActionTemplateVars(hitl.ProposedAction{Invocation: hitl.ActionInvocation{Args: map[string]any{name: probe}}})
			_, hostKey := host[name]
			if hostKey == (vars[name] == probe) && name != "command" {
				t.Fatalf("%s: %s from argument = %v, host key %v", key, name, vars[name], hostKey)
			}
		}
	}
}
