package approvals_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/approvals"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestExplainActionUnknownUsesFallback(t *testing.T) {
	reg, err := approvals.LoadRegistryStock()
	if err != nil {
		t.Fatalf("LoadRegistryStock: %v", err)
	}
	got := reg.ExplainAction(hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: "not_in_registry_xyz",
		},
	}, settings.TierIrreversible)
	if !got.UsedFallback {
		t.Fatal("expected UsedFallback for unknown tool")
	}
	if got.Copy.What == "" {
		t.Fatal("expected generic what copy")
	}
}

func TestGateableKeysComplete(t *testing.T) {
	reg, err := approvals.LoadRegistryStock()
	if err != nil {
		t.Fatalf("LoadRegistryStock: %v", err)
	}
	for _, key := range approvals.GateableKeys() {
		if _, ok := reg.Entry(key); !ok {
			t.Fatalf("missing gateable entry %q", key)
		}
	}
	if len(reg.Keys()) == 0 {
		t.Fatal("expected registry keys")
	}
}

func TestGateableKeysAreReachableByResolveExplanationKey(t *testing.T) {
	// Command-scoped tools route to KeyCommand / KeyCommandDestructive / KeyPathOutsideProject;
	// non-command tools like terminal_read route to their own key.
	if got := approvals.ResolveExplanationKey(hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{Tool: "terminal_open"},
	}, settings.TierRecoverable); got != approvals.KeyCommand {
		t.Fatalf("recoverable terminal_open key = %q, want %q", got, approvals.KeyCommand)
	}
	if got := approvals.ResolveExplanationKey(hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{Tool: "terminal_open"},
	}, settings.TierIrreversible); got != approvals.KeyCommandDestructive {
		t.Fatalf("irreversible terminal_open key = %q, want %q", got, approvals.KeyCommandDestructive)
	}
	if got := approvals.ResolveExplanationKey(hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{Tool: "terminal_open", Files: []string{"/etc/hosts"}},
		Scope:      hitl.ActionScope{ProjectDir: "/workspace/project"},
	}, settings.TierRecoverable); got != approvals.KeyPathOutsideProject {
		t.Fatalf("outside-workspace terminal_open key = %q, want %q", got, approvals.KeyPathOutsideProject)
	}
	if got := approvals.ResolveExplanationKey(hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{Tool: "terminal_read"},
	}, settings.TierRecoverable); got != "terminal_read" {
		t.Fatalf("terminal_read key = %q, want terminal_read", got)
	}
	for _, key := range approvals.GateableKeys() {
		if key != approvals.KeyCommand && settings.IsCommandToolName(key) {
			t.Errorf("gateable key %q is unreachable because command-scoped tools route to %q/%q", key, approvals.KeyCommand, approvals.KeyCommandDestructive)
		}
	}
}

func TestRenderFailureNeverReturnsAuthoredExplanationTemplate(t *testing.T) {
	raw := "{{ invalid"
	copy := approvals.RenderEntry(approvals.ExplanationEntry{WhatChanges: raw}, nil)
	if copy.What == raw {
		t.Fatalf("render failure exposed template source: %q", copy.What)
	}
}

func TestMCPExplanationUsesHostIdentity(t *testing.T) {
	reg, err := approvals.LoadRegistryStock()
	testutil.FailErr(t, "load explanation registry", err)
	for _, subject := range []string{"Provider with spaces.search", "Provider.with.dots.tool.with.dots", "Provider[ab].read"} {
		t.Run(subject, func(t *testing.T) {
			action := hitl.ProposedAction{
				Invocation: hitl.ActionInvocation{
					Tool: "mcp_provider_search",
					Args: map[string]any{"provider": "spoof-provider", "action_label": "spoof-action"},
				},
				Resources: hitl.ActionResources{
					ApprovalCategory: "mcp",
					ApprovalSubject:  subject,
				},
			}
			vars := approvals.ActionTemplateVars(action)
			if vars["action_label"] != subject || vars["tool"] != action.Invocation.Tool {
				t.Fatalf("display altered tool identity: %+v", vars)
			}
			got := reg.ExplainAction(action, settings.TierRecoverable)
			if got.Key != approvals.KeyMCPCall || got.UsedFallback || !strings.Contains(got.Copy.What, subject) {
				t.Fatalf("MCP explanation lost canonical identity: %+v", got)
			}
			if strings.Contains(got.Copy.What, "spoof-") {
				t.Fatalf("MCP arguments replaced host identity: %q", got.Copy.What)
			}
		})
	}
}
