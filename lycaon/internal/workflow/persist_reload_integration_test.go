//go:build integration

package workflow

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	workflowcatalog "github.com/lycaon/lycaon/internal/workflow/catalog"
	workflowcomposition "github.com/lycaon/lycaon/internal/workflow/composition"
	workflowdef "github.com/lycaon/lycaon/internal/workflow/definition"
	workflowdrafts "github.com/lycaon/lycaon/internal/workflow/drafts"
	"github.com/lycaon/lycaon/pkg/api"
	"gopkg.in/yaml.v3"
)

func TestPersistReloadIntegration(t *testing.T) {
	sessionID := "sess-reload"
	p, store := testPersister(t, sessionID)
	projectDir := t.TempDir()
	manifest := `id: hotfix
version: 1.0.0
extends: plan@1.0.0
initial_posture: spec
agents:
  - { id: plan-writer, tools: profile }
  - { id: implementer, tools: profile }
phases:
  - id: research
    activity_label: Test phase
    next: build
  - id: build
    activity_label: Test phase
    on_enter:
      set_posture: build
    complete_when: gates_satisfied
    gates:
      - delegation_closeout_complete
      - evidence_passed:verify
`
	if err := store.Upsert(context.Background(), sessionID, []byte(manifest), workflowdrafts.Coordinator, nil); err != nil {
		testutil.FailErr(t, "store.Upsert failed", err)
	}
	if _, err := p.Persist(context.Background(), workflowcomposition.PersistRequest{
		SessionID:  sessionID,
		ProjectDir: projectDir,
		WorkflowID: "hotfix",
		Version:    "1.0.0",
		Confirm:    true,
		Trigger:    "/hotfix-reload",
	}); err != nil {
		testutil.FailErr(t, "p.Persist failed", err)
	}
	resolver := workflowcatalog.Resolver{SessionStore: store, ProjectTierApplies: func(context.Context, string) bool { return true }}
	summaries, err := resolver.ListResolved(context.Background(), projectDir, sessionID)
	testutil.FailErr(t, "resolver.ListResolved failed", err)
	found := false
	for _, s := range summaries {
		if s.ID == "hotfix" && s.Version == "1.0.0" && s.Scope == api.WorkflowScopeProject {
			found = true
			if s.Trigger != "/hotfix-reload" {
				t.Fatalf("trigger = %q", s.Trigger)
			}
		}
		if s.ID == "hotfix" && s.Scope == api.WorkflowScopeSession {
			t.Fatal("session scope should be removed after persist")
		}
	}
	if !found {
		t.Fatalf("catalog missing project hotfix: %+v", summaries)
	}
	reg, err := workflowdef.RegistryFromDirs(projectDir)
	testutil.FailErr(t, "RegistryFromDirs failed", err)
	if _, err := reg.Get("hotfix", "1.0.0"); err != nil {
		testutil.FailErr(t, "reg.Get failed", err)
	}
}

func TestPersistReloadUsesFreshDiskRead(t *testing.T) {
	sessionID := "sess-fresh"
	p, store := testPersister(t, sessionID)
	projectDir := t.TempDir()
	manifest := `id: hotfix
version: 1.0.0
extends: plan@1.0.0
initial_posture: spec
agents:
  - { id: plan-writer, tools: profile }
  - { id: implementer, tools: profile }
phases:
  - id: research
    activity_label: Test phase
    next: build
  - id: build
    activity_label: Test phase
    on_enter:
      set_posture: build
    complete_when: gates_satisfied
    gates:
      - delegation_closeout_complete
      - evidence_passed:verify
`
	if err := store.Upsert(context.Background(), sessionID, []byte(manifest), workflowdrafts.Coordinator, nil); err != nil {
		testutil.FailErr(t, "store.Upsert failed", err)
	}
	if _, err := p.Persist(context.Background(), workflowcomposition.PersistRequest{
		SessionID:  sessionID,
		ProjectDir: projectDir,
		WorkflowID: "hotfix",
		Version:    "1.0.0",
		Confirm:    true,
		// Persist keeps the resolved trigger, so an inherited `/plan` would collide
		// with bundled plan.
		Trigger: "/hotfix",
	}); err != nil {
		testutil.FailErr(t, "p.Persist failed", err)
	}
	before, err := workflowcatalog.Resolver{SessionStore: store, ProjectTierApplies: func(context.Context, string) bool { return true }}.ListResolved(context.Background(), projectDir, "")
	testutil.FailErr(t, "operation failed", err)
	foundBefore := false
	for _, s := range before {
		if s.ID == "hotfix" && s.Scope == api.WorkflowScopeProject {
			foundBefore = true
		}
	}
	if !foundBefore {
		t.Fatal("expected project scope before second list")
	}
	// Modify the persisted project workflow on disk and verify a second ListResolved reflects it.
	diskPath := filepath.Join(projectDir, workflowcomposition.ProjectWorkflowOverlayPath("hotfix"))
	rawDisk, err := os.ReadFile(diskPath)
	testutil.FailErr(t, "read persisted hotfix", err)
	var onDisk map[string]any
	testutil.FailErr(t, "decode persisted hotfix", yaml.Unmarshal(rawDisk, &onDisk))
	onDisk["description"] = "Updated on disk"
	updatedDisk, err := yaml.Marshal(onDisk)
	testutil.FailErr(t, "encode changed hotfix", err)
	testutil.FailErr(t, "rewrite persisted hotfix", os.WriteFile(diskPath, updatedDisk, 0o600))

	after, err := workflowcatalog.Resolver{SessionStore: store, ProjectTierApplies: func(context.Context, string) bool { return true }}.ListResolved(context.Background(), projectDir, "")
	testutil.FailErr(t, "second ListResolved", err)
	foundUpdated := false
	for _, s := range after {
		if s.ID == "hotfix" && s.Scope == api.WorkflowScopeProject && s.Description == "Updated on disk" {
			foundUpdated = true
		}
	}
	if !foundUpdated {
		t.Fatalf("second ListResolved did not reflect disk change: %+v", after)
	}
}
