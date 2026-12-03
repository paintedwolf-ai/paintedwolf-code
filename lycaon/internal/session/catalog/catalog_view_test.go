package catalog

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/catalogview"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/pkg/api"
)

type viewProjectRegistry struct {
	project.Registry
	err error
}

func (r viewProjectRegistry) Get(context.Context, string) (*project.Project, error) {
	return nil, r.err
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
