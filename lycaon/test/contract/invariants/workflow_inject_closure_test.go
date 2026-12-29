package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/catalogload"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestWorkflowInjectsCloseOverPackDependenciesFailsClosed(t *testing.T) {
	t.Parallel()

	rule := invariantstest.Rule(t, catalogload.Family, "workflow-injects-close-over-pack-dependencies")

	anchorFiles := map[string]string{
		"lycaon/internal/extpacks/resolve.go":               "package extpacks\nfunc Resolve() {}\n",
		"lycaon/internal/workflow/definition/definition.go": "package definition\nfunc ResolveAllManifests() {}\n",
	}

	basePacks := func() map[string]string {
		out := map[string]string{}
		for k, v := range anchorFiles {
			out[k] = v
		}
		out["lycaon/config/packs/painted-wolf/platform/extension.yaml"] = `manifest_version: 1
id: painted-wolf/platform
name: Platform
version: 1.0.0
compatibility:
  extension_api: "1"
`
		out["lycaon/config/packs/painted-wolf/platform/guidance/coordinator-platform-common.md"] = "platform\n"
		out["lycaon/config/packs/painted-wolf/pack-c/extension.yaml"] = `manifest_version: 1
id: painted-wolf/pack-c
name: Pack C
version: 1.0.0
compatibility:
  extension_api: "1"
`
		out["lycaon/config/packs/painted-wolf/pack-c/guidance/coordinator-transitive.md"] = "transitive\n"
		out["lycaon/config/packs/painted-wolf/pack-b/extension.yaml"] = `manifest_version: 1
id: painted-wolf/pack-b
name: Pack B
version: 1.0.0
compatibility:
  extension_api: "1"
dependencies:
  painted-wolf/pack-c:
    source: bundled
    version: "^1.0.0"
`
		out["lycaon/config/packs/painted-wolf/pack-b/guidance/coordinator-direct.md"] = "direct\n"
		out["lycaon/config/packs/painted-wolf/pack-unrelated/extension.yaml"] = `manifest_version: 1
id: painted-wolf/pack-unrelated
name: Unrelated
version: 1.0.0
compatibility:
  extension_api: "1"
`
		out["lycaon/config/packs/painted-wolf/pack-unrelated/guidance/coordinator-secret-other.md"] = "unrelated\n"
		out["lycaon/config/packs/painted-wolf/pack-a/extension.yaml"] = `manifest_version: 1
id: painted-wolf/pack-a
name: Pack A
version: 1.0.0
compatibility:
  extension_api: "1"
dependencies:
  painted-wolf/pack-b:
    source: bundled
    version: "^1.0.0"
`
		out["lycaon/config/packs/painted-wolf/pack-a/guidance/coordinator-local.md"] = "local\n"
		return out
	}

	workflowYAML := func(id, render string) string {
		return "id: " + id + "\nversion: \"1.0.0\"\n" +
			"request:\n  question: What should this workflow run?\n" +
			"phases:\n  - id: start\n    activity_label: Starting\n    next: done\n  - id: done\n    activity_label: Done\n" +
			"injects:\n  - on: phase.entered\n    selector:\n      phase: start\n    effect: inform\n    render: " + render + "\n"
	}

	t.Run("local direct transitive platform and archive exclusion pass", func(t *testing.T) {
		t.Parallel()
		files := basePacks()
		files["lycaon/config/packs/painted-wolf/pack-a/workflows/wf-local/workflow.yaml"] = workflowYAML("wf-local", "coordinator-local")
		files["lycaon/config/packs/painted-wolf/pack-a/workflows/wf-direct/workflow.yaml"] = workflowYAML("wf-direct", "coordinator-direct")
		files["lycaon/config/packs/painted-wolf/pack-a/workflows/wf-trans/workflow.yaml"] = workflowYAML("wf-trans", "coordinator-transitive")
		files["lycaon/config/packs/painted-wolf/pack-a/workflows/wf-plat/workflow.yaml"] = workflowYAML("wf-plat", "coordinator-platform-common")
		// Archived workflow referencing undeclared pack-unrelated guidance is excluded.
		files["lycaon/config/packs/painted-wolf/pack-a/workflows/archive/wf-old/workflow.yaml"] = workflowYAML("wf-old", "coordinator-secret-other")

		res := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
		invariantstest.Expect(t, res, invariantstest.Passes, 0)
	})

	t.Run("undeclared cross-pack guidance fails even when all packs installed", func(t *testing.T) {
		t.Parallel()
		files := basePacks()
		const badFile = "lycaon/config/packs/painted-wolf/pack-a/workflows/wf-leak/workflow.yaml"
		files[badFile] = workflowYAML("wf-leak", "coordinator-secret-other")

		res := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
		invariantstest.Expect(t, res, invariantstest.Violates, 1)
		invariantstest.ExpectSite(t, res.Violations, badFile, 1, 0, invariants.ID{Call: "check", Finding: "violation", Key: "wf-leak@1.0.0"})
	})

	t.Run("unmapped live workflow fails closed", func(t *testing.T) {
		t.Parallel()
		files := basePacks()
		files["lycaon/config/packs/painted-wolf/pack-a/workflows/wf-local/workflow.yaml"] = workflowYAML("wf-local", "coordinator-local")
		const orphanFile = "lycaon/config/packs/painted-wolf/orphan-dir/workflows/wf-orphan/workflow.yaml"
		files[orphanFile] = workflowYAML("wf-orphan", "coordinator-platform-common")

		res := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
		invariantstest.Expect(t, res, invariantstest.Violates, 1)
		invariantstest.ExpectSite(t, res.Violations, orphanFile, 1, 0, invariants.ID{Call: "check", Finding: "violation", Key: "wf-orphan@1.0.0"})
	})
}
