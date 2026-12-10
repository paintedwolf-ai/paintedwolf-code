package toolexecution

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestCapabilityDenialRequiresExactInvocationIdentity(t *testing.T) {
	executor := NewExecutor(nil, nil, "")
	denied := &hitl.CheckpointResponse{
		Status: hitl.DecisionStatusRejected,
		Result: &hitl.DecisionResult{Comments: "Use the local fixture instead."},
	}

	executor.Rejections.rememberCapabilityDenial("session", "", "", denied)
	executor.Rejections.rememberCapabilityDenial("", "call", "", denied)
	if executor.Rejections.takeCapabilityDenial("session", "call", "call") {
		t.Fatal("denial recorded without an exact identity")
	}

	executor.Rejections.rememberCapabilityDenial("session", "call", "call", denied)
	if executor.Rejections.takeCapabilityDenial("session", "other", "other") {
		t.Fatal("denial crossed tool-call identity")
	}
	if !executor.Rejections.takeCapabilityDenial("session", "call", "call") {
		t.Fatal("denial not reported for its own invocation")
	}
	if executor.Rejections.takeCapabilityDenial("session", "call", "call") {
		t.Fatal("denial was not consumed")
	}
}

func TestCapabilityDenialCannotBeConsumedBySiblingChild(t *testing.T) {
	executor := NewExecutor(nil, nil, "")
	executor.Rejections.rememberCapabilityDenial("session", "model-call", "first-child", &hitl.CheckpointResponse{Status: hitl.DecisionStatusRejected})
	if executor.Rejections.takeCapabilityDenial("session", "model-call", "second-child") || executor.Rejections.takeCapabilityDenial("session", "model-call", "") {
		t.Fatal("denial crossed child execution identity")
	}
	if !executor.Rejections.takeCapabilityDenial("session", "model-call", "first-child") {
		t.Fatal("actual child denial lost")
	}
}

// Expiry and cancellation are not a person's No: reporting them as denials would
// teach the agent that walking away settled something.
func TestCapabilityDenialRecordsOnlyRejection(t *testing.T) {
	executor := NewExecutor(nil, nil, "")
	for _, response := range []*hitl.CheckpointResponse{
		{Status: hitl.DecisionStatusApproved, Result: &hitl.DecisionResult{Comments: "approved note"}},
		{Status: hitl.DecisionStatusExpired, Result: &hitl.DecisionResult{Comments: "system expiry"}},
		{Status: hitl.DecisionStatusCanceled},
	} {
		executor.Rejections.rememberCapabilityDenial("session", "call", "call", response)
	}
	if executor.Rejections.takeCapabilityDenial("session", "call", "call") {
		t.Fatal("a non-rejection was recorded as a denial")
	}
}

// A refusal can land on a call that still succeeds — one capability denied inside
// a run that kept going — so the record cannot depend on an error value.
func TestCapabilityDenialRecordedWithoutGuidanceOrError(t *testing.T) {
	executor := NewExecutor(nil, nil, "")
	executor.Rejections.rememberCapabilityDenial("session", "call", "call", &hitl.CheckpointResponse{
		Status: hitl.DecisionStatusRejected,
		Result: &hitl.DecisionResult{Comments: "   "},
	})
	if !executor.Rejections.takeCapabilityDenial("session", "call", "call") {
		t.Fatal("denial without attached direction was not recorded")
	}
}

func TestAttachUserGuidanceSetsAgentPublicKey(t *testing.T) {
	reject := &toolrejection.ToolReject{Code: policycode.OutboundSecretDenied}
	toolrejection.AttachUserGuidance(reject, "  Use the public endpoint.  ")
	if got := reject.Data[toolrejection.UserGuidanceKey]; got != "Use the public endpoint." {
		t.Fatalf("reject guidance = %#v", got)
	}
	toolrejection.AttachUserGuidance(reject, "   ")
	if got := reject.Data[toolrejection.UserGuidanceKey]; got != "Use the public endpoint." {
		t.Fatalf("blank direction overwrote the attached one: %#v", got)
	}
}

