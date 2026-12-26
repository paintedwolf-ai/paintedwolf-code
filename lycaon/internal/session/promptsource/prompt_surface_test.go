package promptsource

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	sessioncatalog "github.com/lycaon/lycaon/internal/session/catalog"
	"github.com/lycaon/lycaon/internal/session/loading"
	"github.com/lycaon/lycaon/internal/session/profiles"
	sessionscope "github.com/lycaon/lycaon/internal/session/scope"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolsurface"
	"github.com/lycaon/lycaon/internal/trainingcapture"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestPromptSurfaceNamesEachToolsSourceAndTheUnitsItAttached(t *testing.T) {
	ledger := turnload.NewLedger()
	ledger.Restore("session", turnload.Standing{
		Tools: []turnload.Load{{Tool: "edit", Source: turnload.SourcePredicted}, {Tool: "update_progress", Source: turnload.SourceCompanion, With: "edit"}},
		Skill: &turnload.SkillPreload{Name: "review", Tool: "edit"},
	}, nil)
	m := &Context{
		Prompts: prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configlayout.FindModuleRoot()}),
		Loading: &loading.Service{Ledger: ledger},
	}
	offered := []string{"read", "edit", "update_progress"}
	surface, err := m.PromptSurface(t.Context(), &api.Session{ID: "session"}, coordinatorRequestReader(t, offered, nil), offered)
	testutil.FailErr(t, "build prompt surface", err)
	want := []trainingcapture.OfferedTool{{Tool: "read", Source: "standing"}, {Tool: "edit", Source: "predicted"}, {Tool: "update_progress", Source: "companion", With: "edit"}}
	if !slices.Equal(surface.Tools, want) {
		t.Fatalf("tools = %+v", surface.Tools)
	}
	if surface.Skill == nil || *surface.Skill != (trainingcapture.SkillRead{Name: "review", Tool: "edit"}) {
		t.Fatalf("skill = %+v", surface.Skill)
	}
	if surface.TurnLoadReceiptID != 0 || len(surface.Units) == 0 {
		t.Fatalf("surface = %+v", surface)
	}
	attached := false
	for _, unit := range surface.Units {
		for _, tool := range unit.AttachedBy {
			if !slices.Contains(offered, tool) {
				t.Fatalf("unit %q attached by a tool that was not offered: %q", unit.ID, tool)
			}
			attached = true
		}
	}
	if !attached {
		t.Fatal("no unit names the offered tool that attached it")
	}
}

// coordinatorRequestReader is a coordinator request offering names.
func coordinatorRequestReader(t *testing.T, offered []string, schemas map[string]map[string]any) prompts.Reader {
	t.Helper()
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	reader, err := prompts.NewReader(prompts.HostFacts{Profiles: profiles, RootCount: 1, WebSearch: true}, prompts.TurnProjection{
		ProfileID:        prompts.CoordinatorProfileID,
		Plan:             toolsurface.Compile(offered, nil),
		Offered:          offered,
		ProjectedSchemas: schemas,
	})
	testutil.FailErr(t, "request reader", err)
	return reader
}

type stubPromptSurfaceProjects struct {
	proj *project.Project
	err  error
}

func (s stubPromptSurfaceProjects) Get(context.Context, string) (*project.Project, error) {
	return s.proj, s.err
}

func TestAssemblyPromptSurfacePropagatesMachineCompileError(t *testing.T) {
	var nilAsm *Assembly
	if surf, err := nilAsm.PromptSurface(t.Context(), nil); err != nil || surf.Fingerprint != "" {
		t.Fatalf("nil assembly = (%+v, %v), want zero", surf, err)
	}

	readErr := errors.New("project read failed")
	projects := &stubPromptSurfaceProjects{err: readErr}
	scopeSvc := sessionscope.New(nil)
	scopeSvc.SetProjects(projects)
	profSvc := profiles.New(nil, &sessioncatalog.Service{}, scopeSvc)
	asm := &Assembly{Profiles: profSvc}
	sess := &api.Session{ID: "coord-1", ProjectID: "proj-1", WorkspacePath: t.TempDir()}

	if _, err := asm.PromptSurface(t.Context(), sess); !errors.Is(err, readErr) {
		t.Fatalf("PromptSurface err = %v, want %v", err, readErr)
	}

	projects.err = nil
	projects.proj = &project.Project{ID: "proj-1", Roots: []project.Root{{Path: sess.WorkspacePath}}}
	surf, err := asm.PromptSurface(t.Context(), sess)
	testutil.FailErr(t, "PromptSurface after recovery", err)
	if surf.Fingerprint == "" {
		t.Fatal("expected compiled surface fingerprint after recovery")
	}
}
