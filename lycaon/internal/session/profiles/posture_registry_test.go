package profiles

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestLoadPostureRegistryBundled(t *testing.T) {
	reg, err := LoadPostureRegistry()
	testutil.FailErr(t, "LoadPostureRegistry failed", err)
	spec, err := reg.Get(api.SessionPostureSpec)
	testutil.FailErr(t, "reg.Get failed", err)
	if spec.Label != "Specify" {
		t.Fatalf("spec label = %q", spec.Label)
	}
	build, err := reg.Get(api.SessionPostureBuild)
	testutil.FailErr(t, "reg.Get failed", err)
	if len(build.Rules) != 1 {
		t.Fatalf("build rules = %v", build.Rules)
	}
}

// loadPostureOverlaysOn reads the projects' posture files over base as a session does.
func loadPostureOverlaysOn(base *PostureRegistry, projectDirs ...string) (*PostureRegistry, error) {
	svc := &Service{}
	svc.SetPostureRegistry(base)
	return svc.loadPostureOverlays(projectDirs)
}

func TestMergePostureOverlay(t *testing.T) {
	reg, err := LoadPostureRegistry()
	testutil.FailErr(t, "LoadPostureRegistry failed", err)
	dir := t.TempDir()
	overlayDir := filepath.Join(dir, settingsoverlay.DirName())
	if err := os.MkdirAll(overlayDir, 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	overlay := []byte(`
postures:
  vet:
    label: Audit
`)
	if err := os.WriteFile(filepath.Join(overlayDir, "postures.yaml"), overlay, 0o644); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	merged, err := loadPostureOverlaysOn(reg, dir)
	testutil.FailErr(t, "MergePostureOverlay failed", err)
	spec, err := merged.Get(api.SessionPostureVet)
	testutil.FailErr(t, "merged.Get failed", err)
	if spec.Label != "Audit" {
		t.Fatalf("overlay label = %q", spec.Label)
	}
}

func TestMergePostureOverlaysActiveRootRefinesPrimary(t *testing.T) {
	reg, err := LoadPostureRegistry()
	testutil.FailErr(t, "LoadPostureRegistry", err)
	primary := t.TempDir()
	active := t.TempDir()
	for _, row := range []struct {
		dir  string
		body string
	}{
		{primary, "postures:\n  vet:\n    description: primary description\n    label: primary\n"},
		{active, "postures:\n  vet:\n    description: active description\n"},
	} {
		overlayDir := filepath.Join(row.dir, settingsoverlay.DirName())
		testutil.FailErr(t, "mkdir overlay", os.MkdirAll(overlayDir, 0o755))
		testutil.FailErr(t, "write postures", os.WriteFile(filepath.Join(overlayDir, "postures.yaml"), []byte(row.body), 0o644))
	}

	merged, err := loadPostureOverlaysOn(reg, primary, active)
	testutil.FailErr(t, "merge posture overlays", err)
	vet, err := merged.Get(api.SessionPostureVet)
	testutil.FailErr(t, "get vet posture", err)
	if vet.Description != "active description" || vet.Label != "primary" {
		t.Fatalf("vet posture = %+v want active description and primary label", vet)
	}
}

func TestMergePostureOverlayUnknownPosture(t *testing.T) {
	reg, err := LoadPostureRegistry()
	testutil.FailErr(t, "LoadPostureRegistry failed", err)
	dir := t.TempDir()
	overlayDir := filepath.Join(dir, settingsoverlay.DirName())
	if err := os.MkdirAll(overlayDir, 0o755); err != nil {
		testutil.FailErr(t, "create directory", err)
	}
	if err := os.WriteFile(filepath.Join(overlayDir, "postures.yaml"), []byte(`
postures:
  unknown:
    label: Unknown
`), 0o644); err != nil {
		testutil.FailErr(t, "write posture overlay", err)
	}
	if _, err := loadPostureOverlaysOn(reg, dir); err == nil {
		t.Fatal("expected unknown overlay posture error")
	}
}

func TestPostureOverlayNoticesFileEditsWithoutRestart(t *testing.T) {
	reg, err := LoadPostureRegistry()
	testutil.FailErr(t, "LoadPostureRegistry failed", err)
	baseVet, err := reg.Get(api.SessionPostureVet)
	testutil.FailErr(t, "base vet posture", err)

	svc := &Service{}
	svc.SetPostureRegistry(reg)
	trustSurfaces, err := settings.NewTrustSurfacesStoreAt(filepath.Join(t.TempDir(), "trust-surfaces.yaml"))
	testutil.FailErr(t, "NewTrustSurfacesStoreAt failed", err)
	svc.SetTrustSurfaces(trustSurfaces)

	dir := t.TempDir()
	overlayDir := filepath.Join(dir, settingsoverlay.DirName())
	testutil.FailErr(t, "mkdir overlay", os.MkdirAll(overlayDir, 0o755))
	posturesFile := filepath.Join(overlayDir, "postures.yaml")

	testutil.FailErr(t, "write initial overlay", os.WriteFile(posturesFile, []byte("postures:\n  vet:\n    label: First\n"), 0o644))
	testutil.FailErr(t, "warm overlay", svc.WarmPostureOverlayForProject(&project.Project{ID: "proj-posture"}, dir))
	got1, err := svc.loadPostureOverlays([]string{dir})
	testutil.FailErr(t, "load initial overlay", err)
	vet1, err := got1.Get(api.SessionPostureVet)
	testutil.FailErr(t, "get initial vet", err)
	if vet1.Label != "First" {
		t.Fatalf("initial vet label = %q, want First", vet1.Label)
	}

	testutil.FailErr(t, "edit overlay", os.WriteFile(posturesFile, []byte("postures:\n  vet:\n    label: Second\n"), 0o644))
	got2, err := svc.loadPostureOverlays([]string{dir})
	testutil.FailErr(t, "load edited overlay", err)
	vet2, err := got2.Get(api.SessionPostureVet)
	testutil.FailErr(t, "get edited vet", err)
	if vet2.Label != "Second" {
		t.Fatalf("edited vet label = %q, want Second", vet2.Label)
	}

	testutil.FailErr(t, "remove overlay", os.Remove(posturesFile))
	got3, err := svc.loadPostureOverlays([]string{dir})
	testutil.FailErr(t, "load after overlay removal", err)
	vet3, err := got3.Get(api.SessionPostureVet)
	testutil.FailErr(t, "get reverted vet", err)
	if vet3.Label != baseVet.Label {
		t.Fatalf("reverted vet label = %q, want %q", vet3.Label, baseVet.Label)
	}
}