func TestIsolationCheckpointRejectDistinguishesHumanDecisionFromUnavailability(t *testing.T) {
	denied := isolationCheckpointReject(policycode.SandboxDirectIpDenied, &hitl.CheckpointResponse{
		Status: hitl.DecisionStatusRejected,
		Result: &hitl.DecisionResult{Comments: "Use mediated egress."},
	})
	if denied.Code != policycode.SandboxDirectIpDenied || denied.Data[toolrejection.UserGuidanceKey] != "Use mediated egress." {
		t.Fatalf("human decision reject = %+v", denied)
	}
	for name, response := range map[string]*hitl.CheckpointResponse{
		"missing":  nil,
		"expired":  {Status: hitl.DecisionStatusExpired},
		"canceled": {Status: hitl.DecisionStatusCanceled},
		"pending":  {Status: hitl.DecisionStatusPending},
	} {
		t.Run(name, func(t *testing.T) {
			reject := isolationCheckpointReject(policycode.SandboxDirectIpDenied, response)
			if reject.Code != policycode.SandboxApprovalUnavailable {
				t.Fatalf("unavailable approval reject = %+v", reject)
			}
		})
	}
}

func TestPathDenialsPreserveUserDirection(t *testing.T) {
	decline := func(context.Context, string, map[string]any, tools.ToolContext, string) (PathPreflightResult, error) {
		return PathPreflightResult{
			DenialCause:  isolation.PathDenialUserDeclined,
			UserGuidance: "Keep the existing location.",
		}, nil
	}
	e := func() *Executor {
		e := NewExecutor(nil, nil, "")
		e.Boundary.readPathPreflight = decline
		e.Boundary.writeRootPreflight = decline
		return e
	}()
	tc := tools.ToolContext{
		Invocation: tools.Invocation{Contract: toolcontract.Contract{Capabilities: toolcontract.CapabilityReadPath | toolcontract.CapabilityWriteRoot}},
	}
	for _, field := range []string{"read_path", "write_root"} {
		path := filepath.Join(t.TempDir(), "intended")
		args := map[string]any{"capability_request": map[string]any{field: path}}
		var err error
		if field == "read_path" {
			err = e.Boundary.preflightReadPath(t.Context(), "command", args, &tc)
		} else {
			err = e.Boundary.preflightWriteRoot(t.Context(), "command", args, &tc)
		}
		var reject *toolrejection.ToolReject
		if !errors.As(err, &reject) || reject.Data[toolrejection.UserGuidanceKey] != "Keep the existing location." || reject.Data["path"] != path {
			t.Fatalf("denial lost direction or path: %v", err)
		}
	}
}

