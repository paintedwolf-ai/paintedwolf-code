package catalog

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/catalogview"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/oarcore"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectcontrib"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

type viewProjectRegistry struct {
	project.Registry
	project *project.Project
	err     error
}

func (r viewProjectRegistry) Get(context.Context, string) (*project.Project, error) {
	return r.project, r.err
}

func TestScopedViewsReportCatalogUnavailability(t *testing.T) {
	const projectID = "unavailable-project"
	ctx := t.Context()
	service := New(nil)
	service.SetCatalogViewCache(catalogview.NewCache(t.TempDir(), nil))
	service.SetProjects(viewProjectRegistry{})

	view := service.ViewForProject(ctx, projectID)
	if view == nil || view.Unavailable == nil || view.Unavailable.Error() != "project catalog is unavailable" {
		t.Fatalf("undefined project catalog view = %+v", view)
	}

	projectErr := errors.New("project registry offline")
	service.SetProjects(viewProjectRegistry{err: projectErr})
	view = service.ViewForSession(ctx, &api.Session{ProjectID: projectID})
	if view == nil || !errors.Is(view.Unavailable, projectErr) {
		t.Fatalf("session catalog view = %+v, want project error", view)
	}

	service.SetProjects(viewProjectRegistry{})
	service.bootCatalog = &extpacks.EffectiveCatalog{}
	for name, load := range map[string]func() *catalogview.View{
		"project": func() *catalogview.View { return service.ViewForProject(ctx, projectID) },
		"session": func() *catalogview.View { return service.ViewForSession(ctx, &api.Session{}) },
	} {
		t.Run(name, func(t *testing.T) {
			view := load()
			if view == nil || view.Unavailable == nil || !strings.Contains(view.Unavailable.Error(), "empty catalog revision") {
				t.Fatalf("uncompiled catalog view = %+v, want revision error", view)
			}
		})
	}
}

func TestProspectiveDraftRetainsDeviceRulesWithoutProjectOverrides(t *testing.T) {
	service := New(nil)
	service.SetProjects(viewProjectRegistry{err: errors.New("project not found")})
	device := &catalogview.View{Rules: &oar.RuleSet{}}
	if got := service.withProjectOARConfig(t.Context(), "", device); got != device {
		t.Fatalf("uncreated project changed compiled device rules: %v", got.Unavailable)
	}
}

// The rule settings a project carries apply only while both switches for its
// project settings are on.
func TestProjectRuleSettingsFollowTheirSwitches(t *testing.T) {
	root := t.TempDir()
	config := settingsoverlay.ProjectOverlayPath(root, settingsoverlay.BasenameRuleSettings)
	testutil.FailErr(t, "create overlay", os.MkdirAll(filepath.Dir(config), 0o700))
	testutil.FailErr(t, "write rule settings", os.WriteFile(config, []byte("oar_config: \"1.0\"\ndisable: [STOCK_RULE]\n"), 0o600))
	device := &catalogview.View{Rules: oar.NewRuleSet([]*oar.Rule{{
		ID: "STOCK_RULE", Kind: oar.KindPolicy, Anchor: oar.AnchorToolPreInvoke, Effect: oarcore.EffectWarn, Enforcement: "enforce",
	}})}
	for _, deviceOn := range []bool{true, false} {
		for _, projectOn := range []bool{true, false} {
			t.Run(fmt.Sprintf("device=%t/project=%t", deviceOn, projectOn), func(t *testing.T) {
				surfaces, err := settings.NewTrustSurfacesStoreAt(filepath.Join(t.TempDir(), "trust-surfaces.yaml"))
				testutil.FailErr(t, "open switches", err)
				testutil.FailErr(t, "set device switch", surfaces.PutEnabled(map[string]bool{projectcontrib.SurfaceProjectSettings: deviceOn}))
				service := New(nil)
				service.trustSurfaces = surfaces
				service.SetProjects(viewProjectRegistry{project: &project.Project{
					Roots:        []project.Root{{ID: "root", Path: root, IsPrimary: true}},
					TrustEnabled: map[string]bool{projectcontrib.SurfaceProjectSettings: projectOn},
				}})
				view := service.withProjectOARConfig(t.Context(), "project", device)
				testutil.FailErr(t, "load project view", view.Unavailable)
				rule, ok := view.Rules.Get("STOCK_RULE")
				if want := deviceOn && projectOn; !ok || rule.Disabled != want {
					t.Fatalf("rule loaded %t, switched off %t, want %t", ok, rule.Disabled, want)
				}
			})
		}
	}
}
