package contract

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolfeedback"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolrejection"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
	"github.com/lycaon/lycaon/test/contract/internal/oarproducers"
)

type contractNudgeFormatter struct {
	f *guidance.StaticRejectFormatter
}

func (n contractNudgeFormatter) FormatNudge(ctx context.Context, code string, data map[string]any) (string, error) {
	return guidance.FormatCoordinatorNudge(ctx, n.f, code, data)
}

func effectiveOARBlockPlane(t *testing.T) (*oar.RuleSet, *oar.GuardPipeline, *oar.Renderer, *toolfeedback.BlockPlane) {
	t.Helper()
	repoRoot := contractcheck.RepoRoot(t)
	schemaDir := filepath.Join(repoRoot, "schemas")
	contractcheck.FailErr(t, "install anchor catalog", anchorcatalog.InstallBundled())
	contractcheck.FailErr(t, "install OAR engine declaration", oar.InstallEngineDeclarationBundled(schemaDir))

	cfg, err := guidance.LoadHintConfigStock()
	contractcheck.FailErr(t, "load stock hint config", err)
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(engine))
	formatter := guidance.NewStaticRejectFormatter(cfg)

	catalog, err := extpacks.CatalogForConsumers()
	contractcheck.FailErr(t, "resolve effective pack catalog", err)

	loader, err := oar.NewLoader(schemaDir)
	contractcheck.FailErr(t, "new OAR loader", err)
	loader.SetDetectors(oar.HostDetectors(nil))
	rs, err := loader.LoadEffectivePolicyWithCatalog(catalog)
	contractcheck.FailErr(t, "load effective OAR policy", err)

	pipeline := oar.NewGuardPipeline(rs, loader, oar.NewCounterStore())
	pipeline.SetDetectors(oar.HostDetectors(nil))
	for _, anchor := range []string{
		oar.AnchorToolHandler,
		oar.AnchorToolRejected,
		oar.AnchorToolPreInvoke,
		oar.AnchorSessionPreInvoke,
		oar.AnchorCoordinatorPreInvoke,
		oar.AnchorCoordinatorPostTurn,
		oar.AnchorCoordinatorCloseoutCheck,
		oar.AnchorCoordinatorMidTurnNote,
		oar.AnchorToolPost,
		oar.AnchorCredentialAssignment,
		oar.AnchorReferencePublication,
		oar.AnchorWorkerFinalize,
		oar.AnchorWorkerReportCheck,
		oar.AnchorContentInput,
		oar.AnchorContentOutput,
		oar.AnchorContentToolResult,
	} {
		pipeline.EnableAnchor(anchor)
	}
	renderer := oar.NewRenderer(formatter, contractNudgeFormatter{f: formatter})
	return rs, pipeline, renderer, &toolfeedback.BlockPlane{Pipeline: pipeline, Renderer: renderer}
}

func renderCommandOpRefusal(t *testing.T, bp *toolfeedback.BlockPlane, reach *toolreach.Request, need string) *guidance.Refusal {
	t.Helper()
	ctx := t.Context()
	if reach != nil {
		ctx = toolreach.WithRequest(ctx, *reach)
	}
	err := bp.RejectObservation(ctx, need, "coordinator", nil, &toolrejection.ToolReject{
		Code: policycode.ToolCommandOperation,
		Data: map[string]any{"need": need},
	})
	refusal, ok := guidance.RefusalFromError(err)
	if !ok || refusal == nil || refusal.Code() != policycode.ToolCommandOperation {
		t.Fatalf("RejectObservation(%q) = %v, want TOOL_COMMAND_OPERATION refusal", need, err)
	}
	return refusal
}

// nextCallTools lists the tools of the refusal's delivered next-step calls.
func nextCallTools(ref *guidance.Refusal) []string {
	var out []string
	for _, c := range oarproducers.ObserveDeliveredRefusal(ref).NextCalls {
		out = append(out, c.Tool)
	}
	return out
}

func verifyPartialMultiFormAndStepFallback(
	t *testing.T,
	rs *oar.RuleSet,
	bp *toolfeedback.BlockPlane,
	deferredNoLoader *hoststate.TurnAuthority,
) {
	t.Helper()
	ops, opsErr := toolcontract.CommandOperations()
	contractcheck.FailErr(t, "CommandOperations", opsErr)
	var multiOp string
	var allForms []string
	for _, op := range ops {
		if forms, ok := toolcontract.RetiredCommandForms(op); ok && len(forms) >= 2 {
			multiOp, allForms = op, forms
			break
		}
	}
	if multiOp == "" {
		t.Fatal("no multi-form command operation")
	}
	partialReach := toolreach.Offered([]string{"command"}).WithPrograms(func(name string) bool {
		return name == allForms[0]
	}).WithSchemas(map[string]map[string]any{"command": {"properties": map[string]any{"command": map[string]any{"type": "string"}}}})
	for _, c := range oarproducers.ObserveDeliveredRefusal(renderCommandOpRefusal(t, bp, &partialReach, multiOp)).NextCalls {
		if c.Tool != "command" {
			continue
		}
		cmd, _ := c.Args["command"].(string)
		for _, dropped := range allForms[1:] {
			if c.Program == dropped || strings.HasPrefix(cmd, dropped+" ") || cmd == dropped {
				t.Errorf("partial multi-form next call runs unadmitted form %q: %+v", dropped, c)
			}
		}
	}

	rule, ok := rs.Get("TOOL_COMMAND_OPERATION")
	if !ok || rule == nil {
		t.Fatal("TOOL_COMMAND_OPERATION missing from effective ruleset")
	}
	for _, data := range []map[string]any{
		{"need": "edit"},
		{"need": "edit", "command_operation_reachable": true},
	} {
		gc := oar.NewGuardContext()
		gc.Reach = deferredNoLoader.Reach
		gc.ObservationData = data
		if _, observed := data["command_operation_reachable"]; !observed {
			gc.ObserveCommandOperationReach()
		}
		if got := oar.ResolveNextSteps(context.Background(), rule, gc); len(got.Calls) != 0 {
			t.Errorf("unreachable command with %v resolved next calls %+v", data, got.Calls)
		}
	}
}
