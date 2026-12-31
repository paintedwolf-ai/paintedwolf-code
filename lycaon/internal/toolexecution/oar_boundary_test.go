package toolexecution_test

import (
	"github.com/lycaon/lycaon/internal/toolfeedback"

	"context"
	"errors"
	"github.com/lycaon/lycaon/internal/toolexecution"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/curationctx"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/platform"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
)

func TestProf10HandlerRulePreventsActualToolExecution(t *testing.T) {
	if err := anchorcatalog.InstallBundled(); err != nil {
		t.Fatalf("install anchor catalogue: %v", err)
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "arbitrary-file.yaml"), []byte("spec_version: '1.0'\nid: STOP\nkind: policy\non: tool.handler\nselector: {}\nrequires_facts: [paintedwolf.principal, paintedwolf.session_posture, paintedwolf.tool_profile]\nwhen: paintedwolf.principal == \"owner\" && paintedwolf.session_posture == \"build\" && paintedwolf.tool_profile == \"implement\"\neffect: block\n"), 0o600); err != nil {
		t.Fatalf("write policy fixture: %v", err)
	}
	loader, err := oar.NewLoader("")
	if err != nil {
		t.Fatalf("create policy loader: %v", err)
	}
	rules, err := loader.LoadDir(extpacks.OnDisk(dir))
	if err != nil {
		t.Fatalf("load handler policy: %v", err)
	}
	pipeline := oar.NewGuardPipeline(rules, loader, nil)
	pipeline.EnableAnchor(oar.AnchorToolPreInvoke)
	pipeline.EnableAnchor(oar.AnchorToolHandler)
	calls := 0
	registry := tools.NewDefaultRegistry()
	if err := registry.Register("read", func(context.Context, map[string]any, tools.ToolContext) (string, error) {
		calls++
		return "unreviewed output", errors.New("handler failed")
	}); err != nil {
		t.Fatalf("register tool handler: %v", err)
	}
	executor := toolexecution.NewExecutor(stubPolicy{decision: &platform.PolicyDecision{Allowed: true}}, registry, "implement")
	executor.Rejections.SetBlockPlane(&toolfeedback.BlockPlane{Pipeline: pipeline})
	ctx := curationctx.WithSession(t.Context(), curationctx.Session{SessionID: "handler-boundary", OwnerPersonID: "owner", Posture: "build"})
	output, err := executor.Invoke(ctx, "read", map[string]any{"path": "foo.go"}, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "handler-boundary",
			Agent: "implement"},
	})
	if err == nil || output != "" || calls != 0 {
		t.Fatalf("output=%q err=%v calls=%d", output, err, calls)
	}
	reject := toolrejection.AsToolReject(err)
	if reject == nil || reject.Code.String() != "STOP" {
		t.Fatalf("expected OAR tool.handler block with code STOP, got err=%v reject=%+v", err, reject)
	}

	// Control: with only tool.pre_invoke enabled (tool.handler disabled), the same
	// tool.handler rule does not fire and the registered handler executes.
	preOnly := oar.NewGuardPipeline(rules, loader, nil)
	preOnly.EnableAnchor(oar.AnchorToolPreInvoke)
	controlExec := toolexecution.NewExecutor(stubPolicy{decision: &platform.PolicyDecision{Allowed: true}}, registry, "implement")
	controlExec.Rejections.SetBlockPlane(&toolfeedback.BlockPlane{Pipeline: preOnly})
	_, ctrlErr := controlExec.Invoke(ctx, "read", map[string]any{"path": "foo.go"}, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "handler-boundary",
			Agent: "implement"},
	})
	if failure := toolrejection.AsToolReject(ctrlErr); calls != 1 || failure == nil || failure.Code != policycode.ToolOwnerFailed {
		t.Fatalf("pre_invoke-only control: calls=%d err=%v, want one call and its owner's failure", calls, ctrlErr)
	}
}
