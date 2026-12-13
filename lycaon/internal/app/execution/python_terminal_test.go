package execution_test

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/app/execution"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/httpaction"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/pycommandfixture"
	"github.com/lycaon/lycaon/internal/testutil/pyhttpfixture"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

func installPythonStopPlane(t *testing.T, rt execution.Runtime) {
	t.Helper()
	loader, err := oar.NewLoader(filepath.Join("..", "..", "..", "..", "schemas"))
	testutil.FailErr(t, "load OAR schemas", err)
	rules, err := loader.LoadEffectivePolicy()
	testutil.FailErr(t, "load stock OAR policy", err)
	pipeline := oar.NewGuardPipeline(rules, loader, oar.NewCounterStore())
	pipeline.EnableAnchor(oar.AnchorToolRejected)
	hints, err := guidance.LoadHintConfigStock()
	testutil.FailErr(t, "load hints", err)
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	rt.Host.Executor.Rejections.SetBlockPlane(&toolfeedback.BlockPlane{Pipeline: pipeline, Renderer: oar.NewRenderer(guidance.NewStaticRejectFormatter(hints), nil)})
}

func runPythonTerminal(t *testing.T, rt execution.Runtime, fixture *programtest.Fixture, code string, callID *string) (string, error) {
	t.Helper()
	args := map[string]any{"command": pythonInput(code), "python_runtime": "bundled"}
	return fixture.Invoke(t, t.Context(), "command", args, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		tc.Identity.Agent = "implement"
		tc.Effects.Out = &tools.ToolInvocationOut{}
		tc.Turn.TurnOfferedToolNames = []string{"command"}
		tc.Files.FileChangeReview = func(context.Context, []tools.FileChange) error { return nil }
		if callID != nil {
			*callID = tc.Identity.ToolCallID
		}
		return rt.Host.Executor.Invoke(ctx, "command", args, tc)
	})
}

func requirePythonStop(t *testing.T, fixture *programtest.Fixture, raw string) command.ProgramOutcome {
	t.Helper()
	var outcome command.ProgramOutcome
	testutil.FailErr(t, "decode stopped command", json.Unmarshal([]byte(raw), &outcome))
	if outcome.State != "rejected" || outcome.Refusal == nil || outcome.Refusal.Code != outcome.StopCode || len(outcome.PythonRuntimes) != 1 {
		t.Fatalf("lost terminal decision: %+v", outcome)
	}
	stage := outcome.PythonRuntimes[0]
	if stage.StopCode != outcome.StopCode || stage.ExecutionID == "" || outcome.Refusal.Details["execution_id"] != stage.StageExecutionID || stage.ReceiptID == "" || outcome.Refusal.Details["receipt_id"] != stage.ReceiptID {
		t.Fatalf("lost stage receipt: %+v", outcome)
	}
	receipt, _, err := pythonevidence.NewSQLReceiptStore(fixture.Database).LoadPythonReceipt(t.Context(), stage.ReceiptID)
	testutil.FailErr(t, "load stopped receipt", err)
	if stage.StageExecutionID == "" || receipt.CallID != stage.StageExecutionID || receipt.ExecutionID != stage.ExecutionID || receipt.SessionID != fixture.Session || receipt.CleanCompletion {
		t.Fatalf("mismatched receipt: %+v", receipt)
	}
	return outcome
}

func TestBundledPythonHostStopRendersAlongsideSettledEvidence(t *testing.T) {
	rt, _ := buildInstalledExecutionRuntime(t)
	installPythonStopPlane(t, rt)
	fixture := pycommandfixture.Bind(t, rt.Host.Commands, "")
	rt.Host.Commands.PortablePython().SetReceiptStore(pythonevidence.NewSQLReceiptStore(fixture.Database))
	raw, err := runPythonTerminal(t, rt, fixture, "open('.git/config', 'w').write('blocked')", nil)
	testutil.FailErr(t, "execute blocked guest", err)
	stopped := requirePythonStop(t, fixture, raw)
	if stopped.StopCode != "COMMAND_EFFECT_NOT_ALLOWED" || stopped.Refusal.Details["stopped_operation"] != "open" || stopped.Refusal.Details["python_http_request"] != false {
		t.Fatalf("filesystem refusal: %+v", stopped.Refusal)
	}
	raw, err = runPythonTerminal(t, rt, fixture, "raise ValueError('ordinary-guest-error')", nil)
	testutil.FailErr(t, "run guest exception", err)
	var guest command.ProgramOutcome
	testutil.FailErr(t, "guest receipt", json.Unmarshal([]byte(raw), &guest))
	if guest.Refusal != nil || guest.Status == 0 || !strings.Contains(guest.Stderr, "ordinary-guest-error") {
		t.Fatalf("guest receipt %+v", guest)
	}
}

