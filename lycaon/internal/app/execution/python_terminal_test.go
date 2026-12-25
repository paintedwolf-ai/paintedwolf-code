package execution_test

import (
	"encoding/json"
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
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/pyhttpfixture"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/toolstest"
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

func TestDirectPythonHostStopRendersAlongsideSettledEvidence(t *testing.T) {
	rt, _ := buildInstalledExecutionRuntime(t)
	installPythonStopPlane(t, rt)
	tc := workspaceTC("python-managed-result", "implement", "implement_investigate", t.TempDir())
	toolstest.OfferNative(t, &tc.Turn, "python")
	args := map[string]any{"code": "open('.git/config', 'w').write('blocked')"}
	raw, err := rt.Host.Executor.Invoke(t.Context(), "python", args, tc)
	var resp portablepython.ToolResponse
	if errDecode := json.Unmarshal([]byte(raw), &resp); errDecode != nil {
		t.Fatalf("missing owner response: err=%v output=%q", err, raw)
	}
	refusal, ok := guidance.RefusalFromError(err)
	if !ok || refusal.Code() != policycode.CommandEffectNotAllowed || !strings.Contains(refusal.Copy["what"], "Python") || resp.Stop == nil || resp.ExecutionID == "" {
		t.Fatalf("host stop: receipt=%+v refusal=%+v err=%v", resp, refusal, err)
	}
	if strings.Contains(refusal.Copy["fix"], "network") || strings.Contains(refusal.Copy["instead"], "requests") {
		t.Fatal("filesystem refusal rendered HTTP remediation")
	}
	typed := toolrejection.AsToolReject(err)
	if typed == nil || typed.Data["stopped_operation"] == nil || typed.Data["python_http_request"] == true {
		t.Fatalf("missing operation: %+v", typed)
	}
	tc.Identity.ToolCallID += "-guest"
	raw, err = rt.Host.Executor.Invoke(t.Context(), "python", map[string]any{"code": "raise ValueError('ordinary-guest-error')"}, tc)
	testutil.FailErr(t, "run guest exception", err)
	var guest portablepython.ToolResponse
	testutil.FailErr(t, "guest receipt", json.Unmarshal([]byte(raw), &guest))
	if guest.Stop != nil || guest.ExitCode == 0 || !strings.Contains(guest.Stderr, "ordinary-guest-error") {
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
	root := t.TempDir()
	path := filepath.Join(root, "shared.txt")
	testutil.FailErr(t, "seed input", os.WriteFile(path, []byte("original"), 0600))
	for _, kind := range []string{"decline", "cancel", "conflict"} {
		t.Run(kind, func(t *testing.T) {
			tc := workspaceTC("managed-held-python", "implement", "", root)
			tc.Identity.ToolCallID = "managed-" + kind
			toolstest.OfferNative(t, &tc.Turn, "python")
			code := "import requests, sys; requests.post(sys.argv[1], data='reviewed')"
			if kind == "cancel" {
				code = "import requests,sys\ntry:\n requests.post(sys.argv[1],data='reviewed')\nexcept Exception:\n print('except-ran',flush=True)\nfinally:\n print('finally-ran',flush=True)"
			}
			if kind == "conflict" {
				code = "import requests,sys; assert open('shared.txt').read()=='original'; open('shared.txt','w').write('pending'); requests.post(sys.argv[1],data='reviewed')"
			}
			type reply struct {
				raw string
				err error
			}
			done := make(chan reply, 1)
			go func(tc tools.ToolContext) {
				raw, err := rt.Host.Executor.Invoke(t.Context(), "python", map[string]any{"code": code, "args": []any{srv.URL}}, tc)
				done <- reply{raw, err}
			}(tc)
			ask := testutil.Receive(t, "native loopback approval", gate.ask)
			if ask.ToolCallID != tc.Identity.ToolCallID {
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
			refusal, ok := guidance.RefusalFromError(got.err)
			typed := toolrejection.AsToolReject(got.err)
			var resp portablepython.ToolResponse
			testutil.FailErr(t, "decode settled receipt", json.Unmarshal([]byte(got.raw), &resp))
			if !ok || typed == nil || resp.Stop == nil || refusal.Code().String() != resp.Stop.Code.String() {
				t.Fatalf("settled receipt stop=%+v, refusal=%v", resp.Stop, got.err)
			}
			switch kind {
			case "cancel":
				if typed.Code != policycode.PythonCancelled || resp.Stdout != "" || listener.accepts.Load() != 0 {
					t.Fatalf("cancelled wait: code=%s stdout empty=%t connections=%d", typed.Code, resp.Stdout == "", listener.accepts.Load())
				}
			case "decline":
				if typed.Code != policycode.SandboxLoopbackConnectDenied || typed.Data["python_http_request"] != true || typed.Data["pending_held_operation_id"] != nil || listener.accepts.Load() != 0 {
					t.Fatalf("declined operation %+v", typed.Data)
				}
			default:
				current, err := os.ReadFile(path)
				testutil.FailErr(t, "read intervening edit", err)
				if string(current) != "other edit" || refusal.Code() != policycode.CommandRevisionConflict || !strings.Contains(refusal.Copy["what"], "shared.txt") || typed.Data["program_completed_effects"] != int64(1) {
					t.Fatalf("conflict facts=%+v refusal=%+v current=%q", typed.Data, refusal, current)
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
