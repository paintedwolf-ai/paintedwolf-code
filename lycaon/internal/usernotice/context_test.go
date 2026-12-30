package usernotice

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/llm/failure"
	"github.com/lycaon/lycaon/internal/llm/providerretry"
	"github.com/lycaon/lycaon/internal/session/spendguard"
	"github.com/lycaon/lycaon/internal/testutil"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	"github.com/lycaon/lycaon/internal/workflow/runstate"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestContextFromPromptErrorProvider(t *testing.T) {
	ctx := ContextFromPromptError(&failure.ProviderNotConfiguredError{ProviderID: "openai"})
	if ctx["provider_id"] != "openai" {
		t.Fatalf("ctx = %#v", ctx)
	}
}

func TestContextFromPromptErrorEmptyCompletion(t *testing.T) {
	ctx := ContextFromPromptError(&failure.ProviderEmptyCompletionError{
		ProviderID: "fireworks",
		Model:      "llama-3.1-8b",
	})
	if ctx["provider_id"] != "fireworks" || ctx["model"] != "llama-3.1-8b" {
		t.Fatalf("ctx = %#v", ctx)
	}
}

func TestOutputLimitNoticeUsesTerminalReason(t *testing.T) {
	catalog := loadTestCatalog(t)
	for _, reason := range []string{"length", "max_tokens", "MAX_TOKENS", "provider said length in diagnostic prose"} {
		ctx := ContextFromPromptError(&failure.ProviderEmptyCompletionError{Reason: reason, Terminal: true})
		copy, ok := catalog.Render("provider_empty_completion", ctx)
		if !ok {
			t.Fatal("empty completion notice did not render")
		}
		if got := strings.Contains(copy.Message, "output budget"); got != (reason != "provider said length in diagnostic prose") {
			t.Fatalf("output limit notice = %+v for reason %q", copy, reason)
		}
	}
}

func TestContextFromInterruptedResponseUsesProviderIdentity(t *testing.T) {
	ctx := ContextFromPromptError(&failure.ProviderResponseInterruptedError{
		ProviderID: "fixture", Model: "model", Cause: errors.New("private transport diagnostic"),
	})
	if len(ctx) != 2 || ctx["provider_id"] != "fixture" || ctx["model"] != "model" {
		t.Fatalf("interrupted response context = %#v", ctx)
	}
}

func TestProviderHTTPNoticeContexts(t *testing.T) {
	catalog := loadTestCatalog(t)
	type noticeError interface {
		error
		NoticeCode() wire.NoticeCode
	}
	for _, tc := range []struct {
		id, model        string
		status, attempts int
		want             map[string]any
	}{
		{" host ", " model ", 503, 4, map[string]any{"provider_id": "host", "model": "model", "status": 503, "attempts": 4}},
		{"host", " ", 0, 3, map[string]any{"provider_id": "host", "attempts": 3}},
		{" ", "model", 500, -1, map[string]any{"model": "model", "status": 500}},
		{"", "", -1, 0, map[string]any{}},
	} {
		for _, cause := range []noticeError{
			&failure.ProviderRateLimitedError{ProviderID: tc.id, Model: tc.model, Status: tc.status, Attempts: tc.attempts, Detail: "private", RetryAfter: 1},
			&failure.ProviderOverloadedError{ProviderID: tc.id, Model: tc.model, Status: tc.status, Attempts: tc.attempts, Detail: "private", RetryAfter: 1},
			&failure.ProviderServerError{ProviderID: tc.id, Model: tc.model, Status: tc.status, Attempts: tc.attempts, Detail: "private", RetryAfter: 1},
		} {
			code := string(cause.NoticeCode())
			got := ContextFromPromptError(fmt.Errorf("transport: %w", cause))
			if !maps.Equal(got, tc.want) {
				t.Fatalf("%T/%s context = %#v, want %#v", cause, code, got, tc.want)
			}
			if _, ok := catalog.Render(code, got); !ok {
				t.Fatalf("%s cannot render with %#v", code, got)
			}
			if len(tc.want) == 4 {
				schema := catalog.cfg.UserNotices[code].ContextSchema
				keys, ok := schema["optional"].([]any)
				if !ok || len(keys) != len(got) || len(schema) != 1 {
					t.Fatalf("%s schema = %#v, want all context keys optional", code, schema)
				}
				for _, key := range keys {
					name, ok := key.(string)
					if _, found := got[name]; !ok || !found {
						t.Fatalf("%s missing or repeated field %#v", code, key)
					}
					delete(got, name)
				}
			}
		}
	}
}

