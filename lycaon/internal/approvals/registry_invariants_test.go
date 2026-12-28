package approvals

import (
	"strings"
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

// terminal_open is a command-scoped tool, so ResolveExplanationKey selects
// command explanation keys before the generic tool-name fallback while
// preserving the catalog entry for gateable-key consumers.
func TestTerminalOpenRoutesThroughCommandExplanationKeys(t *testing.T) {
	cfg, err := LoadConfigStock()
	testutil.FailErr(t, "load explanation catalog", err)
	if _, ok := cfg.Explanations["terminal_open"]; !ok {
		t.Fatal("stock catalog missing terminal_open entry required by GateableKeys")
	}
	registry, err := newRegistry(cfg)
	testutil.FailErr(t, "construct explanation registry", err)

	recoverableAction := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: "terminal_open",
			Args: map[string]any{"command": "go test ./internal/approvals"},
		},
		Scope: hitl.ActionScope{ProjectDir: "/proj"},
	}
	recoverable := registry.ExplainAction(recoverableAction, settings.TierRecoverable)
	if recoverable.Key != KeyCommand || recoverable.UsedFallback {
		t.Fatalf("recoverable terminal_open = key %q fallback %v, want %q", recoverable.Key, recoverable.UsedFallback, KeyCommand)
	}

	destructiveAction := hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: "terminal_open",
			Args: map[string]any{"command": "rm -rf /tmp/scratch"},
		},
		Scope: hitl.ActionScope{ProjectDir: "/proj"},
	}
	destructive := registry.ExplainAction(destructiveAction, settings.TierIrreversible)
	if destructive.Key != KeyCommandDestructive || destructive.UsedFallback {
		t.Fatalf("irreversible terminal_open = key %q fallback %v, want %q", destructive.Key, destructive.UsedFallback, KeyCommandDestructive)
	}

	if recoverable.Copy == destructive.Copy {
		t.Fatalf("recoverable and irreversible terminal_open rendered identical copy: %+v", recoverable.Copy)
	}
	if !strings.Contains(recoverable.Copy.AllowLine, "go test ./internal/approvals") &&
		!strings.Contains(recoverable.Copy.What, "go test ./internal/approvals") {
		t.Fatalf("recoverable terminal_open copy omitted command input: %+v", recoverable.Copy)
	}
	if !strings.Contains(destructive.Copy.AllowLine, "rm -rf /tmp/scratch") &&
		!strings.Contains(destructive.Copy.What, "rm -rf /tmp/scratch") {
		t.Fatalf("irreversible terminal_open copy omitted command input: %+v", destructive.Copy)
	}
}

// Every stock explanation compiles and executes through the real template
// renderer, and distinct action inputs produce distinct rendered copies.
func TestExplanationVariablesRenderFromArguments(t *testing.T) {
	cfg, err := LoadConfigStock()
	testutil.FailErr(t, "load explanation catalog", err)
	registry, err := newRegistry(cfg)
	testutil.FailErr(t, "construct explanation registry", err)

	for key, entry := range cfg.Explanations {
		vars := map[string]any{
			"tool":         key,
			"project":      "/proj/sample",
			"path":         "scripts/sample.sh",
			"command":      "go test ./...",
			"url":          "https://example.invalid/spec",
			"action_label": key,
		}
		if len(entry.Scenarios) > 0 {
			for k, v := range ScenarioVars(entry.Scenarios[0]) {
				vars[k] = v
			}
		}
		for slot, tmpl := range map[string]string{
			"what_changes": entry.WhatChanges,
			"who_affected": entry.WhoAffected,
			"if_wrong":     entry.IfWrong,
			"allow_line":   entry.AllowLine,
		} {
			if strings.TrimSpace(tmpl) == "" {
				continue
			}
			out, err := renderTemplateChecked(tmpl, vars)
			if err != nil {
				t.Fatalf("%s.%s failed to render: %v", key, slot, err)
			}
			if out == "" {
				t.Fatalf("%s.%s rendered empty output", key, slot)
			}
			if strings.Contains(out, "{{") || strings.Contains(out, "{%") {
				t.Fatalf("%s.%s left unexpanded template syntax: %q", key, slot, out)
			}
		}
	}

	assertDistinct := func(name string, first, second hitl.ProposedAction, tier settings.ReversibilityTier, tokenA, tokenB string) {
		t.Helper()
		gotA := registry.ExplainAction(first, tier)
		gotB := registry.ExplainAction(second, tier)
		if gotA.Copy == gotB.Copy {
			t.Fatalf("%s: distinct action inputs rendered identical copy: %+v", name, gotA.Copy)
		}
		joinedA := gotA.Copy.What + "\n" + gotA.Copy.Who + "\n" + gotA.Copy.IfWrong + "\n" + gotA.Copy.AllowLine
		joinedB := gotB.Copy.What + "\n" + gotB.Copy.Who + "\n" + gotB.Copy.IfWrong + "\n" + gotB.Copy.AllowLine
		if !strings.Contains(joinedA, tokenA) || strings.Contains(joinedA, tokenB) {
			t.Fatalf("%s: first action copy = %q, want %q without %q", name, joinedA, tokenA, tokenB)
		}
		if !strings.Contains(joinedB, tokenB) || strings.Contains(joinedB, tokenA) {
			t.Fatalf("%s: second action copy = %q, want %q without %q", name, joinedB, tokenB, tokenA)
		}
	}

	assertDistinct(
		"command",
		hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{Tool: "command", Args: map[string]any{"command": "echo alpha-cmd"}},
			Scope:      hitl.ActionScope{ProjectDir: "/proj"},
		},
		hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{Tool: "command", Args: map[string]any{"command": "echo beta-cmd"}},
			Scope:      hitl.ActionScope{ProjectDir: "/proj"},
		},
		settings.TierRecoverable,
		"echo alpha-cmd",
		"echo beta-cmd",
	)

	assertDistinct(
		"chmod",
		hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{Tool: "chmod", Files: []string{"scripts/alpha.sh"}},
			Scope:      hitl.ActionScope{ProjectDir: "/proj"},
		},
		hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{Tool: "chmod", Files: []string{"scripts/beta.sh"}},
			Scope:      hitl.ActionScope{ProjectDir: "/proj"},
		},
		settings.TierRecoverable,
		"scripts/alpha.sh",
		"scripts/beta.sh",
	)

	assertDistinct(
		"http_request",
		hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{Tool: "http_request", Args: map[string]any{"url": "https://alpha.example.invalid/a"}},
			Scope:      hitl.ActionScope{ProjectDir: "/proj"},
		},
		hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{Tool: "http_request", Args: map[string]any{"url": "https://beta.example.invalid/b"}},
			Scope:      hitl.ActionScope{ProjectDir: "/proj"},
		},
		settings.TierRecoverable,
		"https://alpha.example.invalid/a",
		"https://beta.example.invalid/b",
	)
}
