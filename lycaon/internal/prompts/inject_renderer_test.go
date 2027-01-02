package prompts_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/packboard"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestInjectRenderer_RejectsPathEscape(t *testing.T) {
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	renderer := prompts.NewInjectRenderer(engine)
	_, err := renderer.Render(context.Background(), "../agents/coordinator", nil)
	if err == nil || !strings.Contains(err.Error(), "invalid inject ref") {
		t.Fatalf("err = %v", err)
	}
}

func TestInjectRenderer_RenderBoardOrientationStub(t *testing.T) {
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	renderer := prompts.NewInjectRenderer(engine)
	reader, err := prompts.DeclaredReader(nil, prompts.CoordinatorProfileID)
	testutil.FailErr(t, "DeclaredReader coordinator", err)
	if _, err := renderer.Render(context.Background(), "board-orientation", nil); err == nil {
		t.Fatal("renderer.Render accepted reader-conditioned board-orientation without Reader")
	}
	vars := map[string]any{
		"pack_sentinel":       packboard.PackBoardSentinel,
		"now_line":            "Now: 2026-05-31 12:00 UTC",
		"include_scan_legend": true,
		"lines": []map[string]any{
			{"text": "Recon: go"},
		},
	}
	out, err := renderer.RenderWithReader(context.Background(), reader, "board-orientation", vars)
	testutil.FailErr(t, "renderer.RenderWithReader failed", err)
	if !strings.Contains(out, "<!-- lycaon-board-orientation:v1 -->") {
		t.Fatalf("missing board sentinel in:\n%s", out)
	}
	if !strings.Contains(out, "pack-board:v1") {
		t.Fatalf("missing heading or pack-board envelope:\n%s", out)
	}
	vars["include_scan_legend"] = false
	bare, err := renderer.RenderWithReader(context.Background(), reader, "board-orientation", vars)
	testutil.FailErr(t, "renderer.RenderWithReader without the legend failed", err)
	if bare == out {
		t.Fatalf("the scan legend adds nothing:\n%s", out)
	}
}

func TestInjectRenderer_RenderWorkerTaskAssignmentStub(t *testing.T) {
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	renderer := prompts.NewInjectRenderer(engine)
	reader, err := prompts.DeclaredReader(nil, "implement")
	testutil.FailErr(t, "DeclaredReader implement", err)
	if _, err := renderer.Render(context.Background(), "worker-task-assignment", nil); err == nil {
		t.Fatal("renderer.Render accepted capability-bearing worker-task-assignment without Reader")
	}
	out, err := renderer.RenderWithReader(context.Background(), reader, "worker-task-assignment", map[string]any{
		"user_task":   "Fix auth",
		"agent_type":  "implementer",
		"leg_brief":   "Implement login fix",
		"scope_mode":  "write",
		"scope_paths": []string{"internal/auth/**"},
	})
	testutil.FailErr(t, "renderer.RenderWithReader failed", err)
	if !strings.Contains(out, "<!-- lycaon-worker-task-assignment:v1 -->") {
		t.Fatalf("missing worker-task-assignment sentinel in:\n%s", out)
	}
	if !strings.Contains(out, "internal/auth/**") {
		t.Fatalf("missing assignment copy in:\n%s", out)
	}
}

func TestInjectRenderer_RenderWorkerLegStub(t *testing.T) {
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	renderer := prompts.NewInjectRenderer(engine)
	reader, err := prompts.DeclaredReader(nil, "implement")
	testutil.FailErr(t, "DeclaredReader implement", err)
	if _, err := renderer.Render(context.Background(), "worker-leg", nil); err == nil {
		t.Fatal("renderer.Render accepted capability-bearing worker-leg without Reader")
	}
	out, err := renderer.RenderWithReader(context.Background(), reader, "worker-leg", map[string]any{
		"leg_id":      "leg-1",
		"workflow_id": "wf-1",
		"phase":       "implement",
		"checklist": []map[string]any{
			{"index": 1, "text": "run tests"},
		},
	})
	testutil.FailErr(t, "renderer.RenderWithReader failed", err)
	if !strings.Contains(out, "<!-- lycaon-worker-leg:v1 -->") {
		t.Fatalf("missing worker sentinel in:\n%s", out)
	}
	if !strings.Contains(out, "leg-1") {
		t.Fatal("missing leg_id")
	}
	structuralOut, err := renderer.Render(context.Background(), "view-context", map[string]any{
		"folder": "internal/auth",
	})
	testutil.FailErr(t, "renderer.Render structural view-context", err)
	if !strings.Contains(structuralOut, "internal/auth") {
		t.Fatalf("structural view-context missing folder:\n%s", structuralOut)
	}
}

func TestInjectRenderer_MissingTemplateFailClosed(t *testing.T) {
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})
	renderer := prompts.NewInjectRenderer(engine)

	// Render rejects non-structural refs at the allowlist gate before reaching RenderInject.
	_, err := renderer.Render(context.Background(), "missing-inject", nil)
	if err == nil || !strings.Contains(err.Error(), "not an allowlisted structural fragment") {
		t.Fatalf("Render(missing-inject) err = %v, want structural allowlist rejection", err)
	}

	// RenderWithReader reaches FileTemplateEngine.RenderInject and fails closed when the template is absent.
	reader, err := prompts.DeclaredReader(nil, prompts.CoordinatorProfileID)
	testutil.FailErr(t, "DeclaredReader coordinator", err)
	const ref = "custom-missing-inject"
	_, err = renderer.RenderWithReader(context.Background(), reader, ref, nil)
	if err == nil {
		t.Fatalf("RenderWithReader(%q) succeeded, want missing template error", ref)
	}
	if strings.Contains(err.Error(), "not an allowlisted structural fragment") {
		t.Fatalf("RenderWithReader(%q) failed at structural allowlist instead of RenderInject: %v", ref, err)
	}
	if !strings.Contains(err.Error(), "inject/"+ref+".md") {
		t.Fatalf("RenderWithReader(%q) err = %v, want missing template path inject/%s.md", ref, err, ref)
	}

	// Staging the exact same ref in an overlay lets RenderWithReader succeed through RenderInject.
	overlayDir := t.TempDir()
	injectDir := filepath.Join(overlayDir, "inject")
	testutil.FailErr(t, "mkdir inject overlay", os.MkdirAll(injectDir, 0o755))
	testutil.FailErr(t, "write inject overlay", os.WriteFile(
		filepath.Join(injectDir, ref+".md"),
		[]byte("custom inject {{ label }}"),
		0o600,
	))
	overlayRenderer := prompts.NewInjectRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{
		ProjectActive: overlayDir,
	}))
	out, err := overlayRenderer.RenderWithReader(context.Background(), reader, ref, map[string]any{"label": "rendered"})
	testutil.FailErr(t, "RenderWithReader staged overlay", err)
	if strings.TrimSpace(out) != "custom inject rendered" {
		t.Fatalf("overlay RenderWithReader(%q) = %q, want %q", ref, out, "custom inject rendered")
	}
}
