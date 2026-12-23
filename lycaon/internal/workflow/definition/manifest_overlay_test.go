package definition

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
)

func writePlanOverlay(t *testing.T, projectDir, yaml string) {
	t.Helper()
	overlayDir := filepath.Join(projectDir, settingsoverlay.DirName(), "workflows", "plan")
	testutil.FailErr(t, "create directory", os.MkdirAll(overlayDir, 0o755))
	testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(overlayDir, "workflow.yaml"), []byte(yaml), 0o644))
}

func TestProjectManifestOverlayWins(t *testing.T) {
	projectDir := t.TempDir()
	writePlanOverlay(t, projectDir, "id: plan\nversion: 1.0.0\nname: project\ntrigger: /plan\nrequest:\n  question: What should we plan?\nphases:\n  - id: custom\n    activity_label: Custom phase\n")
	registry, _, err := RegistryFromDirsWithSources(projectDir)
	testutil.FailErr(t, "load registry with project overlay", err)
	m := registry.All()[ManifestKey("plan", "1.0.0")]
	if m.Name != "project" {
		t.Fatalf("name = %q want project", m.Name)
	}
	if len(m.Phases) != 1 || m.Phases[0] != "custom" {
		t.Fatalf("phases = %v", m.Phases)
	}
	// The overlay drops the declared skip phases, so the plan declaration does
	// not apply to it.
	milestones, err := m.PlanMilestones()
	testutil.FailErr(t, "overlay plan milestones", err)
	if len(milestones) != 0 {
		t.Fatalf("overlay without the declared skip phases reports milestones %v", milestones)
	}
}

// An overlay of a declared workflow that keeps every declared skip phase
// reports the declared plan progress.
func TestOverlayKeepingDeclaredSkipPhasesReportsPlanProgress(t *testing.T) {
	bundled, err := RegistryFromDirs("")
	testutil.FailErr(t, "load bundled catalog", err)
	declared, err := guidance.PlanMilestonesFor("plan")
	testutil.FailErr(t, "declared plan milestones", err)
	if len(declared) == 0 {
		t.Fatal("the plan pack declares no plan milestones")
	}
	var shipped Manifest
	for _, m := range bundled.All() {
		if m.ID == "plan" && !m.Retired {
			shipped = m
		}
	}
	if shipped.ID == "" {
		t.Fatal("no current bundled plan workflow")
	}
	shipped.Name = "project"
	raw, err := MarshalManifestYAML(shipped)
	testutil.FailErr(t, "marshal overlay", err)
	projectDir := t.TempDir()
	writePlanOverlay(t, projectDir, raw)
	registry, _, err := RegistryFromDirsWithSources(projectDir)
	testutil.FailErr(t, "load registry with project overlay", err)
	m := registry.All()[ManifestKey(shipped.ID, shipped.Version)]
	if m.Name != "project" {
		t.Fatalf("name = %q want project", m.Name)
	}
	milestones, err := m.PlanMilestones()
	testutil.FailErr(t, "overlay plan milestones", err)
	if !slices.Equal(milestones, declared) {
		t.Fatalf("overlay milestones = %v, want the declaration %v", milestones, declared)
	}
}