func TestManagedPythonHeldDeclineAndStalePublication(t *testing.T) {
	rt, _ := buildQualificationRuntime(t, t.TempDir())
	svc := rt.Host.Commands.PortablePython()
	defer svc.Close(t.Context())
	// Admit the outer tool with the stock profile. The native owner reviews
	// the exact listener when the script reaches its POST.
	testutil.FailErr(t, "register native HTTP", rt.Host.RegisterHTTP(httpaction.Deps{Boundary: rt.Host.Boundary}))
	installPythonStopPlane(t, rt)
	srv, listener := newCountingTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	svc.SetDefaultTLS(pyhttpfixture.Authority(t, srv).TLS)
	fixture := pycommandfixture.Bind(t, rt.Host.Commands, "")
	rt.Host.Commands.PortablePython().SetReceiptStore(pythonevidence.NewSQLReceiptStore(fixture.Database))
	root := fixture.Dir
	path := filepath.Join(root, "shared.txt")
	testutil.FailErr(t, "seed input", os.WriteFile(path, []byte("original"), 0600))
	for _, kind := range []string{"decline", "cancel", "conflict"} {
		t.Run(kind, func(t *testing.T) {
			var callID string
			code := "import requests; requests.post(url, data='reviewed')"
			if kind == "cancel" {
				code = "import requests\ntry:\n requests.post(url,data='reviewed')\nexcept Exception:\n print('except-ran',flush=True)\nfinally:\n print('finally-ran',flush=True)"
			}
			if kind == "conflict" {
				code = "import requests; assert open('shared.txt').read()=='original'; open('shared.txt','w').write('pending'); requests.post(url,data='reviewed')"
			}
			var reviewed int
			var connectBeforeReview bool
			var mismatched bool
			gate := heldPythonPort(func(ask tools.LoopbackConnectAsk) (tools.LoopbackConnectResult, error) {
				reviewed++
				mismatched = ask.ToolCallID != callID || callID == ""
				connectBeforeReview = listener.accepts.Load() != 0
				switch kind {
				case "cancel":
					return tools.LoopbackConnectResult{}, context.Canceled
				case "decline":
					return tools.LoopbackConnectResult{Raised: true, Denied: true, DenialCause: isolation.PathDenialUserDeclined}, nil
				default:
					if err := os.WriteFile(path, []byte("other edit"), 0600); err != nil {
						return tools.LoopbackConnectResult{}, err
					}
					return tools.LoopbackConnectResult{Raised: true, Authorized: true, Ports: ask.Ports}, nil
				}
			})
			rt.Host.Executor.Capabilities.SetLoopbackConnectGate(gate)
			raw, err := runPythonTerminal(t, rt, fixture, "url='"+srv.URL+"'\n"+code, &callID)
			testutil.FailErr(t, "execute held guest", err)
			if reviewed != 1 || mismatched || connectBeforeReview {
				t.Fatalf("reviews=%d mismatched call=%t connected before review=%t", reviewed, mismatched, connectBeforeReview)
			}
			resp := requirePythonStop(t, fixture, raw)
			typed := resp.Refusal
			switch kind {
			case "cancel":
				if typed.Code != "PYTHON_CANCELLED" || resp.Stdout != "" || listener.accepts.Load() != 0 {
					t.Fatalf("cancelled wait: code=%s stdout empty=%t connections=%d", typed.Code, resp.Stdout == "", listener.accepts.Load())
				}
			case "decline":
				if typed.Code != "SANDBOX_LOOPBACK_CONNECT_DENIED" || typed.Details["python_http_request"] != true || typed.Details["pending_held_operation_id"] != nil || listener.accepts.Load() != 0 {
					t.Fatalf("declined operation %+v", typed.Details)
				}
			default:
				current, err := os.ReadFile(path)
				testutil.FailErr(t, "read intervening edit", err)
				if string(current) != "other edit" || typed.Code != "COMMAND_REVISION_CONFLICT" || typed.Details["path"] != "shared.txt" || typed.Details["prior_completed_effects"] != float64(1) {
					t.Fatalf("conflict facts=%+v refusal=%+v current=%q", typed.Details, typed, current)
				}
			}
		})
	}
}

type heldPythonPort func(tools.LoopbackConnectAsk) (tools.LoopbackConnectResult, error)

func (g heldPythonPort) Await(_ context.Context, ask tools.LoopbackConnectAsk) (tools.LoopbackConnectResult, error) {
	return g(ask)
}
func (heldPythonPort) SessionLoopbackGrant(context.Context, string, string) (bool, []uint16) {
	return false, nil
}