func TestCloudflarePaidPlanNoticeUsesStructuredReason(t *testing.T) {
	catalog := loadTestCatalog(t)
	for _, reason := range []providerretry.ProviderRejectionReason{"", providerretry.RejectionCloudflareWorkersPaidRequired} {
		err := &providerretry.ProviderRequestRejectedError{
			ProviderID: "cloudflare-workers-ai-1", Model: "@cf/zai-org/glm-5.3-flash", Status: 403,
			Reason: reason, Cause: errors.New("private provider diagnostic: Workers Paid plan 5035"),
		}
		ctx := ContextFromPromptError(err)
		copy, ok := catalog.Render("provider_request_rejected", ctx)
		if !ok {
			t.Fatal("provider rejection notice did not render")
		}
		if strings.Contains(copy.Message, "private provider diagnostic") {
			t.Fatalf("provider diagnostics leaked into notice: %s", copy.Message)
		}
		if reason == "" {
			if strings.Contains(copy.Message, "Workers Paid plan") {
				t.Fatalf("provider prose was treated as a plan restriction: %s", copy.Message)
			}
			continue
		}
		if !strings.Contains(copy.Message, err.Model) || !strings.Contains(copy.Message, "Workers Paid plan") {
			t.Fatalf("paid plan notice lacks actionable guidance: %+v", copy)
		}
	}
}

func TestContextFromPromptErrorNotRunnable(t *testing.T) {
	ctx := ContextFromPromptError(&runstate.NotRunnableError{Reason: "paused", Status: wire.WorkflowRunStatusPaused})
	if ctx["reason"] != "paused" {
		t.Fatalf("ctx = %#v", ctx)
	}
}

// The notice names the exact version a run is pinned to, even when the error
// arrives wrapped by the turn that hit it.
func TestWorkflowVersionUnavailableNoticeNamesThePinnedVersion(t *testing.T) {
	err := fmt.Errorf("prompt turn: %w", &runstate.WorkflowVersionUnavailableError{WorkflowID: "security-survey", Version: "1.0.0"})
	ctx := ContextFromPromptError(err)
	if ctx["workflow_id"] != "security-survey" || ctx["version"] != "1.0.0" {
		t.Fatalf("ctx = %#v", ctx)
	}
	copy := loadTestCatalog(t).RenderWire(string(wire.NoticeCodeWorkflowVersionUnavailable), ctx)
	if !strings.Contains(copy.Message, "security-survey@1.0.0") {
		t.Fatalf("notice does not name the pinned version: %q", copy.Message)
	}
	if blank := ContextFromPromptError(&runstate.WorkflowVersionUnavailableError{}); len(blank) != 0 {
		t.Fatalf("an unidentified version must render the generic copy, got ctx %#v", blank)
	}
}

func TestContextFromPromptErrorGeneric(t *testing.T) {
	ctx := ContextFromPromptError(errors.New("boom"))
	if ctx["detail"] != "boom" {
		t.Fatalf("generic error ctx = %#v want detail=boom", ctx)
	}
	if ctx := ContextFromPromptError(guidance.ErrGroundingEscalated); len(ctx) != 0 {
		t.Fatalf("grounding ctx = %#v want empty map", ctx)
	}
}

func TestContextFromSpendCeilingErrorDisclosesPartialPricing(t *testing.T) {
	ctx := ContextFromPromptError(&spendguard.CeilingReached{
		CeilingUSD: 5, SpentUSD: 5.12, Coverage: wire.CostEstimateLowerBound, UnpricedTokens: 100, UnknownChargedCalls: 2,
	})
	if ctx["ceiling_usd"] != "5.00" || ctx["spent_usd"] != "5.12" || ctx["estimate_coverage"] != "lower_bound" || ctx["unpriced_tokens"] != 100 || ctx["unknown_charged_calls"] != 2 {
		t.Fatalf("spend ceiling ctx = %#v", ctx)
	}
}

