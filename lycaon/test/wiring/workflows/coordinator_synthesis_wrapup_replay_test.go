package workflows

import (
	"context"
	"encoding/json"
	"encoding/xml"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/coordinator/guard"
	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/inspector"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/verification"
	"github.com/lycaon/lycaon/internal/session/workeroutcomes"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
	dealfinder "github.com/lycaon/lycaon/test/wiring/fixtures/synthesis_wrapup_deal_finder"
)

type resolvedWrapupCase struct {
	sess    *api.Session
	profile surface.TurnProfile
	reqCtx  context.Context
}

// Wrapup routing and tool availability follow structured state derived from
// real verification evidence, resolved turn profiles, and compiled tool plans.
func TestCoordinatorSynthesisWrapupReplay(t *testing.T) {
	fix := dealfinder.Load(t)
	if fix.SessionID == "" {
		t.Fatal("fixture missing session_id")
	}
	if len(fix.Surface) == 0 || len(fix.GuardCases) == 0 {
		t.Fatalf("fixture has %d surface cases and %d guard cases; both must be non-empty", len(fix.Surface), len(fix.GuardCases))
	}
	refusals := 0
	for _, tc := range fix.GuardCases {
		if tc.WantCode != "" {
			refusals++
		}
	}
	if refusals == 0 {
		t.Fatal("fixture has no guard case that expects a refusal")
	}

	h := wiring.BuildForTest(t)
	h.Sessions.Manager.SetDataDir(t.TempDir())
	h.Sessions.Manager.Verification.SetEvidenceStore(inspector.NewJSONLStore(inspector.DefaultEvidenceDir))
	h.Sessions.Manager.Verification.SetRevisionSource(func(_ context.Context, root string) (string, string) {
		return invocation.SourceRevisionForRoot(root)
	})

	ctx := context.Background()
	resolvedBySurface := make(map[string]resolvedWrapupCase, len(fix.Surface))
	resolvedByCase := make(map[string]resolvedWrapupCase, len(fix.Surface))

	for _, tc := range fix.Surface {
		t.Run("surface/"+tc.Name, func(t *testing.T) {
			dir := t.TempDir()
			sess, err := h.CreateHarnessSession(t, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, dir)
			testutil.FailErr(t, "create session", err)

			history := stampedHistory(tc.History, time.Now().UTC().Add(-time.Minute))
			if run, ok := verifierRunFromHistory(t, history); ok {
				run.SourceRevision, run.SourceRootDigest = invocation.SourceRevisionForRoot(sess.WorkspacePath)
				h.Sessions.Manager.Verification.RecordSourceRunEvidence(ctx, sess.ID, sess, verification.ProducerVerify, run)
			}

			verifyPassed, verifyRepair, verifyUnverified, gateErr := h.Sessions.Manager.Verification.GateState(ctx, sess, history)
			testutil.FailErr(t, "verification gate state", gateErr)
			if verifyPassed != tc.WantVerifyPassed {
				t.Fatalf("derived verifyPassed = %v, want %v", verifyPassed, tc.WantVerifyPassed)
			}
			if verifyRepair != tc.WantVerifyFailed {
				t.Fatalf("derived verifyRepair = %v, want %v", verifyRepair, tc.WantVerifyFailed)
			}

			state := surface.ImplementSessionState{
				WorkersInFlight:   tc.State.WorkersInFlight,
				PendingOverlayIDs: tc.State.PendingOverlayIDs,
				BatchPhase:        tc.State.BatchPhase,
				WrapupGatesLoaded: true,
				VerifyUnverified:  verifyUnverified,
			}
			state.BatchReadyForSynthesis = workeroutcomes.BatchReadyForSynthesis(state, history, tc.Progress, true, verifyPassed || verifyUnverified)
			state.OpenRepairSinceUserIntent = workeroutcomes.OpenRepairSinceUserIntent(history, verifyRepair)

			if state.BatchReadyForSynthesis != tc.WantBatchReady {
				t.Fatalf("BatchReadyForSynthesis = %v want %v", state.BatchReadyForSynthesis, tc.WantBatchReady)
			}
			if state.OpenRepairSinceUserIntent != tc.WantOpenRepair {
				t.Fatalf("OpenRepairSinceUserIntent = %v want %v", state.OpenRepairSinceUserIntent, tc.WantOpenRepair)
			}

			profile := surface.ResolveTurnProfile(
				api.CoordinatorRunContext{WorkflowID: "implement", CurrentPhase: "work"},
				sess,
				wiring.RoutingTurnHistory(history, tc.UserPrompt),
				state,
			)
			if profile.SurfaceID != tc.WantSurface {
				t.Fatalf("surface = %q want %q", profile.SurfaceID, tc.WantSurface)
			}

			plan, err := surface.CompileToolPlan(profile, 1)
			testutil.FailErr(t, "CompileToolPlan", err)
			reqCtx := toolreach.WithRequest(ctx, toolreach.Freeze(plan.ImmediateNames(), plan))
			resolved := resolvedWrapupCase{sess: sess, profile: profile, reqCtx: reqCtx}
			resolvedByCase[tc.Name] = resolved
			if _, exists := resolvedBySurface[profile.SurfaceID]; !exists {
				resolvedBySurface[profile.SurfaceID] = resolved
			}
		})
	}

	// Verify fixture guard cases using resolved profiles and compiled offered tool sets.
	for _, tc := range fix.GuardCases {
		t.Run("guard/"+tc.Name, func(t *testing.T) {
			resolved, ok := resolvedBySurface[tc.Surface]
			if !ok {
				t.Fatalf("no resolved surface case produced %q", tc.Surface)
			}
			actualOffered := tools.ToolOffered(resolved.reqCtx, tc.Tool)
			if actualOffered != tc.ToolOffered {
				t.Fatalf("surface %q ToolOffered(%q) = %v, fixture expects %v", resolved.profile.SurfaceID, tc.Tool, actualOffered, tc.ToolOffered)
			}

			refusal, blocked := evalWrapupPreInvoke(t, h, resolved, tc.Tool)
			if tc.WantCode == "" {
				if blocked || refusal != nil {
					t.Fatalf("expected %q to be allowed on %q, got blocked=%v refusal=%v", tc.Tool, resolved.profile.SurfaceID, blocked, refusal)
				}
				return
			}
			if !blocked || refusal == nil {
				t.Fatalf("expected %q to be refused on %q with %q, got blocked=%v refusal=%v", tc.Tool, resolved.profile.SurfaceID, tc.WantCode, blocked, refusal)
			}
			if got := refusal.Code().String(); got != tc.WantCode {
				t.Fatalf("refusal code = %q, want %q", got, tc.WantCode)
			}
		})
	}

	// Contrast allowed vs refused tools across failed-verification (investigate)
	// and passed-verification (synthesis) resolved profiles.
	t.Run("guard/contrasting_allowed_and_refused_across_verification_outcomes", func(t *testing.T) {
		synth, ok := resolvedByCase["all_gates_pass"]
		if !ok {
			t.Fatal("missing resolved all_gates_pass case")
		}
		if !tools.ToolOffered(synth.reqCtx, "update_progress") {
			t.Fatalf("expected update_progress to be offered on %q", synth.profile.SurfaceID)
		}
		if refusal, blocked := evalWrapupPreInvoke(t, h, synth, "update_progress"); blocked || refusal != nil {
			t.Fatalf("offered synthesis tool update_progress was blocked: blocked=%v refusal=%v", blocked, refusal)
		}
		if refusal, blocked := evalWrapupPreInvoke(t, h, synth, "edit"); !blocked || refusal == nil || refusal.Code() != policycode.CoordinatorSynthesisWrapupOnly {
			t.Fatalf("unoffered synthesis tool edit: blocked=%v refusal=%v, want %s", blocked, refusal, policycode.CoordinatorSynthesisWrapupOnly)
		}

		failedVerify, ok := resolvedByCase["post_verifier_fail"]
		if !ok {
			t.Fatal("missing resolved post_verifier_fail case")
		}
		if !tools.ToolOffered(failedVerify.reqCtx, "update_progress") {
			t.Fatalf("expected update_progress to be offered on %q", failedVerify.profile.SurfaceID)
		}
		if refusal, blocked := evalWrapupPreInvoke(t, h, failedVerify, "update_progress"); blocked || refusal != nil {
			t.Fatalf("offered failed-verification tool update_progress was blocked on %q: blocked=%v refusal=%v", failedVerify.profile.SurfaceID, blocked, refusal)
		}
		if refusal, blocked := evalWrapupPreInvoke(t, h, failedVerify, "edit"); blocked || refusal != nil {
			t.Fatalf("failed-verification surface %q unexpectedly blocked edit: blocked=%v refusal=%v", failedVerify.profile.SurfaceID, blocked, refusal)
		}
	})
}

