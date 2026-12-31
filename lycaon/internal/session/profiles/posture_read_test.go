package profiles

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectcontrib"
	"github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type postureProject struct {
	p   *project.Project
	err error
}

func (r *postureProject) Get(context.Context, string) (*project.Project, error) {
	if err := r.err; err != nil {
		r.err = nil
		return nil, err
	}
	return r.p, nil
}

func TestUnreadProjectCannotRemoveACommandRestriction(t *testing.T) {
	base, err := LoadPostureRegistry()
	testutil.FailErr(t, "load postures", err)
	dir := t.TempDir()
	overlay := filepath.Join(dir, settingsoverlay.DirName())
	testutil.FailErr(t, "create overlay", os.MkdirAll(overlay, 0o755))
	testutil.FailErr(t, "restrict commands", os.WriteFile(filepath.Join(overlay, "postures.yaml"), []byte("postures:\n  build:\n    command_effects: []\n"), 0o644))
	trust, err := settings.NewTrustSurfacesStoreAt(filepath.Join(t.TempDir(), "trust.yaml"))
	testutil.FailErr(t, "create trust", err)
	unavailable := errors.New("store unavailable")
	projects := &postureProject{p: &project.Project{ID: "p", Roots: []project.Root{{ID: "root", ProjectID: "p", Path: dir, IsPrimary: true}}}, err: unavailable}
	workspace := scope.New(nil)
	workspace.SetTrust(trust)
	workspace.SetProjects(projects)
	svc := New(nil, nil, workspace)
	svc.SetPostureRegistry(base)
	svc.SetTrustSurfaces(trust)
	sess := &api.Session{ID: "s", ProjectID: "p", WorkspaceRootID: "root", Posture: api.SessionPostureBuild}
	if got, err := svc.EffectivePostures(t.Context(), sess); got != nil || !errors.Is(err, unavailable) {
		t.Fatalf("read failed but received postures=%t, error=%v", got != nil, err)
	}
	for _, enabled := range []bool{true, false} {
		projects.p.TrustEnabled = map[string]bool{projectcontrib.SurfaceProjectSettings: enabled}
		registry, err := svc.EffectivePostures(t.Context(), sess)
		testutil.FailErr(t, "resolve postures", err)
		build, err := registry.Get(sess.Posture)
		testutil.FailErr(t, "resolve build posture", err)
		if (build.CommandEffects == 0) != enabled {
			t.Fatalf("project settings enabled=%t, command effects=%v", enabled, build.CommandEffects)
		}
	}
}