func TestWriteRootAndReadPathDenialCauseAttribution(t *testing.T) {
	t.Parallel()
	denyRule := &settings.ApprovalRule{
		Category: settings.ApprovalCategoryPath,
		Pattern:  "/restricted/**",
		Effect:   settings.ApprovalEffectDeny,
		Source: settings.ApprovalRuleSource{
			Scope:  settings.ApprovalRuleScopeDevice,
			PackID: "acme/security",
			UnitID: "approvals/rules/deny-restricted-path",
		},
	}

	type testCase struct {
		name           string
		result         PathPreflightResult
		wantWriteCode  string
		wantReadCode   string
		wantGuidance   string
		wantRuleFields bool
	}
	cases := []testCase{
		{
			name: "approval_rule_denied",
			result: PathPreflightResult{
				DenialCause: isolation.PathDenialApprovalRule,
				DeniedRules: []hitl.ApprovalRuleMatch{{
					Category: string(denyRule.Category), Pattern: denyRule.Pattern, Effect: string(denyRule.Effect),
					UnitID: denyRule.Source.UnitID, PackID: denyRule.Source.PackID, Scope: string(denyRule.Source.Scope),
				}},
			},
			wantWriteCode:  "APPROVAL_RULE_DENIED",
			wantReadCode:   "APPROVAL_RULE_DENIED",
			wantRuleFields: true,
		},
		{
			name: "control_plane_policy_denied",
			result: PathPreflightResult{
				DenialCause: isolation.PathDenialControlPlanePolicy,
			},
			wantWriteCode: policycode.SandboxControlPlaneDenied.String(),
			wantReadCode:  policycode.SandboxControlPlaneDenied.String(),
		},
		{
			name: "path_too_long",
			result: PathPreflightResult{
				DenialCause: isolation.PathDenialPathTooLong,
			},
			wantWriteCode: policycode.SandboxPathTooLong.String(),
			wantReadCode:  policycode.SandboxPathTooLong.String(),
		},
		{
			name: "user_declined",
			result: PathPreflightResult{
				DenialCause:  isolation.PathDenialUserDeclined,
				UserGuidance: "Keep writes inside the project workspace.",
			},
			wantWriteCode: policycode.SandboxWriteRootDenied.String(),
			wantReadCode:  policycode.SandboxReadPathDenied.String(),
			wantGuidance:  "Keep writes inside the project workspace.",
		},
		{
			name: "prior_user_declined",
			result: PathPreflightResult{
				DenialCause: isolation.PathDenialPriorUserDeclined,
			},
			wantWriteCode: policycode.SandboxWriteRootDenied.String(),
			wantReadCode:  policycode.SandboxReadPathDenied.String(),
		},
		{
			name: "nonhuman_or_unattributed_rejected",
			result: PathPreflightResult{
				DenialCause: isolation.PathDenialNonHumanRejected,
			},
			wantWriteCode: policycode.SandboxApprovalUnavailable.String(),
			wantReadCode:  policycode.SandboxApprovalUnavailable.String(),
		},
		{
			name: "approval_unavailable_and_unknown_cause",
			result: PathPreflightResult{
				Authorized:  false,
				DenialCause: isolation.PathDenialCause("unexpected_cause"),
			},
			wantWriteCode: policycode.SandboxApprovalUnavailable.String(),
			wantReadCode:  policycode.SandboxApprovalUnavailable.String(),
		},
	}

	bp := stockBlockPlane(t)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			assertPathDenialPreflights(t, bp, denyRule, tc.result, tc.wantWriteCode, tc.wantReadCode, tc.wantGuidance, tc.wantRuleFields)
		})
	}
}