func evalWrapupPreInvoke(t *testing.T, h *wiring.Harness, resolved resolvedWrapupCase, toolName string) (*guidance.Refusal, bool) {
	t.Helper()
	refusal, blocked, err := h.Sessions.Manager.ToolPolicy.Block(
		resolved.reqCtx,
		oar.AnchorCoordinatorPreInvoke,
		resolved.sess,
		toolName,
		map[string]any{},
		func(gc *oar.GuardContext) error {
			guard.ObserveCoordinatorSynthesisWrapupTool(
				resolved.profile.SurfaceID,
				toolName,
				tools.ToolOffered(resolved.reqCtx, toolName),
				gc,
			)
			return nil
		},
	)
	testutil.FailErr(t, "ToolPolicy.Block", err)
	return refusal, blocked
}

func stampedHistory(src []api.Message, userIntentAt time.Time) []api.Message {
	out := make([]api.Message, len(src))
	copy(out, src)
	for i := range out {
		if out[i].CreatedAt.IsZero() {
			out[i].CreatedAt = userIntentAt.Add(time.Duration(i) * time.Second)
		}
	}
	return out
}

// verifierRunFromHistory extracts the recorded verifier run from a command-verifier
// completion envelope in history so GateState evaluates real persisted evidence.
func verifierRunFromHistory(t *testing.T, history []api.Message) (tools.SourceRunCapture, bool) {
	t.Helper()
	type taskXML struct {
		AgentType  string `xml:"agent_type,attr"`
		ReportJSON string `xml:"report_json"`
	}
	type reportPayload struct {
		VerifyResult *struct {
			Passed   bool `json:"passed"`
			ExitCode int  `json:"exit_code"`
		} `json:"verify_result"`
	}
	for i := len(history) - 1; i >= 0; i-- {
		msg := history[i]
		if msg.WorkerSummary == nil || !strings.Contains(msg.Content, "<task") {
			continue
		}
		var doc taskXML
		if err := xml.Unmarshal([]byte(msg.Content), &doc); err != nil {
			t.Fatalf("parse worker task XML: %v", err)
		}
		if doc.AgentType != "command-verifier" || strings.TrimSpace(doc.ReportJSON) == "" {
			continue
		}
		var payload reportPayload
		if err := json.Unmarshal([]byte(doc.ReportJSON), &payload); err != nil {
			t.Fatalf("parse verifier report_json: %v", err)
		}
		if payload.VerifyResult == nil {
			continue
		}
		verdict := api.SourceVerdictFailed
		if payload.VerifyResult.Passed {
			verdict = api.SourceVerdictPassed
		}
		return tools.SourceRunCapture{
			CheckID:  "verifier-replay-1",
			Command:  "pytest",
			ExitCode: payload.VerifyResult.ExitCode,
			Verdict:  verdict,
			IsCheck:  true,
			Cwd:      ".",
		}, true
	}
	return tools.SourceRunCapture{}, false
}
