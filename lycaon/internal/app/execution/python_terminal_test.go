package execution_test

import (
	"encoding/json"
	"github.com/lycaon/lycaon/internal/pythonevidence"
	"github.com/lycaon/lycaon/internal/testutil/pycommandfixture"
	"github.com/lycaon/lycaon/internal/testutil/pyhttpfixture"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"context"
	"github.com/lycaon/lycaon/internal/app/execution"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/httpaction"
	"github.com/lycaon/lycaon/internal/isolation"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/programtest"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/tools/native/command"

	"github.com/lycaon/lycaon/internal/tools"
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

func runPythonTerminal(t *testing.T, rt execution.Runtime, fixture *programtest.Fixture, code string, callID chan<- string) (string, error) {
	t.Helper()
	args := map[string]any{"command": pythonInput(code), "python_runtime": "bundled"}
	return fixture.Invoke(t, t.Context(), "command", args, func(ctx context.Context, args map[string]any, tc tools.ToolContext) (string, error) {
		tc.Identity.Agent = "implement"
		tc.Turn.TurnOfferedToolNames = []string{"command"}
		tc.Files.FileChangeReview = func(context.Context, []tools.FileChange) error { return nil }
		if callID != nil {
			callID <- tc.Identity.ToolCallID
		}
		return rt.Host.Executor.Invoke(ctx, "command", args, tc)
	})
}

func requirePythonStop(t *testing.T, raw string) command.ProgramOutcome {
	t.Helper()
	var outcome command.ProgramOutcome
	testutil.FailErr(t, "decode stopped command", json.Unmarshal([]byte(raw), &outcome))
	if outcome.Refusal == nil || outcome.Refusal.Code != outcome.StopCode || len(outcome.PythonRuntimes) != 1 {
		t.Fatalf("lost terminal decision: %+v", outcome)
	}
	stage := outcome.PythonRuntimes[0]
	if stage.StopCode != outcome.StopCode || stage.ExecutionID == "" || outcome.Refusal.Details["execution_id"] != stage.ExecutionID || stage.ReceiptID == "" || outcome.Refusal.Details["receipt_id"] != stage.ReceiptID {
		t.Fatalf("lost stage receipt: %+v", outcome)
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
	stopped := requirePythonStop(t, raw)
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
	gate := &heldPythonPort{ask: make(chan tools.LoopbackConnectAsk), answer: make(chan bool), cancel: make(chan struct{})}
	rt.Host.Executor.Capabilities.SetLoopbackConnectGate(gate)
	testutil.FailErr(t, "register native HTTP", rt.Host.RegisterHTTP(httpaction.Deps{Boundary: rt.Host.Boundary}))
	rt.Host.Executor = toolexecution.NewExecutor(toolprofiles.NewProfilePolicyEngine(rt.Host.Boundary), rt.Host.Registry, "implement")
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
			callID := make(chan string, 1)
			code := "import requests; requests.post(url, data='reviewed')"
			if kind == "cancel" {
				code = "import requests\ntry:\n requests.post(url,data='reviewed')\nexcept Exception:\n print('except-ran',flush=True)\nfinally:\n print('finally-ran',flush=True)"
			}
			if kind == "conflict" {
				code = "import requests; assert open('shared.txt').read()=='original'; open('shared.txt','w').write('pending'); requests.post(url,data='reviewed')"
			}
			type reply struct {
				raw string
				err error
			}
			done := make(chan reply, 1)
			go func() {
				raw, err := runPythonTerminal(t, rt, fixture, "url='"+srv.URL+"'\n"+code, callID)
				done <- reply{raw, err}
			}()
			ask := testutil.Receive(t, "native loopback approval", gate.ask)
			if ask.ToolCallID != testutil.Receive(t, "parent call identity", callID) {
				t.Fatal("approval belongs to a different request")
			}
			if listener.accepts.Load() != 0 {
				t.Fatal("request issued before approval")
			}
			switch kind {
			case "cancel":
				gate.cancel <- struct{}{}
			case "decline":
				gate.answer <- false
			default:
				testutil.FailErr(t, "concurrent source edit", os.WriteFile(path, []byte("other edit"), 0600))
				gate.answer <- true
			}
			got := testutil.Receive(t, "Python settles", done)
			testutil.FailErr(t, "execute held guest", got.err)
			resp := requirePythonStop(t, got.raw)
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

type heldPythonPort struct {
	ask    chan tools.LoopbackConnectAsk
	answer chan bool
	cancel chan struct{}
}

func (g *heldPythonPort) Await(ctx context.Context, ask tools.LoopbackConnectAsk) (tools.LoopbackConnectResult, error) {
	select {
	case g.ask <- ask:
	case <-ctx.Done():
		return tools.LoopbackConnectResult{}, ctx.Err()
	}
	select {
	case <-g.cancel:
		return tools.LoopbackConnectResult{}, context.Canceled
	case ok := <-g.answer:
		if !ok {
			return tools.LoopbackConnectResult{Raised: true, Denied: true, DenialCause: isolation.PathDenialUserDeclined}, nil
		}
		return tools.LoopbackConnectResult{Raised: true, Authorized: true, Ports: ask.Ports}, nil
	case <-ctx.Done():
		return tools.LoopbackConnectResult{}, ctx.Err()
	}
}

func (*heldPythonPort) SessionLoopbackGrant(context.Context, string, string) (bool, []uint16) {
	return false, nil
}