func assertPathDenialPreflights(
	t *testing.T,
	bp *toolfeedback.BlockPlane,
	denyRule *settings.ApprovalRule,
	res PathPreflightResult,
	wantWriteCode, wantReadCode, wantGuidance string,
	wantRuleFields bool,
) {
	t.Helper()
	exec := NewExecutor(nil, nil, "implement")
	exec.Rejections.SetBlockPlane(bp)
	preflight := func(context.Context, string, map[string]any, tools.ToolContext, string) (PathPreflightResult, error) {
		return res, nil
	}
	exec.Boundary.SetWriteRootPreflight(preflight)
	exec.Boundary.SetReadPathPreflight(preflight)

	toolCtx := tools.ToolContext{
		Identity: tools.InvocationIdentity{Agent: "implement", SessionID: "sess-attr"},
		Invocation: tools.Invocation{
			Contract: toolcontract.Contract{
				Capabilities: toolcontract.CapabilityWriteRoot | toolcontract.CapabilityReadPath,
			},
		},
	}
	target := filepath.Join(t.TempDir(), "restricted", "out")

	checkErr := func(label string, err error, wantCode string) {
		t.Helper()
		refusal, ok := guidance.RefusalFromError(err)
		if !ok || refusal == nil || refusal.Code().String() != wantCode {
			t.Fatalf("%s refusal = %v, want code %s", label, err, wantCode)
		}
		cause := toolrejection.AsToolReject(err)
		if cause == nil || cause.Code.String() != wantCode {
			t.Fatalf("%s underlying ToolReject = %+v, want code %s", label, cause, wantCode)
		}
		if got, _ := cause.Data[toolrejection.UserGuidanceKey].(string); got != wantGuidance {
			t.Errorf("%s user guidance = %q, want %q", label, got, wantGuidance)
		}
		rendered := refusal.Error() + "\n" + refusal.Copy["what"] + "\n" + refusal.Copy["cause"] + "\n" + refusal.Copy["fix"]
		if wantGuidance != "" && !strings.Contains(rendered, wantGuidance) {
			t.Errorf("%s copy dropped the user's guidance %q:\n%s", label, wantGuidance, rendered)
		}
		if wantRuleFields {
			for k, want := range map[string]string{
				"rule_unit_id":  denyRule.Source.UnitID,
				"rule_pack_id":  denyRule.Source.PackID,
				"rule_scope":    string(denyRule.Source.Scope),
				"rule_category": string(denyRule.Category),
				"rule_pattern":  denyRule.Pattern,
				"path":          target,
			} {
				if got, _ := cause.Data[k].(string); got != want {
					t.Errorf("%s cause.Data[%q] = %q, want %q", label, k, got, want)
				}
			}
		}
	}

	writeArgs := map[string]any{
		"command":            "cp out " + target,
		"capability_request": map[string]any{"write_root": target},
	}
	tctxWrite := toolCtx
	checkErr("preflightWriteRoot", exec.Boundary.preflightWriteRoot(t.Context(), "command", writeArgs, &tctxWrite), wantWriteCode)

	redirectSubject, subErr := pathgrant.OutputRedirectSubject(filepath.Join(target, "file.txt"))
	if subErr != nil {
		t.Fatalf("redirect subject: %v", subErr)
	}
	_, redirectErr := exec.Boundary.ReviewRedirectRoot(t.Context(), toolCtx, "redirect-effect", ">", redirectSubject)
	if !wantRuleFields {
		checkErr("ReviewRedirectRoot", redirectErr, wantWriteCode)
	} else if refusal, ok := guidance.RefusalFromError(redirectErr); !ok || refusal.Code().String() != wantWriteCode {
		t.Fatalf("ReviewRedirectRoot refusal = %v, want %s", redirectErr, wantWriteCode)
	}

	readArgs := map[string]any{
		"command":            "cat " + target,
		"capability_request": map[string]any{"read_path": target},
	}
	tctxRead := toolCtx
	checkErr("preflightReadPath", exec.Boundary.preflightReadPath(t.Context(), "command", readArgs, &tctxRead), wantReadCode)
}

// A declined composed card refuses a local port target with the code its
// single-axis or combined review gives for the same directions.
func TestComposedLocalPortDenialFollowsTheRequestedDirections(t *testing.T) {
	for _, tc := range []struct {
		port hitl.LocalPort
		want policycode.Code
	}{
		{hitl.LocalPort{Port: 8080, Connect: true}, policycode.SandboxLoopbackConnectDenied},
		{hitl.LocalPort{Port: 8080, Listen: true}, policycode.SandboxLocalListenDenied},
		{hitl.LocalPort{AnyPort: true, Listen: true, Connect: true}, policycode.SandboxLocalNetworkDenied},
	} {
		plan := &hitl.ApprovalPlan{Subject: hitl.ApprovalSubject{
			Kind:    hitl.ApprovalSubjectLocalPort,
			Targets: []hitl.ApprovalTarget{{Kind: "local_port", Label: tc.port.TargetLabel(), Details: tc.port.TargetDetails()}},
		}}
		if got, path := capabilityReviewDenialCodeAndPath(plan); got != tc.want || path != "" {
			t.Errorf("listen=%v connect=%v: code %q path %q, want %q", tc.port.Listen, tc.port.Connect, got, path, tc.want)
		}
	}
}
