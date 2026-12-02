package execution_test

import (
	"encoding/json"
	"github.com/lycaon/lycaon/internal/pythonadmission/pyhttpfixture"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/app/execution"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolprofiles"
	"github.com/lycaon/lycaon/internal/toolrejection"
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

func TestDirectPythonHostStopRendersAlongsideSettledEvidence(t *testing.T) {
	rt, _ := buildInstalledExecutionRuntime(t)
	installPythonStopPlane(t, rt)
	tc := workspaceTC("python-managed-result", "implement", "implement_investigate", t.TempDir())
	tc.Turn.TurnOfferedToolNames = []string{"python"}
	args := map[string]any{"code": "open('.git/config', 'w').write('blocked')"}
	raw, err := rt.Host.Executor.Invoke(t.Context(), "python", args, tc)
	var resp portablepython.ToolResponse
	if errDecode := json.Unmarshal([]byte(raw), &resp); errDecode != nil {
		t.Fatalf("missing owner response: err=%v output=%q", err, raw)
	}
	refusal, ok := guidance.RefusalFromError(err)
	if !ok || refusal.Code() != "COMMAND_EFFECT_NOT_ALLOWED" || !strings.Contains(refusal.Copy["what"], "Python") || resp.Stop == nil || resp.ExecutionID == "" {
		t.Fatalf("host stop: receipt=%+v refusal=%+v err=%v", resp, refusal, err)
	}
	typed := toolrejection.AsToolReject(err)
	if typed == nil || typed.Data["stopped_operation"] == nil {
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
	// Admit the outer tool with the stock profile; the Python broker reviews the actual reached HTTP operation.
	rt.Host.Executor = toolexecution.NewExecutor(toolprofiles.NewProfilePolicyEngine(rt.Host.Boundary), rt.Host.Registry, "implement")
	installPythonStopPlane(t, rt)
	srv, listener := newCountingTLSServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusOK) }))
	svc.SetDefaultTLS(pyhttpfixture.Authority(t, srv).TLS)
	root := t.TempDir()
	path := filepath.Join(root, "shared.txt")
	testutil.FailErr(t, "seed input", os.WriteFile(path, []byte("original"), 0600))
	for _, kind := range []string{"decline", "conflict"} {
		t.Run(kind, func(t *testing.T) {
			tc := workspaceTC("managed-held-python", "implement", "", root)
			tc.Identity.ToolCallID = "managed-" + kind
			tc.Turn.TurnOfferedToolNames = []string{"python"}
			code := "import requests, sys; requests.post(sys.argv[1], data='reviewed')"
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
			var pending pythonadmission.ApprovalLease
			testutil.WaitFor(t, "Python asks for reviewed operation", func() bool {
				select {
				case early := <-done:
					t.Fatalf("owner ended before requested hold: %v %s", early.err, early.raw)
				default:
				}
				for _, l := range svc.Broker().Registry().List() {
					if l.CallID == tc.Identity.ToolCallID && l.State == pythonadmission.LeasePending {
						pending = l
						return true
					}
				}
				return false
			})
			if listener.accepts.Load() != 0 {
				t.Fatal("request issued before approval")
			}
			if kind == "decline" {
				testutil.FailErr(t, "decline", svc.Broker().Decline(pending.LeaseID, "declined"))
			} else {
				testutil.FailErr(t, "concurrent source edit", os.WriteFile(path, []byte("other edit"), 0600))
				testutil.FailErr(t, "approve once", svc.Broker().Approve(pending.LeaseID, "approved"))
			}
			got := testutil.Receive(t, "Python settles", done)
			refusal, ok := guidance.RefusalFromError(got.err)
			typed := toolrejection.AsToolReject(got.err)
			var resp portablepython.ToolResponse
			testutil.FailErr(t, "decode settled receipt", json.Unmarshal([]byte(got.raw), &resp))
			if !ok || typed == nil || resp.Stop == nil || refusal.Code() != string(resp.Stop.Code) {
				t.Fatalf("settled receipt stop=%+v, refusal=%v", resp.Stop, got.err)
			}
			if kind == "decline" {
				if typed.Data["approval_lease_id"] != pending.LeaseID || typed.Data["pending_held_operation_id"] != nil || listener.accepts.Load() != 0 {
					t.Fatalf("declined operation %+v", typed.Data)
				}
			} else {
				current, err := os.ReadFile(path)
				testutil.FailErr(t, "read intervening edit", err)
				if string(current) != "other edit" || refusal.Code() != "COMMAND_REVISION_CONFLICT" || !strings.Contains(refusal.Copy["what"], "shared.txt") || typed.Data["prior_completed_effects"] != 1 {
					t.Fatalf("conflict facts=%+v refusal=%+v current=%q", typed.Data, refusal, current)
				}
			}
		})
	}
}
