package invariants_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/test/contract/invariants/catalogload"
)

func TestSurfaceInputs(t *testing.T) {
	const surfaces = hostConfig + "coordinator-surfaces.yaml"
	const batch = "values:\n  - {id: integrate, label: Integrating}\n  - {id: synthesize, label: Reporting}\n  - {id: dispatch, label: "
	const wait = "id: worker\ntools: {wait: sticky}\nwait_conditions: [http_ready"
	const conditional = notification + "surfaces: [http]\ntitle: Failed\nmessage: '{% if retry %}Try again{% else %}Wait{% endif %}'\n"
	checkInputs(t, catalogload.Family, []inputPair{
		catalogPair("coordinator-surfaces-declare-activity-labels", surfaces, 2, "review", "review:\n  activity_label: ' Reviewing'", "review:\n  activity_label: Reviewing", map[string]string{
			"lycaon/internal/coordinator/surface/label.go": "package surface\nfunc LoadCoordinatorSurfaceActivityLabel() {}\n",
		}),
		catalogPair("batch-phase-labels-twin-their-surfaces", "docs/openapi/vocab/CoordinatorBatchPhase.yaml", 4, "dispatch", batch+"Starting}", batch+"Dispatching}", map[string]string{
			surfaces: "implement_dispatch: {activity_label: Dispatching}\nimplement_overlay_promote: {activity_label: Integrating}\nimplement_synthesis: {activity_label: Reporting}",
		}),
		catalogPair("implement-surfaces-map-to-an-execution-mode-family", surfaces, 1, "implement_unknown", "implement_unknown: {execution_mode: unknown}", "implement_unknown: {execution_mode: orchestrate}", nil),
		catalogPair("stock-skill-frontmatter-is-documented", platformPack+"skills/inspect/SKILL.md", 2, "title", "---\ntitle: Inspect\n---", "---\nname: Inspect\n---", nil),
		catalogPair("wait-roles-publish-readiness-conditions", toolConfig+"profiles/worker.yaml", 1, "worker", wait+"]", wait+", port_ready]", map[string]string{
			"lycaon/internal/sandbox/profiles.go": "package sandbox\nfunc LoadToolProfiles() {}\n",
		}),
		catalogPair("conditional-notices-carry-scenarios", noticeDir+"failed.yaml", 1, "failed", conditional, conditional+"scenarios: [{id: retry, vars: {retry: true}}]", noticeFiles()),
	})
}

func TestCompiledSurfaceInputs(t *testing.T) {
	plans, err := surface.CompileToolPlans(1)
	if err != nil {
		t.Fatalf("compile surface tool plans: %v", err)
	}
	catalog, err := surfacecatalog.Load()
	if err != nil {
		t.Fatalf("load surface catalog: %v", err)
	}
	ids := catalog.SurfaceIDs()
	if len(ids) == 0 || len(ids) != len(plans) {
		t.Fatalf("%d selectable surfaces, %d compiled", len(ids), len(plans))
	}
	for _, id := range ids {
		if _, ok := plans[id]; !ok || surface.LoadCoordinatorSurfaceActivityLabel(id) == "" {
			t.Errorf("surface %s has no compiled plan or visible activity label", id)
		}
	}
}
