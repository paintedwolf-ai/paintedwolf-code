package toolexecution

import (
	"github.com/lycaon/lycaon/internal/capabilityrequest"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/policycode/policycodetest"
	"github.com/lycaon/lycaon/internal/toolfeedback"

	"github.com/lycaon/lycaon/internal/toolrejection"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// [OAR-EVAL-6] Shared validation categories never select another failure's
// recovery or side effects. Exercise the stock decision before renderer fallback.
func TestCatalogIntrinsicRejectionsKeepTheirIdentity(t *testing.T) {
	bp := stockBlockPlane(t)
	for _, tc := range []struct {
		tool string
		code policycode.Code
	}{
		{"read", policycode.ReadFileTooLarge},
		{"summarize", policycode.ReadFileTooLarge},
		{"diff", policycode.ReadFileTooLarge},
		{"jq_edit", policycode.ReadFileTooLarge},
		{"edit", policycode.EditFileTooLarge},
		{"replace_lines", policycode.EditFileTooLarge},
		{"code_rewrite", policycode.EditFileTooLarge},
		{"jq_edit", policycode.EditFileTooLarge},
		{"write", policycode.EditFileTooLarge},
		{"restore_version", policycode.EditFileTooLarge},
		{"jq", policycode.ReadBinaryDenied},
		{"edit", policycode.ReadBinaryDenied},
		{"replace_lines", policycode.ReadBinaryDenied},
		{"code_rewrite", policycode.ReadBinaryDenied},
		{"read", policycode.SandboxApprovalUnavailable},
		{"secret_generate", policycode.SandboxApprovalUnavailable},
		{"measure_page", policycode.PageNotFound},
		{"measure_page", policycode.PageNotRunning},
		{"view_image", policycode.ImageFormatUnsupported},
		{"view_image", policycode.ImageCorrupted},
		{"view_image", policycode.ImageDimensionsExceeded},
		{"command", policycode.HostApprovalPlanInvalid},
		{"verify", policycode.HostApprovalPlanInvalid},
		{"page_open", policycode.HostApprovalPlanInvalid},
		{"http_request", policycode.HostApprovalPlanInvalid},
		{"read", policycode.HostApprovalPlanInvalid},
		{"secret_generate", policycode.HostApprovalPlanInvalid},

		{"git_commit", policycode.GitCommitPathDenied},
		{"git_checkout", policycode.GitCommitPathDenied},
		{"git_merge", policycode.GitCommitPathDenied},
		{"git_stash", policycode.GitCommitPathDenied},

		{"answer_decision", policycode.DecisionChanged},
		{"worker_cancel", policycode.WorkerCancelTerminal},
		{"task", policycode.WorkerTypeUnavailable},
		{"promote_overlay", policycode.OverlayPromoteNotFound},
		{"read", policycode.ProjectHasNoRoots},
		{"workflow_transition", policycode.WorkflowTransitionInactive},
		{"read", policycode.ReadArgsConflict},
		{"capture_page", policycode.CaptureActionsBounds},
		{"page_act", policycode.CaptureActionsBounds},
		{"page_act", policycode.CaptureTargetInvalid},
		{"page_open", policycode.CaptureNavigationDenied},
		{"page_open", policycode.CaptureProjectDirInvalid},
		{"page_open", policycode.CaptureProjectDirMissing},
		{"page_open", policycode.CaptureStaticEntryMissing},
		{"page_open", policycode.CaptureProcessNotRunning},
		{"page_open", policycode.CaptureServeFailed},
		{"page_open", policycode.CaptureUrlNotLoopback},
		{"page_snapshot", policycode.CaptureOutputOversized},
		{"capture_page", policycode.CaptureOutputOversized},
		{"page_open", policycode.CaptureUrlUnreachable},
		{"page_open", policycode.BrowserEngineUnavailable},
		{"render_view", policycode.RenderAssetDenied},
		{"render_view", policycode.RenderMarkupForbidden},
		{"grep", policycode.GrepDeadlineExceeded},
		{"find", policycode.SurveyInventoryWarming},
		{"wait", policycode.WaitProbeSecretUnsupported},
	} {
		t.Run(tc.code.String(), func(t *testing.T) {
			gc := oar.NewGuardContext()
			gc.ObserveToolCall(tc.tool, nil)
			toolfeedback.ApplyToolRejectObservations(gc, &toolrejection.ToolReject{Code: tc.code})
			result, err := bp.Pipeline.EvaluateBlock(t.Context(), oar.AnchorToolRejected, gc)
			testutil.FailErr(t, "evaluate catalog rejection", err)
			if result == nil || result.Decision == nil || result.Decision.Code != tc.code {
				t.Fatalf("decision for %s = %+v", tc.code, result)
			}
		})
	}
}

func TestCatalogCapabilityRecoveryUsesInvocationContract(t *testing.T) {
	bp := stockBlockPlane(t)
	for _, capabilities := range []toolcontract.Capability{0, toolcontract.CapabilityLoopbackConnect} {
		contract := toolcontract.Contract{Capabilities: capabilities}
		reject := capabilityrequest.ValidateCapabilityContract("command", contract, map[string]any{
			"capability_request": map[string]any{"direct_ip": map[string]any{}},
		})
		if reject == nil {
			t.Fatal("unsupported direct IP accepted")
		}
		// Recovery uses the definition validated for this invocation.
		err := bp.RejectFromObservation(t.Context(), oar.AnchorToolRejected, "command", "implement", nil, reject)
		if err == nil {
			t.Fatal("missing capability refusal")
		}
		text := err.Error()
		if strings.Contains(text, "local_listen") || strings.Contains(text, "socket_paths") {
			t.Fatalf("recovery widened invocation capabilities: %s", text)
		}
		if strings.Contains(text, "loopback_connect") != contract.Supports(toolcontract.CapabilityLoopbackConnect) {
			t.Fatalf("wrong client capability recovery: %s", text)
		}
	}

	_, parseReject := capabilityrequest.ParseCapabilityRequest(map[string]any{
		"capability_request": map[string]any{"write_root": "receipt.json"},
	})
	if parseReject == nil {
		t.Fatal("relative write_root accepted")
	}
	err := bp.RejectFromObservation(t.Context(), oar.AnchorToolRejected, "command", "implement", nil, parseReject)
	if err == nil {
		t.Fatal("missing capability refusal for relative write_root")
	}
	text := err.Error()
	if strings.Contains(text, "accepts no execution capability request") {
		t.Fatalf("command capability rejection falsely claimed no capabilities are accepted: %s", text)
	}
	if !strings.Contains(text, "write_root") || !strings.Contains(text, "following this tool's schema") {
		t.Fatalf("parse rejection lost the receiving tool schema: %s", text)
	}
}

func TestCatalogMCPHostRefusalsAreNotServerFailures(t *testing.T) {
	bp := stockBlockPlane(t)
	for _, code := range []string{
		"MCP_CONSENT_STATE_UNAVAILABLE", "MCP_TRANSPORT_UNAVAILABLE", "MCP_TOOL_ERROR",
		"OUTBOUND_SECRET_DENIED", "OUTBOUND_SECRET_SCREEN_FAILED",
	} {
		t.Run(code, func(t *testing.T) {
			gc := oar.NewGuardContext()
			gc.ObserveToolCall("mcp_fixture_action", nil)
			toolfeedback.ApplyToolRejectObservations(gc, &toolrejection.ToolReject{Code: policycodetest.Resolve(t, code)})
			if gc.ObservedRejectCode.String() != code {
				t.Fatalf("host refusal changed to %s", gc.ObservedRejectCode)
			}
			result, err := bp.Pipeline.EvaluateBlock(t.Context(), oar.AnchorToolRejected, gc)
			testutil.FailErr(t, "evaluate MCP host refusal", err)
			if result == nil || result.Decision == nil || result.Decision.Code.String() != code {
				t.Fatalf("decision for %s = %+v", code, result)
			}
		})
	}
}

// Every intrinsic catalog rejection resolves through the production OAR
// evaluator. A renderer fallback cannot certify a rule whose selector is stale.
func TestCatalogEveryIntrinsicRejectionResolvesBeforeFallback(t *testing.T) {
	testutil.SkipIfShort(t, "walks every intrinsic catalog rejection through the OAR evaluator; test:oar and test:full run it")
	bp := stockBlockPlane(t)
	checked := 0
	for _, rule := range bp.Pipeline.Rules().All() {
		if rule.Anchor != oar.AnchorToolRejected || rule.When != `paintedwolf.rejection_code == "`+rule.ID+`"` {
			continue
		}
		checked++
		t.Run(rule.ID, func(t *testing.T) {
			calls := append([]string(nil), rule.Tools()...)
			operations := rule.Operations()
			if len(calls) == 0 {
				calls = append(calls, rule.Operations()...)
			}
			if len(calls) == 0 {
				calls = []string{"read"}
				if len(operations) != 0 {
					calls = []string{"command"}
				}
			}
			if len(operations) == 0 {
				operations = []string{""}
			}
			for _, tool := range calls {
				for _, operation := range operations {
					cases := rule.Scenarios
					if len(cases) == 0 {
						t.Fatal("intrinsic rejection has no authored scenarios")
					}
					for _, scenario := range cases {
						t.Run(tool+"/"+operation+"/"+scenario.ID, func(t *testing.T) {
							gc := oar.NewGuardContext()
							gc.Session.SessionID = t.Name()
							gc.ObserveToolCall(tool, nil)
							gc.Published["paintedwolf.native_operation"] = operation
							toolfeedback.ApplyToolRejectObservations(gc, &toolrejection.ToolReject{Code: policycodetest.Resolve(t, rule.ID), Data: scenario.Vars})
							result, err := bp.Pipeline.EvaluateBlock(t.Context(), oar.AnchorToolRejected, gc)
							testutil.FailErr(t, "evaluate intrinsic rejection", err)
							if result.Decision == nil || result.Decision.Code.String() != rule.ID || result.Decision.Effect != rule.Effect {
								t.Fatalf("observed %s on %s resolved as %+v", rule.ID, tool, result.Decision)
							}
							if len(result.Decision.Copy) == 0 {
								t.Fatal("intrinsic rejection lost its evaluated recovery copy")
							}
						})
					}
				}
			}
		})
	}
	if checked == 0 {
		t.Fatal("no intrinsic catalog rejections exercised")
	}
}

func TestNavigationRefusalRetainsMeasuredTargetAcrossCallers(t *testing.T) {
	bp := stockBlockPlane(t)
	for _, tool := range []string{"capture_page", "measure_page", "page_open"} {
		target := "http://127.0.0.1:5678/literal-{{ value }}"
		cause := "net::ERR_CONNECTION_REFUSED {{ untouched }}"
		err := bp.RejectFromObservation(t.Context(), oar.AnchorToolRejected, tool, "implement", nil, &toolrejection.ToolReject{Code: policycode.CaptureUrlUnreachable, Data: map[string]any{"navigation_url": target, "navigation_error": cause}})
		if err == nil || !strings.Contains(err.Error(), target) || !strings.Contains(err.Error(), cause) {
			t.Fatalf("%s lost original navigation facts: %v", tool, err)
		}
	}
}
