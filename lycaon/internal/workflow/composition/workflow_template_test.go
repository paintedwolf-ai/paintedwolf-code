package composition_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	workflowcomposition "github.com/lycaon/lycaon/internal/workflow/composition"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
)

func TestWorkflowTemplateExpandPreservesPlaceholdersQuotesAndNewlines(t *testing.T) {
	tmpl := &workflowcomposition.WorkflowTemplate{
		ID: "custom-template",
		Parameters: map[string]workflowcomposition.WorkflowTemplateParameter{
			"workflow_id": {Type: "string", Required: true},
			"version":     {Type: "string", Default: "1.0.0"},
			"question":    {Type: "string", Required: true},
			"description": {Type: "string", Required: true},
		},
		ManifestRaw: `id: ${params.workflow_id}
version: ${params.version}
name: Custom ${params.workflow_id}
description: ${params.description}
trigger: /${params.workflow_id}
request:
  question: ${params.question}
agents:
  - { id: implementer, tools: profile }
phases:
  - id: done
    activity_label: Done
    coordinator_surface: await_user
    surface_template: agents/coordinator-surface-plan.md
    mode_refs: [await-user-input]
    complete_when: orchestration_complete
    terminal: true
`,
	}

	wantQuestion := "Explain ${params.version} with \"quotes\"?\nsecond line: not_a_key"
	wantDesc := "Single 'quote' and \"double\"\n  injected: true"

	out, err := tmpl.Expand(map[string]any{
		"workflow_id": "safe-expand",
		"question":    wantQuestion,
		"description": wantDesc,
	})
	testutil.FailErr(t, "Expand", err)

	manifest, err := workflowdef.ParseManifestYAML(out)
	testutil.FailErr(t, "ParseManifestYAML", err)
	if manifest.ID != "safe-expand" {
		t.Fatalf("manifest.ID = %q, want %q", manifest.ID, "safe-expand")
	}
	if manifest.Version != "1.0.0" {
		t.Fatalf("manifest.Version = %q, want %q", manifest.Version, "1.0.0")
	}
	if manifest.Request == nil || manifest.Request.Question != wantQuestion {
		t.Fatalf("manifest.Request.Question = %q, want %q", manifest.Request.Question, wantQuestion)
	}
	if manifest.Description != wantDesc {
		t.Fatalf("manifest.Description = %q, want %q", manifest.Description, wantDesc)
	}

	unresolved := &workflowcomposition.WorkflowTemplate{
		ID:          "bad-template",
		Parameters:  map[string]workflowcomposition.WorkflowTemplateParameter{},
		ManifestRaw: "id: ${params.missing}\n",
	}
	if _, err := unresolved.Expand(nil); err == nil {
		t.Fatal("expected unresolved template placeholder to be refused")
	}
}
