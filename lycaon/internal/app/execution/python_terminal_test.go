package execution_test

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/app/execution"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolrejection"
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
	args := map[string]any{"code": "import requests; requests.post('http://127.0.0.1:1/denied',data='x')"}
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