func TestSanitizePromptFailureDetail(t *testing.T) {
	got := sanitizePromptFailureDetail("openai: HTTP 401: Authorization: Bearer secret-token-value")
	if !strings.Contains(got, "openai: HTTP 401") {
		t.Fatalf("detail missing cause: %q", got)
	}
	if strings.Contains(got, "secret-token-value") {
		t.Fatalf("detail leaked bearer token: %q", got)
	}
	long := strings.Repeat("x", maxPromptFailureDetailRunes+40)
	truncated := sanitizePromptFailureDetail(long)
	if utf8.RuneCountInString(truncated) != maxPromptFailureDetailRunes {
		t.Fatalf("truncated len = %d want %d (%q)", utf8.RuneCountInString(truncated), maxPromptFailureDetailRunes, truncated)
	}
	if !strings.HasSuffix(truncated, "…") {
		t.Fatalf("truncated missing ellipsis: %q", truncated)
	}
}

func TestRenderWireUsesContextFromPromptError(t *testing.T) {
	cfg, err := LoadNoticeDir(filepath.Join("..", "..", "config", "packs", "painted-wolf", "platform", "host", "user-notices"))
	testutil.FailErr(t, "load host/user-notices", err)
	catalog := NewCatalog(cfg)
	copy := catalog.RenderWire("provider_not_configured", ContextFromPromptError(
		&failure.ProviderNotConfiguredError{ProviderID: "fireworks"},
	))
	if copy.Message == "" || copy.Title == "" {
		t.Fatalf("copy = %#v", copy)
	}
}

func TestOutputTruncatedNoticeRendersLowOutputCeilingAndTruncatedTool(t *testing.T) {
	catalog := loadTestCatalog(t)
	err := &failure.ProviderOutputTruncatedError{
		ProviderID:          "anthropic",
		Model:               "claude-sonnet-4-5",
		FinishReason:        "length",
		MaxTokens:           8192,
		ConfiguredMaxTokens: 8192,
		ProviderMaxTokens:   64000,
		ToolCallTruncated:   true,
		ToolName:            "write",
		ToolArgsBytes:       512,
		RecoveryAttempted:   true,
	}
	ctx := ContextFromPromptError(err)
	if ctx["tool_call_truncated"] != true || ctx["tool"] != "write" || ctx["tool_args_bytes"] != 512 {
		t.Fatalf("unexpected tool vars in ctx: %#v", ctx)
	}
	if ctx["low_output_ceiling"] != true || ctx["configured_max_tokens"] != 8192 || ctx["provider_max_tokens"] != 64000 {
		t.Fatalf("unexpected ceiling vars in ctx: %#v", ctx)
	}
	copy, ok := catalog.Render("provider_empty_completion", ctx)
	if !ok {
		t.Fatal("expected provider_empty_completion to render")
	}
	if !strings.Contains(copy.Message, "write") || !strings.Contains(copy.Message, "8192") || !strings.Contains(copy.Message, "64000") || !strings.Contains(copy.SuggestedAction, "Raise max_tokens") {
		t.Fatalf("rendered notice missing tool or ceiling guidance: %+v", copy)
	}
}

func TestWorkflowErrorContextPhaseMissing(t *testing.T) {
	ctx, ok := workflowErrorContext(&workflowdef.PhaseMissingError{
		WorkflowID: "security-survey",
		Version:    "1.0.0",
		Phase:      "triage",
	})
	if !ok {
		t.Fatal("workflowErrorContext did not recognize PhaseMissingError")
	}
	if ctx["workflow_id"] != "security-survey" || ctx["version"] != "1.0.0" || ctx["phase"] != "triage" {
		t.Fatalf("workflowErrorContext = %#v", ctx)
	}
}
